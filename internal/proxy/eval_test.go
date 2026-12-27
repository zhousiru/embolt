//go:build eval

package proxy

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zhousiru/embolt/internal/cache"
	"github.com/zhousiru/embolt/internal/config"
	"github.com/zhousiru/embolt/internal/control"
	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
	"github.com/zhousiru/embolt/internal/profile"
)

// The playback evaluation: a simulated player watches a film through the
// real server and controller, over a simulated network, on synctest's clock,
// so an hour takes seconds. A seed fixes what every node does at every
// moment, whatever Embolt does, so two versions given the same seed meet the
// same trouble and can be compared run by run. eval/run.py builds it into
// each version and compares them; it does not run with the other tests.

const (
	evalLength = 40 * time.Minute // of one run, the player's clock
	evalWarm   = time.Minute      // Embolt runs this long before the player starts
	evalNodes  = 40
	evalSecs   = 60 * 60
)

// site is how the network behaves: rates in Mbps, events per node and hour.
// steady and shaky follow a week's logs of two deployments; the others
// are harder on purpose.
type site struct {
	bitrate     float64
	median, sd  float64 // of the nodes' rates, log-normal
	kills       float64 // every open connection dies; new ones work
	hangs       float64 // the node carries no video for a while
	sags        float64 // it carries 3 to 40% of its rate for a while
	downs       float64 // it cannot be reached at all for a while
	dead        float64 // share of nodes that carry no video for long spells
	groupHangs  float64 // a group of nodes hangs together
	serverSlows float64 // the server itself is slow: no node helps
	apart       float64 // how far apart, in logs, nodes are in how often they hang and sag
}

var sites = map[string]site{
	"steady": {19.5, 65, 0.65, 1, 0.5, 0.7, 0.3, 0.15, 0.3, 0.2, 2},
	"shaky":  {20.5, 24, 0.8, 6, 1.2, 3, 0.5, 0.12, 0.4, 0.3, 1.5},
	"rough":  {20.5, 16, 1.0, 3, 2.5, 3, 0.5, 0.2, 0.5, 0.3, 1.5},
	"4k":     {60, 90, 0.6, 1.5, 1, 2, 0.3, 0.2, 0.5, 0.3, 1.5},
	"storm":  {20, 50, 0.7, 6, 8, 6, 1, 0.3, 3, 0.3, 1.5},
}

// anySite draws a network nobody tuned for: every number at a third to three
// times a middling value, and nodes from all alike to far apart.
func anySite(seed int) site {
	r := rand.New(rand.NewPCG(uint64(seed), 99))
	by := func(x float64) float64 { return x * math.Pow(3, 2*r.Float64()-1) }
	return site{by(20), by(40), 0.4 + 0.8*r.Float64(), by(2), by(1), by(2), by(0.4), 0.4 * r.Float64(), by(0.3), by(0.3),
		2 * r.Float64()}
}

// evalGroups are the sizes of the groups of nodes that hang together.
var evalGroups = []int{5, 5, 5, 5, 5, 4, 3, 2, 2, 2, 1, 1}

// evalNet is the network of one run.
type evalNet struct {
	t0      time.Time
	bitrate float64
	total   int64
	nodes   map[string]*evalNode
	mu      sync.Mutex
	seen    [evalSecs/60 + 1]map[string]bool // exit IPs that read video, by minute
	bytes   int64
}

type evalNode struct {
	net    *evalNet
	ip     string
	rtt    time.Duration
	perCon float64               // most one connection carries, as a share of the node's rate
	rate   [evalSecs]float32     // bytes a second for video; 0 while it hangs
	down   [evalSecs]bool        // unreachable
	mute   bool                  // while it hangs it does not even answer
	kills  []float64             // seconds at which its open connections die
	active int                   // reads under way, guarded by net.mu
	idle   map[string][]evalConn // kept connections, by pool
}

// evalConn is a kept connection: when it was opened, and last used.
type evalConn struct{ born, used float64 }

// evalPool is one of a node's two transports.
type evalPool struct {
	*evalNode
	control bool
}

