package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"github.com/zhousiru/embolt/internal/config"
	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
)

// bench measures how a media file's delivery scales with connections: one
// open-ended stream, as a feed reads today, against N connections that read
// the file in pieces, through one node or several at once. It answers
// whether striping a read raises the rate a session gets, and whether it
// holds the rate steadier, before Embolt reads that way.
//
// It signs in to the Emby server as a device of its own, named
// "embolt-bench", and signs out when it ends. Credentials come from the
// environment, never from flags, so they stay out of process listings:
// EMBOLT_BENCH_TOKEN, or EMBOLT_BENCH_USER and EMBOLT_BENCH_PASSWORD.

const benchUsage = `usage: embolt bench -item <id> [flags]

Measures one media file's delivery through Embolt's nodes: one open-ended
stream against N connections reading pieces, per node, and optionally across
nodes at once. Credentials come from the environment: EMBOLT_BENCH_TOKEN, or
EMBOLT_BENCH_USER and EMBOLT_BENCH_PASSWORD.

flags:
`

func bench(args []string) error {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, benchUsage); fs.PrintDefaults() }
	path := fs.String("config", "/config/config.yaml", "config file")
	item := fs.String("item", "", "Emby item ID to read (required)")
	source := fs.String("source", "", "MediaSourceId (default: the item's first)")
	match := fs.String("nodes", "", "regexp of node names to test (default: the -top best by estimate)")
	top := fs.Int("top", 4, "test the N nodes with the best rate estimate, when -nodes is empty")
	connList := fs.String("conns", "1,2,4", "connection counts for the piece runs")
	pieceMB := fs.Int("piece", 16, "piece size in MiB")
	secs := fs.Duration("secs", 25*time.Second, "length of each run")
	mix := fs.Bool("mix", false, "also run every tested node at once, each with the largest -conns")
	rounds := fs.Int("rounds", 1, "repeat the whole plan, to see the rate move over time")
	crossLink := fs.Bool("crosslink", false, "only test whether a link resolved through one node serves through the others")
	jsonOut := fs.String("json", "", "also write every run as a JSON line to this file")
	fs.Parse(args)
	if *item == "" {
		fs.Usage()
		os.Exit(2)
	}
	conns, err := parseInts(*connList)
	if err != nil {
		return fmt.Errorf("-conns: %w", err)
	}

	store, err := config.Open(*path)
	if err != nil {
		return err
	}
	cfg := store.Load()
	if err := nodes.UseDNS(cfg.DNS); err != nil {
		return err
	}
	stats := measure.NewStats()
	if err := stats.Restore(filepath.Join(cfg.DataDir, "estimates.json")); err != nil {
		fmt.Fprintln(os.Stderr, "bench: no estimates:", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := nodes.NewPool(store)
	go pool.Run(ctx)
	select {
	case <-pool.Updated():
	case <-time.After(90 * time.Second):
		return errors.New("no node list within 90 s")
	}
	picked, err := pickNodes(pool.All(), stats, *match, *top)
	if err != nil {
		return err
	}

	base := cfg.Upstream.Base()
	em, err := signIn(ctx, base, picked[0])
	if err != nil {
		return err
	}
	defer em.signOut()
	file, err := em.playbackInfo(ctx, *item, *source)
	if err != nil {
		return err
	}
	fmt.Printf("file %s: %.1f GiB, %.1f Mbps, source %s\n",
		file.name, float64(file.size)/(1<<30), file.mbps, file.source)
	fmt.Printf("nodes: %s\n\n", strings.Join(names(picked), ", "))

	if *crossLink {
		return crossLinks(ctx, picked, file)
	}

	var plan [][]lane
	for _, n := range picked {
		plan = append(plan, []lane{{n, 1, true}})
		for _, c := range conns {
			plan = append(plan, []lane{{n, c, false}})
		}
	}
	if *mix && len(picked) > 1 {
		var all []lane
		for _, n := range picked {
			all = append(all, lane{n, slices.Max(conns), false})
		}
		plan = append(plan, all)
	}

	var out *json.Encoder
	if *jsonOut != "" {
		f, err := os.Create(*jsonOut)
		if err != nil {
			return err
		}
		defer f.Close()
		out = json.NewEncoder(f)
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "time\tnodes\tmode\tconns\tresolve_ms\tfirst_ms\tttfb_ms\tMB\tmbps\tsteady\tp10_1s\tmin_1s\t×bitrate\treqs\terrs\t")
	tw.Flush()
	for round := range *rounds {
		for _, lanes := range plan {
			r := run(ctx, em, file, lanes, int64(*pieceMB)<<20, *secs)
			r.Round = round
			r.print(tw, file.mbps)
			tw.Flush()
			if out != nil {
				out.Encode(r)
			}
			time.Sleep(time.Second)
		}
	}
	return nil
}

func parseInts(s string) ([]int, error) {
	var out []int
	for f := range strings.SplitSeq(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || n < 1 || n > 16 {
			return nil, fmt.Errorf("want 1..16, got %q", f)
		}
		out = append(out, n)
	}
	return out, nil
}

// pickNodes takes the nodes whose names match, or the top by rate estimate
// whose breaker is shut.
func pickNodes(all []*nodes.Node, stats *measure.Stats, match string, top int) ([]*nodes.Node, error) {
	if match != "" {
		re, err := regexp.Compile(match)
		if err != nil {
			return nil, fmt.Errorf("-nodes: %w", err)
		}
		var out []*nodes.Node
		for _, n := range all {
			if re.MatchString(n.Name) {
				out = append(out, n)
			}
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("-nodes %q matches none of %d nodes", match, len(all))
		}
		return out, nil
	}
	now := time.Now()
	var cands []*nodes.Node
	for _, n := range all {
		if st := stats.State(n); st.Rate.Measured() && !st.Open(now) {
			cands = append(cands, n)
		}
	}
	slices.SortFunc(cands, func(a, b *nodes.Node) int {
		return cmp.Compare(stats.State(b).Rate.Value, stats.State(a).Rate.Value)
	})
	if len(cands) == 0 {
		return nil, errors.New("no node has a rate estimate; name some with -nodes")
	}
	return cands[:min(top, len(cands))], nil
}

func names(ns []*nodes.Node) []string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = n.Name
	}
	return out
}