func (p evalPool) key(host string) string { return fmt.Sprint(p.control, host) }

func hash(parts ...any) uint64 {
	h := fnv.New64a()
	fmt.Fprint(h, parts...)
	return h.Sum64()
}

// evalTry is one use of a node in the week before the run.
type evalTry struct {
	node int
	ago  time.Duration
	mbps float64 // 0 when it carried nothing
}

func newEvalNet(name string, seed int, prefix string) (*evalNet, []evalTry) {
	p := sites[name]
	r := rand.New(rand.NewPCG(uint64(seed), hash(name)))
	if name == "any" {
		p = anySite(seed)
	}
	n := &evalNet{t0: time.Now(), bitrate: p.bitrate, total: int64(p.bitrate * 1e6 / 8 * 3 * 3600), nodes: map[string]*evalNode{}}
	var slow, even [evalSecs]float64
	for i := range slow {
		slow[i], even[i] = 1, 1
	}
	events(r, p.serverSlows, 90, 90, 0, func(from, to int, depth float64) {
		for i := from; i < to; i++ {
			slow[i] = 0.05 + 0.4*depth
		}
	})
	var past []evalTry
	i := 0
	for _, size := range evalGroups {
		var hangs [][2]int
		events(r, p.groupHangs/4, 60, 600, 0.3, func(from, to int, _ float64) { hangs = append(hangs, [2]int{from, to}) })
		for range size {
			med := p.median * math.Exp(p.sd*r.NormFloat64())
			z := math.Exp(p.apart * r.NormFloat64())
			e := &evalNode{net: n, ip: fmt.Sprintf("ip%d", i), rtt: time.Duration(60+190*r.Float64()) * time.Millisecond,
				perCon: 1, mute: r.Float64() < 0.3, idle: map[string][]evalConn{}}
			if r.Float64() < 0.25 { // some nodes share an exit
				e.ip = fmt.Sprintf("ip%d", r.IntN(i+1))
			}
			if r.Float64() < 0.5 {
				e.perCon = 0.6
			}
			// Another hour of the same node, for what Embolt remembers of it.
			before := &evalNode{}
			before.draw(r, p, med, z, &even, nil)
			for range min(20, int(r.ExpFloat64()*6)) {
				mbps := float64(before.rate[r.IntN(evalSecs)]) * 8 / 1e6
				past = append(past, evalTry{i, time.Duration((1 + 160*r.Float64()) * float64(time.Hour)), mbps})
			}
			e.draw(r, p, med, z, &slow, hangs)
			n.nodes[fmt.Sprintf("%s-%02d", prefix, i)] = e
			i++
		}
	}
	slices.SortFunc(past, func(a, b evalTry) int { return cmp.Compare(b.ago, a.ago) })
	return n, past
}

// events draws a Poisson process: start and length in seconds.
func events(r *rand.Rand, perHour, short, long, longShare float64, do func(from, to int, depth float64)) {
	for at := r.ExpFloat64() * 3600 / perHour; at < evalSecs; at += r.ExpFloat64() * 3600 / perHour {
		d := r.ExpFloat64() * short
		if r.Float64() < longShare {
			d = r.ExpFloat64() * long
		}
		do(int(at), min(evalSecs, int(at+d)+1), r.Float64())
	}
}

// draw fixes what the node does in the hour: med is its rate, and z how much
// more often it is in trouble than most.
func (e *evalNode) draw(r *rand.Rand, p site, med, z float64, slow *[evalSecs]float64, groupHangs [][2]int) {
	x := 0.35 * r.NormFloat64()
	for s := range e.rate {
		x += -x/600 + 0.35*math.Sqrt(2.0/600)*r.NormFloat64()
		e.rate[s] = float32(med * math.Exp(x) * slow[s] * 1e6 / 8)
	}
	scale := func(from, to int, by float64) {
		for s := from; s < to; s++ {
			e.rate[s] *= float32(by)
		}
	}
	hang := func(from, to int, _ float64) { scale(from, to, 0); e.kills = append(e.kills, float64(from)) }
	z = min(z, 8)
	events(r, p.sags*z, 120, 600, 0.2, func(from, to int, depth float64) { scale(from, to, 0.03+0.37*depth) })
	events(r, p.hangs*z, 45, 900, 0.2, hang)
	odds := p.dead / (1 - p.dead) * z
	events(r, odds*2, 1800, 0, 0, hang)
	if r.Float64() < odds/(1+odds) {
		hang(0, min(evalSecs, int(r.ExpFloat64()*1800)+1), 0)
	}
	for _, v := range groupHangs {
		hang(v[0], v[1], 0)
	}
	events(r, p.downs, 60, 900, 0.3, func(from, to int, _ float64) {
		hang(from, to, 0)
		for s := from; s < to; s++ {
			e.down[s] = true
		}
	})
	events(r, p.kills, 1, 0, 0, func(from, _ int, _ float64) { e.kills = append(e.kills, float64(from)) })
	slices.Sort(e.kills)
}

func (n *evalNet) now() float64 { return time.Since(n.t0).Seconds() }

func (n *evalNet) saw(ip string) {
	m := min(len(n.seen)-1, int(n.now()/60))
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.seen[m] == nil {
		n.seen[m] = map[string]bool{}
	}
	n.seen[m][ip] = true
}

func (e *evalNode) sec() int { return min(evalSecs-1, int(e.net.now())) }

// killed reports whether a connection opened at born has died since.
func (e *evalNode) killed(born float64) bool {
	i, _ := slices.BinarySearch(e.kills, born)
	return i < len(e.kills) && e.kills[i] <= e.net.now()
}

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-t.C:
		return nil
	}
}

func hangOn(ctx context.Context) error { <-ctx.Done(); return context.Cause(ctx) }

func (e evalPool) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, host := req.Context(), req.URL.Host
	video := strings.HasPrefix(req.URL.Path, "/Videos/") || host == "cdn.test"
	e.net.mu.Lock()
	born, reused, pool := 0.0, false, e.key(host)
	for q := e.idle[pool]; len(q) > 0 && !reused; q = e.idle[pool] {
		c := q[len(q)-1]
		e.idle[pool] = q[:len(q)-1]
		if e.net.now()-c.used < 90 { // http.Transport's IdleConnTimeout
			born, reused = c.born, true
		}
	}
	e.net.mu.Unlock()
	if !reused {
		if e.down[e.sec()] {
			if err := pause(ctx, time.Second); err != nil {
				return nil, err
			}
			return nil, errors.New("connect error")
		}
		if err := pause(ctx, 3*e.rtt); err != nil {
			return nil, err
		}
		born = e.net.now()
	}
	if t := httptrace.ContextClientTrace(ctx); t != nil && t.WroteRequest != nil {
		t.WroteRequest(httptrace.WroteRequestInfo{})
	}
	if video {
		e.net.saw(e.ip)
	}
	if reused && e.killed(born) || e.down[e.sec()] || video && e.mute && e.rate[e.sec()] == 0 {
		return nil, hangOn(ctx)
	}
	if err := pause(ctx, e.rtt); err != nil {
		return nil, err
	}
	resp := &http.Response{Status: "200 OK", StatusCode: 200, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{}, Request: req, Body: http.NoBody}
	switch {
	case host == "1.1.1.1":
		resp.Body = io.NopCloser(strings.NewReader("ip=" + e.ip + "\n"))
	case host == "cdn.test":
		first, last, _ := parseRange(req.Header.Get("Range"))
		if last < 0 || last >= e.net.total {
			last = e.net.total - 1
		}
		resp.StatusCode, resp.Status = 206, "206 Partial Content"
		resp.ContentLength = last - first + 1
		resp.Header.Set("ETag", `"v1"`)
		resp.Header.Set("Accept-Ranges", "bytes")
		resp.Header.Set("Content-Length", fmt.Sprint(resp.ContentLength))
		resp.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, e.net.total))
		resp.Body = &evalBody{e: e.evalNode, pool: pool, ctx: ctx, left: resp.ContentLength, born: born, start: e.net.now(), closed: make(chan struct{})}
		return resp, nil
	case video:
		resp.StatusCode, resp.Status = 302, "302 Found"
		resp.Header.Set("Location", "http://cdn.test/film?sig="+e.ip)
	}
	e.keep(pool, born)
	return resp, nil
}