// emby is a signed-in session on the Emby server.
type emby struct {
	base     *url.URL
	node     *nodes.Node // carries the API calls
	token    string
	signedIn bool // by bench, so it signs out
}

const benchAuth = `MediaBrowser Client="Embolt Bench", Device="embolt-bench", DeviceId="embolt-bench", Version="1"`

func signIn(ctx context.Context, base *url.URL, n *nodes.Node) (*emby, error) {
	em := &emby{base: base, node: n}
	if em.token = os.Getenv("EMBOLT_BENCH_TOKEN"); em.token != "" {
		return em, nil
	}
	user, pass := os.Getenv("EMBOLT_BENCH_USER"), os.Getenv("EMBOLT_BENCH_PASSWORD")
	if user == "" {
		return nil, errors.New("set EMBOLT_BENCH_TOKEN, or EMBOLT_BENCH_USER and EMBOLT_BENCH_PASSWORD")
	}
	body, _ := json.Marshal(map[string]string{"Username": user, "Pw": pass})
	var res struct{ AccessToken string }
	if err := em.call(ctx, http.MethodPost, "Users/AuthenticateByName", nil, body, &res); err != nil {
		return nil, fmt.Errorf("sign in: %w", err)
	}
	em.token, em.signedIn = res.AccessToken, true
	return em, nil
}