func (e *evalNode) keep(pool string, born float64) {
	e.net.mu.Lock()
	defer e.net.mu.Unlock()
	if len(e.idle[pool]) < 8 {
		e.idle[pool] = append(e.idle[pool], evalConn{born, e.net.now()})
	}
}

// evalBody delivers a stretch at the node's rate, shared with its other
// reads, after a slow start.
type evalBody struct {
	e           *evalNode
	pool        string
	ctx         context.Context
	left        int64
	born, start float64
	noted       float64
	once        sync.Once
	closed      chan struct{}
}

func (b *evalBody) Read(p []byte) (int, error) {
	if b.left == 0 {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), b.left))
	need := float64(n)
	e := b.e
	e.net.mu.Lock()
	e.active++
	e.net.mu.Unlock()
	defer func() { e.net.mu.Lock(); e.active--; e.net.mu.Unlock() }()
	t := time.NewTimer(time.Hour)
	defer t.Stop()
	for need > 0.5 {
		now := e.net.now()
		rate, wait := float64(e.rate[min(evalSecs-1, int(now))]), math.Floor(now)+1-now+1e-6
		if rate == 0 || e.killed(b.born) {
			rate = 0 // until the reader gives up: a node that is back does not revive it
			wait = 3600
		} else {
			e.net.mu.Lock()
			rate *= min(e.perCon, 1/float64(e.active))
			e.net.mu.Unlock()
			rtt := e.rtt.Seconds()
			rate = min(rate, 64<<10/rtt*math.Exp2(min(30, (now-b.start)/rtt)))
			wait = min(wait, need/rate, rtt)
		}
		t.Reset(time.Duration(math.Ceil(wait * 1e9)))
		select {
		case <-b.ctx.Done():
			return 0, context.Cause(b.ctx)
		case <-b.closed:
			return 0, http.ErrBodyReadAfterClose
		case <-t.C:
		}
		need -= rate * wait
	}
	if now := e.net.now(); now-b.noted > 20 {
		b.noted = now
		e.net.saw(e.ip)
	}
	b.left -= int64(n)
	e.net.mu.Lock()
	e.net.bytes += int64(n)
	e.net.mu.Unlock()
	return n, nil
}

func (b *evalBody) Close() error {
	b.once.Do(func() {
		close(b.closed)
		if b.left == 0 {
			b.e.keep(b.pool, b.born)
		}
	})
	return nil
}

// evalPlayer buffers up to 30 s, starts with 2.5 s and goes on after a stall
// with 5 s, as ExoPlayer does.
type evalPlayer struct {
	header  http.Header
	bps     float64 // bytes a second it plays
	buf     float64
	at      time.Time
	playing bool
	need    float64
	since   time.Time // it has waited
	why     string    // start, seek or stall
	waits   map[string][]float64
	got     int64 // bytes of this request
	status  int
}

func (p *evalPlayer) tick() {
	now := time.Now()
	if use := p.bps * now.Sub(p.at).Seconds(); p.playing {
		if use >= p.buf {
			p.playing, p.why, p.need = false, "stall", 5
			p.since = p.at.Add(time.Duration(p.buf / p.bps * 1e9))
			use = p.buf
		}
		p.buf -= use
	}
	p.at = now
}

func (p *evalPlayer) wait(why string, need float64) {
	p.tick()
	p.done()
	p.buf, p.playing, p.why, p.need, p.since = 0, false, why, need, time.Now()
}

// done closes the wait under way.
func (p *evalPlayer) done() {
	if !p.playing && p.why != "" {
		p.waits[p.why] = append(p.waits[p.why], time.Since(p.since).Seconds())
	}
}

func (p *evalPlayer) Header() http.Header { return p.header }
func (p *evalPlayer) WriteHeader(s int)   { p.status = cmp.Or(p.status, s) }
func (p *evalPlayer) Flush()              {}
func (p *evalPlayer) Write(b []byte) (int, error) {
	if p.status >= 400 {
		return len(b), nil
	}
	for n := 0; n < len(b); {
		k := min(256<<10, len(b)-n)
		time.Sleep(time.Duration(float64(k) / 60e6 * 1e9)) // the LAN
		if p.tick(); p.playing && p.buf > 30*p.bps {
			time.Sleep(time.Duration((p.buf - 30*p.bps) / p.bps * 1e9))
			p.tick()
		}
		p.buf += float64(k)
		if !p.playing && p.buf >= p.need*p.bps {
			p.done()
			p.playing = true
		}
		n += k
		p.got += int64(k)
	}
	return len(b), nil
}

// evalLog counts what Embolt logs.
type evalLog struct {
	mu    sync.Mutex
	n     map[string]int
	ahead []float64
	tests [][3]float64 // of each test: the node, what it delivered in Mbps, and the rate believed before
	was   map[string]float64
	out   io.Writer
}

func (l *evalLog) Enabled(_ context.Context, v slog.Level) bool { return v >= slog.LevelInfo }
func (l *evalLog) WithAttrs([]slog.Attr) slog.Handler           { return l }
func (l *evalLog) WithGroup(string) slog.Handler                { return l }
func (l *evalLog) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := r.Message
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "reason" && (key == "switched") {
			key += " " + a.Value.String()
		}
		if a.Key == "ahead_s" && r.Message == "session" {
			l.ahead = append(l.ahead, a.Value.Float64())
		}
		return true
	})
	attr := func(k string) (v slog.Value) {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == k {
				v = a.Value
			}
			return a.Key != k
		})
		return v
	}
	switch r.Message {
	case "explore":
		if v, ok := attr("node_mbps").Any().(float64); ok {
			l.was[attr("node").String()] = v
		}
	case "explored":
		n, mbps := attr("node").String(), 0.0
		if attr("err").String() == "" {
			mbps = attr("mbps").Float64()
		}
		l.tests = append(l.tests, [3]float64{float64(evalNumber(n)), mbps, l.was[n]})
	}
	l.n[key]++
	if l.out != nil {
		fmt.Fprintf(l.out, "%s %s", r.Time.Format("04:05.0"), r.Message)
		r.Attrs(func(a slog.Attr) bool { fmt.Fprintf(l.out, " %s=%v", a.Key, a.Value); return true })
		fmt.Fprintln(l.out)
	}
	return nil
}

// TestBest prints how long the viewer of each film must wait at best: someone who knew
// every node's future, and moved at no cost, reading through any node, or
// through the best 4 exit IPs for the whole film.
func TestBest(t *testing.T) {
	lo, hi := evalSeeds()
	for _, name := range strings.Split(os.Getenv("EVAL_SITES"), ",") {
		for seed := lo; seed < hi; seed++ {
			n, _ := newEvalNet(name, seed, "x")
			var all []*evalNode
			for _, name := range slices.Sorted(maps.Keys(n.nodes)) {
				all = append(all, n.nodes[name])
			}
			ips := map[string][]*evalNode{}
			var names []string
			for _, e := range all {
				if ips[e.ip] == nil {
					names = append(names, e.ip)
				}
				ips[e.ip] = append(ips[e.ip], e)
			}
			four := math.Inf(1)
			var pick func(from int, set []*evalNode, left int)
			pick = func(from int, set []*evalNode, left int) {
				if left == 0 {
					four = min(four, n.best(seed, set))
					return
				}
				for i := from; i <= len(names)-left && four > 0; i++ {
					pick(i+1, append(slices.Clip(set), ips[names[i]]...), left-1)
				}
			}
			pick(0, nil, 4)
			fmt.Printf("BEST %s %d %.0f %.0f\n", name, seed, n.best(seed, all), four)
		}
	}
}