func (em *emby) signOut() {
	if !em.signedIn {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := em.call(ctx, http.MethodPost, "Sessions/Logout", nil, nil, nil); err != nil {
		fmt.Fprintln(os.Stderr, "bench: sign out:", err)
	}
}

// call sends one API request through the node's control transport.
func (em *emby) call(ctx context.Context, method, path string, q url.Values, body []byte, into any) error {
	u := em.base.JoinPath(path)
	u.RawQuery = q.Encode()
	req, _ := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	req.Header.Set("X-Emby-Authorization", benchAuth)
	req.Header.Set("Content-Type", "application/json")
	if em.token != "" {
		req.Header.Set("X-Emby-Token", em.token)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := (&http.Client{Transport: em.node.Control()}).Do(req.WithContext(ctx))
	if err != nil {
		return redact(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	if into == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(into)
}

// redact drops the URL from a transport error: it may carry a token.
func redact(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
}

type mediaFile struct {
	name, source string
	size         int64
	mbps         float64
	url          *url.URL // static stream, with the token
}

func (em *emby) playbackInfo(ctx context.Context, item, source string) (mediaFile, error) {
	var res struct {
		MediaSources []struct {
			Id, Name string
			Size     int64
			Bitrate  float64
		}
	}
	if err := em.call(ctx, http.MethodGet, "Items/"+item+"/PlaybackInfo", nil, nil, &res); err != nil {
		return mediaFile{}, fmt.Errorf("playback info: %w", err)
	}
	for _, ms := range res.MediaSources {
		if source != "" && ms.Id != source {
			continue
		}
		if ms.Size <= 0 {
			return mediaFile{}, fmt.Errorf("source %s has no size", ms.Id)
		}
		u := em.base.JoinPath("Videos", item, "stream")
		u.RawQuery = url.Values{"Static": {"true"}, "MediaSourceId": {ms.Id}, "api_key": {em.token}}.Encode()
		return mediaFile{name: ms.Name, source: ms.Id, size: ms.Size, mbps: ms.Bitrate / 1e6, url: u}, nil
	}
	return mediaFile{}, fmt.Errorf("item %s has no media source %q", item, source)
}

// lane is one node's share of a run: conns connections, reading pieces, or
// one open-ended stream as a feed does.
type lane struct {
	node   *nodes.Node
	conns  int
	stream bool
}

// result is one run. Steady leaves out the first 2 s of ramp; P10 and Min are
// over 1 s windows after it, the dips a player's buffer must ride out.
type result struct {
	Round     int       `json:"round"`
	At        time.Time `json:"at"`
	Nodes     []string  `json:"nodes"`
	Mode      string    `json:"mode"`
	Conns     int       `json:"conns"`
	ResolveMs []float64 `json:"resolve_ms"` // following the server's redirect, per lane, before the run
	Hosts     []string  `json:"hosts"`      // where the bytes came from, per lane
	FirstMs   float64   `json:"first_ms"`   // the run's first byte, after its start
	TTFBms    float64   `json:"ttfb_ms"`    // median time to first byte of a request
	Bytes     int64     `json:"bytes"`
	Mbps      float64   `json:"mbps"`
	Steady    float64   `json:"steady_mbps"`
	P10       float64   `json:"p10_1s_mbps"`
	Min       float64   `json:"min_1s_mbps"`
	PerSec    []float64 `json:"per_sec_mbps"`
	ByNode    []float64 `json:"by_node_mbps"`
	Reqs      int       `json:"requests"`
	Errs      []string  `json:"errors"`
}

func (r result) print(w io.Writer, bitrate float64) {
	ratio := ""
	if bitrate > 0 {
		ratio = fmt.Sprintf("%.2f", r.P10/bitrate)
	}
	nodes := strings.Join(r.Nodes, "+")
	if len(r.Nodes) > 1 {
		nodes = fmt.Sprintf("%d nodes", len(r.Nodes))
	}
	fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%.0f\t%.0f\t%.0f\t%d\t%.1f\t%.1f\t%.1f\t%.1f\t%s\t%d\t%d\t\n",
		r.At.Local().Format("15:04:05"), nodes, r.Mode, r.Conns, slices.Max(r.ResolveMs), r.FirstMs, r.TTFBms, r.Bytes>>20,
		r.Mbps, r.Steady, r.P10, r.Min, ratio, r.Reqs, len(r.Errs))
	if len(r.Nodes) > 1 {
		for i, n := range r.Nodes {
			fmt.Fprintf(w, "\t  %s\t\t\t\t\t\t\t%.1f\t\t\t\t\t\t\t\n", n, r.ByNode[i])
		}
	}
	for _, e := range r.Errs[:min(3, len(r.Errs))] {
		fmt.Fprintf(w, "\t  error: %s\t\t\t\t\t\t\t\t\t\t\t\t\t\t\n", e)
	}
}

// run reads the file for d from a random point past its first tenth, every
// lane at once, the piece lanes taking pieces in order from one queue.
func run(ctx context.Context, em *emby, file mediaFile, lanes []lane, piece int64, d time.Duration) result {
	r := result{At: time.Now(), Mode: "pieces", ByNode: make([]float64, len(lanes))}
	for _, l := range lanes {
		r.Nodes = append(r.Nodes, l.node.Name)
		r.Conns += l.conns
		if l.stream {
			r.Mode = "stream"
		}
	}
	span := max(0, file.size-int64(float64(d.Seconds())*400e6/8)) // room for 400 Mbps
	start := file.size / 10
	if span > start {
		start += rand.Int64N(span - start)
	}
	start -= start % (1 << 20)

	targets := make([]*url.URL, len(lanes))
	trs := make([]*http.Transport, len(lanes))
	for i, l := range lanes {
		trs[i] = l.node.Media().(*http.Transport).Clone() // a pool of its own, kept alive between pieces
		trs[i].MaxIdleConnsPerHost = l.conns
		defer trs[i].CloseIdleConnections()
		t := time.Now()
		var err error
		targets[i], err = resolve(ctx, trs[i], file.url, start)
		r.ResolveMs = append(r.ResolveMs, float64(time.Since(t).Milliseconds()))
		if err != nil {
			r.Errs = append(r.Errs, "resolve: "+err.Error())
		}
		r.Hosts = append(r.Hosts, targets[i].Host)
	}

	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	t0 := time.Now()
	var firstAt atomic.Int64 // ns after t0 of the run's first byte, 0 until then
	buckets := make([]atomic.Int64, int(d/(250*time.Millisecond))+2)
	laneBytes := make([]atomic.Int64, len(lanes))
	var next atomic.Int64
	next.Store(start)
	var mu sync.Mutex
	var ttfbs []float64
	note := func(ttfb time.Duration, err error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err != nil:
			r.Errs = append(r.Errs, err.Error())
		case ttfb < 0: // a request sent
			r.Reqs++
		default:
			ttfbs = append(ttfbs, float64(ttfb.Milliseconds()))
		}
	}
	count := func(i, n int) {
		firstAt.CompareAndSwap(0, int64(time.Since(t0)))
		laneBytes[i].Add(int64(n))
		if b := int(time.Since(t0) / (250 * time.Millisecond)); b < len(buckets) {
			buckets[b].Add(int64(n))
		}
	}

	var wg sync.WaitGroup
	for i, l := range lanes {
		tr, target := trs[i], targets[i]
		for range l.conns {
			wg.Go(func() {
				if l.stream {
					read(ctx, tr, target, start, -1, func(n int) { count(i, n) }, note)
					return
				}
				for ctx.Err() == nil {
					first := next.Add(piece) - piece
					if first >= file.size {
						return
					}
					read(ctx, tr, target, first, min(first+piece, file.size)-1, func(n int) { count(i, n) }, note)
				}
			})
		}
	}
	wg.Wait()
	el := time.Since(t0).Seconds()

	for i := range lanes {
		r.Bytes += laneBytes[i].Load()
		r.ByNode[i] = round1(float64(laneBytes[i].Load()) * 8 / el / 1e6)
	}
	r.Mbps = round1(float64(r.Bytes) * 8 / el / 1e6)
	r.FirstMs = float64(time.Duration(firstAt.Load()).Milliseconds())
	from := int(time.Duration(firstAt.Load())/(250*time.Millisecond)) + 8 // 2 s past the first byte
	end := min(len(buckets), int(el*4))
	var steady int64
	for b := from; b < end; b++ {
		steady += buckets[b].Load()
	}
	if firstAt.Load() > 0 && end > from {
		r.Steady = round1(float64(steady) * 8 / (float64(end-from) / 4) / 1e6)
	}
	var secs []float64
	for b := from; b+4 <= end; b += 4 {
		var n int64
		for k := b; k < b+4; k++ {
			n += buckets[k].Load()
		}
		secs = append(secs, round1(float64(n)*8/1e6))
	}
	r.PerSec = secs
	if len(secs) > 0 {
		sorted := slices.Sorted(slices.Values(secs))
		r.P10, r.Min = sorted[len(sorted)/10], sorted[0]
	}
	if len(ttfbs) > 0 {
		slices.Sort(ttfbs)
		r.TTFBms = ttfbs[len(ttfbs)/2]
	}
	return r
}

// resolve follows the server's redirect once, as Embolt's link cache does,
// so the pieces go straight to where the bytes are. It keeps the stream URL
// if the first answer is not a redirect.
func resolve(ctx context.Context, tr *http.Transport, u *url.URL, at int64) (*url.URL, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", at, at))
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return u, redact(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return u, fmt.Errorf("answered %s", resp.Status)
	}
	return resp.Request.URL, nil
}

// read fetches bytes first..last (last -1: to the end) until done or ctx
// ends, counting what arrives.
func read(ctx context.Context, tr *http.Transport, u *url.URL, first, last int64, count func(int), note func(time.Duration, error)) {
	rng := fmt.Sprintf("bytes=%d-", first)
	if last >= 0 {
		rng += strconv.FormatInt(last, 10)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	req.Header.Set("Range", rng)
	t0 := time.Now()
	note(-1, nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		if ctx.Err() == nil {
			note(0, redact(err))
		}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		note(0, fmt.Errorf("answered %s", resp.Status))
		return
	}
	buf := make([]byte, 64<<10)
	firstByte := true
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if firstByte {
				note(time.Since(t0), nil)
				firstByte = false
			}
			count(n)
		}
		if err != nil {
			if err != io.EOF && ctx.Err() == nil {
				note(0, redact(err))
			}
			return
		}
	}
}

func round1(x float64) float64 { return math.Round(x*10) / 10 }

// crossLinks resolves the stream's redirect through each node and reads one
// byte through every node from every resolved link: whether a link is bound
// to the exit that resolved it, and what resolving costs.
func crossLinks(ctx context.Context, picked []*nodes.Node, file mediaFile) error {
	trs := make([]*http.Transport, len(picked))
	links := make([]*url.URL, len(picked))
	for i, n := range picked {
		trs[i] = n.Media().(*http.Transport).Clone()
		t := time.Now()
		u, err := resolve(ctx, trs[i], file.url, file.size/2)
		fmt.Printf("resolve via %s: %d ms, host %s, err %v\n", n.Name, time.Since(t).Milliseconds(), u.Host, err)
		if err == nil {
			links[i] = u
		}
	}
	fmt.Println()
	for i, link := range links {
		if link == nil {
			continue
		}
		for j, n := range picked {
			at := file.size/3 + rand.Int64N(file.size/3)
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, link.String(), nil)
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", at, at))
			c, cancel := context.WithTimeout(ctx, 20*time.Second)
			t := time.Now()
			resp, err := trs[j].RoundTrip(req.WithContext(c))
			status := ""
			if err != nil {
				status = redact(err).Error()
			} else {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				status = resp.Status
			}
			cancel()
			fmt.Printf("link of %s via %s: %s in %d ms\n", picked[i].Name, n.Name, status, time.Since(t).Milliseconds())
		}
	}
	return nil
}