// best is the seconds a viewer waits, starts and seeks included, when each
// second is read through the fastest node of set.
func (n *evalNet) best(seed int, set []*evalNode) (wait float64) {
	bps := n.bitrate * 1e6 / 8
	seeks, _ := evalSeeks(seed)
	buf, playing, need := 0.0, false, 2.5
	for s := range int(evalLength / time.Second) {
		if d := time.Duration(s) * time.Second; d == seeks[0].Truncate(time.Second) || d == seeks[1].Truncate(time.Second) {
			buf, playing, need = 0, false, 2.5
		}
		top := float32(0)
		for _, e := range set {
			top = max(top, e.rate[s+int(evalWarm/time.Second)])
		}
		buf = min(150, buf+float64(top)/bps)
		if !playing && buf >= need {
			playing = true
		}
		switch {
		case playing && buf >= 1:
			buf--
		case playing:
			playing, need = false, 5
			wait += 1 - buf
			buf = 0
		default:
			wait++
		}
	}
	return wait
}

func evalSeeds() (lo, hi int) {
	from, to, _ := strings.Cut(cmp.Or(os.Getenv("EVAL_SEEDS"), "0-1"), "-")
	lo, _ = strconv.Atoi(from)
	hi, _ = strconv.Atoi(to)
	return lo, hi
}

// evalSeeks says when the viewer jumps, or stops, and to which second of the film.
func evalSeeks(seed int) ([]time.Duration, []float64) {
	r := rand.New(rand.NewPCG(uint64(seed), 7))
	return []time.Duration{time.Duration((8 + 6*r.Float64()) * float64(time.Minute)), time.Duration((22 + 8*r.Float64()) * float64(time.Minute)), evalLength},
		[]float64{0, 3600 * (1 + 0.3*r.Float64()), 3600 * (2 + 0.2*r.Float64())}
}

func TestEval(t *testing.T) {
	out := os.Stdout
	if path := os.Getenv("EVAL_OUT"); path != "" {
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		out = f
	}
	w := bufio.NewWriter(out)
	defer w.Flush()
	lo, hi := evalSeeds()
	var fakes sync.Map
	nodes.Fake = func(n *nodes.Node, control bool) http.RoundTripper {
		if e, ok := fakes.Load(n.Name); ok {
			return evalPool{e.(*evalNode), control}
		}
		return nil
	}
	for _, name := range strings.Split(cmp.Or(os.Getenv("EVAL_SITES"), "steady,shaky"), ",") {
		for seed := lo; seed < hi; seed++ {
			t.Run(fmt.Sprintf("%s-%d", name, seed), func(t *testing.T) {
				dir := t.TempDir()
				synctest.Test(t, func(t *testing.T) {
					res := evalRun(t, name, seed, dir, &fakes)
					json.NewEncoder(w).Encode(res)
				})
			})
		}
	}
}

// evalNumber is the node's place in the subscription, the end of its name.
func evalNumber(name string) int {
	i, _ := strconv.Atoi(name[len(name)-2:])
	return i
}

func evalRun(t *testing.T, name string, seed int, dir string, fakes *sync.Map) map[string]any {
	prefix := fmt.Sprintf("%s-%d", name, seed)
	net, past := newEvalNet(name, seed, prefix)
	logs := &evalLog{n: map[string]int{}, was: map[string]float64{}}
	if os.Getenv("EVAL_LOG") != "" {
		logs.out = os.Stderr
	}
	slog.SetDefault(slog.New(logs))
	yaml := ""
	for i, n := range slices.Sorted(maps.Keys(net.nodes)) {
		yaml += fmt.Sprintf("  - {name: %s, type: direct, routing-mark: %d}\n", n, i+1)
	}
	for n, e := range net.nodes {
		fakes.Store(n, e)
	}
	cfg, err := config.Parse([]byte("upstream: {url: http://emby.test}\nproxies:\n" + yaml + "data_dir: " + dir + "\n" +
		strings.ReplaceAll(os.Getenv("EVAL_CONFIG"), `\n`, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Media.CacheMB = 0 // the memory stands in for the disk: see eval/run.py
	store := config.Static(cfg)
	ctx, cancel := context.WithCancel(t.Context())
	pool := nodes.NewPool(store)
	go pool.Run(ctx)
	for len(pool.All()) == 0 {
		time.Sleep(time.Millisecond)
	}
	stats := measure.NewStats()
	byNumber := map[int]*nodes.Node{}
	for _, n := range pool.All() {
		byNumber[evalNumber(n.Name)] = n
	}
	for _, y := range past {
		n, at := byNumber[y.node], time.Now().Add(-y.ago)
		if y.mbps > 1 {
			stats.Record(n, measure.Sample{Kind: measure.KindExplore, Bytes: int64(y.mbps * 1e6 / 8 * 2), Dur: 2 * time.Second, Time: at})
		}
	}
	ctrl := control.New(store, pool, stats)
	go ctrl.Run(ctx)
	prof, _ := profile.Open("")
	s := New(store, ctrl, stats, cache.Open(dir, 1<<20), prof)
	s.catalog.sources["ms"] = net.bitrate
	s.catalog.items["42"] = net.bitrate
	time.Sleep(evalWarm - time.Since(net.t0))

	// One film: from its start, with two seeks past what is buffered.
	begin := time.Now()
	p := &evalPlayer{bps: net.bitrate * 1e6 / 8, at: begin, waits: map[string][]float64{}}
	seeks, targets := evalSeeks(seed)
	breaks := 0
	for i, until := range seeks {
		pos := int64(targets[i] * p.bps)
		if i == 0 {
			p.wait("start", 2.5)
		} else {
			p.wait("seek", 2.5)
		}
		rctx, stop := context.WithDeadline(ctx, begin.Add(until))
		for rctx.Err() == nil {
			req, _ := http.NewRequestWithContext(rctx, http.MethodGet, "/Videos/42/stream.mkv?Static=true&MediaSourceId=ms&DeviceId=d&api_key=k", nil)
			req.URL = &url.URL{Path: req.URL.Path, RawQuery: req.URL.RawQuery}
			req.RemoteAddr = "192.0.2.1:1"
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", pos))
			p.header, p.got, p.status = http.Header{}, 0, 0
			s.ServeHTTP(&cutWriter{p, rctx}, req)
			pos += p.got
			if rctx.Err() == nil {
				breaks++
				pause(rctx, time.Second)
			}
		}
		stop()
	}
	p.tick()
	p.done()
	took := time.Since(begin).Seconds()
	time.Sleep(3 * time.Minute) // the file closes once its player is gone
	s.Close()
	cancel()
	time.Sleep(time.Minute)

	// Exit IPs in the 15 minutes up to each minute of play.
	var ips []int
	for m := 1; m <= int(evalLength/time.Minute); m++ {
		in := map[string]bool{}
		for _, seen := range net.seen[max(0, m-14) : m+1] {
			for ip := range seen {
				in[ip] = true
			}
		}
		ips = append(ips, len(in))
	}
	sum := func(v []float64) (s float64) {
		for _, x := range v {
			s += x
		}
		return
	}
	calm := 0
	for _, a := range logs.ahead {
		if a >= 60 {
			calm++
		}
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	return map[string]any{"site": name, "seed": seed, "secs": took, "stall_s": sum(p.waits["stall"]), "stalls": len(p.waits["stall"]),
		"stall_max": slices.Max(append(p.waits["stall"], 0)), "start_s": sum(p.waits["start"]), "seek_s": sum(p.waits["seek"]), "breaks": breaks, "ips": ips,
		"gb": float64(net.bytes) / 1e9, "calm": float64(calm) / float64(max(1, len(logs.ahead))), "log": logs.n, "need": 1.2 * net.bitrate, "tests": logs.tests, "past": pastTries(past)}
}

func pastTries(past []evalTry) (out [][2]float64) {
	for _, y := range past {
		out = append(out, [2]float64{float64(y.node), y.mbps})
	}
	return
}

// cutWriter fails once the player closed its connection.
type cutWriter struct {
	*evalPlayer
	ctx context.Context
}

func (w *cutWriter) Write(b []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.evalPlayer.Write(b)
}
