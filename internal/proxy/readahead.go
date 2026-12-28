package proxy

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/zhousiru/embolt/internal/config"
	"github.com/zhousiru/embolt/internal/control"
	"github.com/zhousiru/embolt/internal/nodes"
)

// The read-ahead is shared by a player's connections. A player may read a
// file through many connections and drop one at every jump: across a badly
// interleaved file, a little way back, or to a seek. Each region the player
// reads is a head, and the file's workers fetch from upstream what each
// head will play next, into the store, which every connection reads from.
// What was fetched stays in the store after the player moves on, so a seek
// back, or a return to the file, is answered from it at once.
//
// A file reads through one upstream connection while that one keeps up. When
// it falls short of the bitrate, the file stripes: more connections, up to
// media.connections, each fetching its own stretch ahead, all through the
// session's media node and its one exit IP.

const (
	minAhead      = 8 << 20          // read-ahead never starved, and of a region not the file's main read
	joinReach     = 4 << 20          // a request this far from a head's bytes joins it
	keepIdle      = 30 * time.Second // how long a head outlives its last reader
	maxHeads      = 4                // per file; an idle head gives way to a new one
	mainDecay     = 10 * time.Second // memory of a head's delivery: its share of playback
	revisit       = 10 * time.Second // a head read this recently is still being played
	maxWindowMem  = 256 << 20        // most read-ahead of a file's main read without a disk cache
	maxWindowDisk = 1 << 30          // ...and with one, within a quarter of its budget
	stripeTime    = 6 * time.Second  // of one connection's rate: its stretch while striping
	minStripe     = 8 << 20
	maxStripe     = 64 << 20
	warmEvery     = 30 // steps between keeping a spare connection to upstream
)

var (
	heldBytes = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "embolt_readahead_bytes",
		Help: "Bytes held in read-ahead buffers.",
	})
	mediaRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "embolt_media_requests_total",
		Help: "Ranged media requests, by whether held bytes answered or upstream was asked first.",
	}, []string{"answer"})
	firstByte = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "embolt_media_first_byte_seconds",
		Help:    "Time from a ranged media request to its first byte sent to the player.",
		Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 4, 8, 16},
	})
	upstreamConns = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "embolt_media_connections",
		Help: "Upstream connections fetching media for the read-ahead.",
	})
)

// readAhead holds the store and every file being played. One lock guards it
// all: contents, their blocks, files, heads, readers and workers' places.
type readAhead struct {
	mu       sync.Mutex
	files    map[string]*file
	contents map[string]*content
	held     int64 // bytes in memory

	dir    string // the disk cache; "" without one
	budget int64  // its size in bytes
	onDisk int64
	writes chan blockRef
	quiet  throttle // repeating warnings
	stop   context.CancelFunc
	done   sync.WaitGroup // the disk's goroutines
}

// newReadAhead opens the store, restoring a disk cache under dir of budget
// bytes; an empty dir keeps media in memory only.
func newReadAhead(dir string, budget int64) *readAhead {
	ra := &readAhead{files: map[string]*file{}, contents: map[string]*content{}, dir: dir, budget: budget,
		writes: make(chan blockRef, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	ra.stop = cancel
	if dir != "" {
		ra.load()
		ra.done.Go(func() { ra.writer(ctx) })
		ra.done.Go(func() { ra.keep(ctx) })
	}
	return ra
}

// file is one media file of one session. While it has heads it holds the
// session's controller stream: one step per file judges every region the
// player reads, and moves every worker.
type file struct {
	s       *Server
	ra      *readAhead
	key     string
	c       *content
	heads   []*head
	workers map[*worker]struct{}
	req     *http.Request // outbound template, from the latest request upstream answered

	play       *control.Stream // set by the first request, released with the last head
	bitrate    float64         // Mbps
	fetched    int64           // bytes read from upstream by every worker
	window     int64           // read-ahead of its main read, in bytes
	want       int             // connections for the main read; more while striping
	connRate   float64         // bytes a second one connection delivered lately
	fullSteps  int             // consecutive steps the read-ahead filled
	soloMbps   float64         // what one connection delivered lately, while short
	striped    []float64       // what upstream delivered each step since striping began
	rateNode   *nodes.Node     // the node soloMbps and striped were measured on
	noStripe   *nodes.Node     // striping did not help on this node, until noStripeAt
	noStripeAt time.Time
	filled     bool              // the main read's read-ahead filled since the last step
	limited    bool              // memory held a worker back since the last step
	broken     bool              // a fetch failed with no node left: readers at a gap give up
	probe      *test             // an explore test storing its bytes: workers leave its stretch
	heldOff    time.Time         // the server refused the file: no worker starts by itself before
	allowedOn  map[string]string // by node ID: the request, by requestKey, the server last allowed it
	stop       context.CancelFunc
}

// head is a region of the file a player reads: its connections, and what
// it delivered lately.
type head struct {
	f        *file
	readers  map[*reader]struct{}
	reach    int64     // furthest byte handed to a player
	recent   float64   // bytes handed to players, decaying over mainDecay
	recentAt time.Time // when bytes were last handed, or the head opened
	idle     *time.Timer
	dropped  bool
}

// reader is one player connection reading a head.
type reader struct{ pos int64 }

// contentKey names a file upstream: its path on its host, and the media
// source the player chose. fileKey adds the session reading it.
func contentKey(target *url.URL, r *http.Request) string {
	return strings.Join([]string{target.Host, strings.ToLower(r.URL.Path), query(r.URL, "MediaSourceId")}, "\x00")
}

// The methods below require ra.mu.

func (ra *readAhead) file(s *Server, key, ck string) *file {
	f := ra.files[key]
	if f == nil {
		c := ra.content(ck)
		c.files++
		f = &file{s: s, ra: ra, key: key, c: c, workers: map[*worker]struct{}{}, allowedOn: map[string]string{}, want: 1}
		ra.files[key] = f
	}
	return f
}

// join attaches rd to the head whose region holds its first byte, or is
// about to; it returns nil if none does.
func (f *file) join(rd *reader) *head {
	var best *head
	var bestGap int64 = math.MaxInt64
	for _, h := range f.heads {
		if h.dropped {
			continue
		}
		lo := h.reach
		for o := range h.readers {
			lo = min(lo, o.pos)
		}
		hi := f.c.run(h.reach, h.reach+maxWindowDisk)
		var gap int64 = -1
		switch {
		case rd.pos >= lo-joinReach && rd.pos < lo:
			gap = lo - rd.pos
		case rd.pos >= lo && rd.pos <= hi:
			gap = 0
		case rd.pos > hi && rd.pos <= hi+joinReach:
			gap = rd.pos - hi
		}
		if gap >= 0 && gap < bestGap {
			best, bestGap = h, gap
		}
	}
	if best != nil {
		best.attach(rd)
	}
	return best
}

// open starts a head at rd's first byte, making room for it.
func (f *file) open(rd *reader) *head {
	if len(f.heads) >= maxHeads {
		var oldest *head
		for _, h := range f.heads {
			if len(h.readers) == 0 && (oldest == nil || h.recentAt.Before(oldest.recentAt)) {
				oldest = h
			}
		}
		if oldest != nil {
			oldest.drop()
		}
	}
	h := &head{f: f, reach: rd.pos, readers: map[*reader]struct{}{}, recentAt: time.Now()}
	f.heads = append(f.heads, h)
	h.attach(rd)
	return h
}

func (h *head) attach(rd *reader) {
	h.readers[rd] = struct{}{}
	h.reach = max(h.reach, rd.pos)
	if h.idle != nil {
		h.idle.Stop()
	}
	h.f.c.notify()
}

// detach removes rd. A head left without readers lingers for keepIdle.
func (h *head) detach(rd *reader) {
	delete(h.readers, rd)
	if len(h.readers) > 0 || h.dropped {
		h.f.c.notify()
		return
	}
	ra := h.f.ra
	if h.idle == nil {
		h.idle = time.AfterFunc(keepIdle, func() {
			ra.mu.Lock()
			defer ra.mu.Unlock()
			if len(h.readers) == 0 {
				h.drop()
			}
		})
	} else {
		h.idle.Reset(keepIdle)
	}
	h.f.c.notify()
}

// drop removes a head; a file left with none closes. Its bytes stay in the store.
func (h *head) drop() {
	if h.dropped {
		return
	}
	h.dropped = true
	if h.idle != nil {
		h.idle.Stop()
	}
	f := h.f
	f.heads = slices.DeleteFunc(f.heads, func(o *head) bool { return o == h })
	if len(f.heads) == 0 && f.ra.files[f.key] == f {
		f.close()
	}
	f.c.notify()
}

// advance records that rd handed n bytes to its player.
func (h *head) advance(rd *reader, n int64) {
	rd.pos += n
	h.reach = max(h.reach, rd.pos)
	now := time.Now()
	h.recent = h.decayed(now) + float64(n)
	h.recentAt = now
	h.f.c.notify()
}

func (h *head) decayed(now time.Time) float64 {
	return h.recent * math.Exp(-now.Sub(h.recentAt).Seconds()/mainDecay.Seconds())
}

// playing reports whether a player reads the head: one is connected, or
// read from it within revisit, as a player does that reads two regions of a
// badly interleaved file in turn.
func (h *head) playing(now time.Time) bool {
	return !h.dropped && (len(h.readers) > 0 || now.Sub(h.recentAt) < revisit)
}

// ahead is the bytes held past the furthest byte handed to a player.
func (h *head) ahead() int64 {
	c := h.f.c
	return c.run(h.reach, h.reach+h.f.window+blockSize) - h.reach
}

// fetched reports whether the store holds the rest of the file from the
// head's reach: with nothing left to fetch, it cannot run dry.
func (h *head) fetched() bool {
	c := h.f.c
	return c.known() && c.run(h.reach, c.total) >= c.total
}

// lead returns the file's main read, the head still fetching that delivered
// most lately of those being played, or nil; and what the heads being played
// delivered lately in all, for each one's share of playback.
func (f *file) lead(now time.Time) (main *head, total float64) {
	for _, h := range f.heads {
		if !h.playing(now) {
			continue
		}
		d := h.decayed(now)
		total += d
		if !h.fetched() && (main == nil || d > main.decayed(now)) {
			main = h
		}
	}
	return main, total
}

// short reports whether h holds too little to wait on an explore test: less
// than minAhead, or half its target if that is less.
func (h *head) short() bool {
	return h.ahead() < min(minAhead, h.target()/2)
}

// target is how far the head reads ahead: the file's window for its main
// read; for another region, as long in playback at its share of the bitrate,
// and never under minAhead.
func (h *head) target() int64 {
	now, f := time.Now(), h.f
	main, total := f.lead(now)
	if h == main {
		return f.window
	}
	share := 0.0
	if total > 0 {
		share = h.decayed(now) / total
	}
	return min(f.window, max(minAhead, int64(share*float64(f.window))))
}

// needs reports whether the head wants more fetched: it is being played and
// holds less than its target.
func (h *head) needs(now time.Time) bool {
	return h.playing(now) && h.ahead() < h.target() && !h.fetched()
}

// lo is the lowest byte a reader of the head needs next.
func (h *head) lo() int64 {
	lo := h.reach
	for rd := range h.readers {
		lo = min(lo, rd.pos)
	}
	return lo
}

// stripe is one connection's stretch while the file stripes: stripeTime of
// what one connection delivered lately, or of the bitrate before that, so
// that a stretch's request costs little of its time; and at most half the
// window over the connections, so that every connection's stretch lies
// within the read-ahead, whole blocks.
func (f *file) stripe() int64 {
	rate := f.connRate
	if rate <= 0 {
		rate = f.bitrate * 1e6 / 8
	}
	s := min(maxStripe, max(minStripe, int64(rate*stripeTime.Seconds())))
	s = min(s, max(2*blockSize, f.window/int64(2*max(1, f.want))))
	return alignUp(s)
}

func alignUp(n int64) int64 { return (n + blockSize - 1) / blockSize * blockSize }

// claimed reports whether a worker other than skip fetches pos, or, unless
// the head is urgent, an explore test is to store it; and where that
// stretch ends.
func (f *file) claimed(pos int64, skip *worker, urgent bool) (int64, bool) {
	for w := range f.workers {
		if w != skip && w.off <= pos && pos < w.end {
			return w.end, true
		}
	}
	if t := f.probe; t != nil && !urgent && t.at <= pos && pos <= t.end {
		return t.end + 1, true
	}
	return 0, false
}

// yield cuts short, at pos, the stretch of a worker fetching for another head
// that is further than joinReach from pos. A job may run to the file's end,
// so without this a seek past it would wait on a worker that will not come:
// it stops reading, to let the seek go first.
func (f *file) yield(h *head, pos int64, skip *worker) {
	for w := range f.workers {
		if w != skip && w.h != h && pos < w.end && pos-w.off > joinReach {
			w.end = pos
		}
	}
}

// nextClaim returns the first byte after pos that another worker claims, or
// an explore test, unless the head is urgent.
func (f *file) nextClaim(pos, limit int64, skip *worker, urgent bool) int64 {
	for w := range f.workers {
		if w != skip && w.off > pos && w.off < limit {
			limit = w.off
		}
	}
	if t := f.probe; t != nil && !urgent && t.at > pos && t.at < limit {
		limit = t.at
	}
	return limit
}

// job is a stretch for a worker to fetch, for a head: [from, end).
type job struct {
	h         *head
	from, end int64
}

// nextJob finds the most urgent stretch no worker fetches: for each head
// that needs more, the most starved first, the first byte its readers need
// that is neither held nor claimed. A job runs to the next byte held or
// claimed, or the file's end; while striping, one stripe at most.
func (f *file) nextJob(skip *worker) (job, bool) {
	c := f.c
	if !c.known() || f.play == nil || f.req == nil {
		return job{}, false
	}
	now := time.Now()
	var hs []*head
	for _, h := range f.heads {
		if h.needs(now) {
			hs = append(hs, h)
		}
	}
	slices.SortFunc(hs, func(a, b *head) int { return cmp.Compare(a.ahead()*1000/a.target(), b.ahead()*1000/b.target()) })
	for _, h := range hs {
		limit := min(c.total, h.reach+h.target())
		pos := h.lo()
		for pos < limit {
			pos = c.run(pos, limit)
			if pos >= limit {
				break
			}
			g := c.gapAt(pos)
			urgent := h.short()
			if urgent {
				f.yield(h, g, skip)
			}
			if e, ok := f.claimed(g, skip, urgent); ok {
				pos = max(pos+1, e)
				continue
			}
			end := c.nextHeld(g, c.total)
			end = f.nextClaim(g, end, skip, urgent)
			if f.want > 1 {
				end = min(end, g+f.stripe())
			}
			return job{h, g, end}, true
		}
	}
	return job{}, false
}

// allowed is how many workers the file may run: its want for the main read,
// and one more for each other region that needs fetching.
func (f *file) allowed(now time.Time) int {
	n := f.want
	main, _ := f.lead(now)
	for _, h := range f.heads {
		if h != main && h.needs(now) {
			n++
		}
	}
	return n
}

// busy is how many workers other than skip count against allowed. One whose
// head is not being played reads nothing, and only waits for its player to
// return: it must not keep a seek from opening its own.
func (f *file) busy(now time.Time, skip *worker) int {
	n := 0
	for w := range f.workers {
		if w != skip && (w.h == nil || w.h.playing(now)) {
			n++
		}
	}
	return n
}

// schedule starts workers for what needs fetching, within what the file
// may run.
func (f *file) schedule() {
	now := time.Now()
	if now.Before(f.heldOff) {
		return // the supervisor's next steps try again
	}
	for f.busy(now, nil) < f.allowed(now) {
		j, ok := f.nextJob(nil)
		if !ok {
			return
		}
		w := f.newWorker(j)
		go w.run(nil)
	}
}

// capJobs bounds the file's open-ended jobs to one stripe when the file
// starts striping, so the stretches past them are free for more workers.
func (f *file) capJobs() {
	for w := range f.workers {
		if end := alignUp(w.off + f.stripe()); w.end > end {
			w.end = end
		}
	}
}

// acquire gives the file its session's controller stream, and starts its
// supervisor, when its first request opens.
func (f *file) acquire(s *Server, key string, mbps float64) error {
	if f.play != nil {
		return nil
	}
	play, err := s.ctrl.Play(key, mbps)
	if err != nil {
		return err
	}
	f.play, f.bitrate = play, play.Bitrate()
	ceiling := int64(maxWindowMem)
	if f.ra.dir != "" && f.ra.budget > 0 {
		ceiling = min(maxWindowDisk, max(maxWindowMem, f.ra.budget/4))
	}
	f.window = min(int64(s.cfg.Load().Control.ReadAhead.Seconds()*f.bitrate*1e6/8), ceiling)
	ctx, cancel := context.WithCancel(context.Background())
	f.stop = cancel
	go f.supervise(ctx)
	return nil
}

// retire ends every worker fetching c, but keep. Requires ra.mu.
func (ra *readAhead) retire(c *content, keep *worker) {
	for _, f := range ra.files {
		if f.c != c {
			continue
		}
		for w := range f.workers {
			if w != keep {
				w.cancel()
			}
		}
	}
}

// close ends the file's workers and releases its controller stream once it
// has no head. Its bytes stay in the store.
func (f *file) close() {
	delete(f.ra.files, f.key)
	f.c.files--
	for w := range f.workers {
		w.cancel()
	}
	if f.play != nil {
		f.stop()
		f.play.Release()
		f.play = nil
	}
	f.c.notify()
}

// maxAhead is the most read-ahead a file reports.
const maxAhead = 2 * time.Minute

// observe is what the controller's step judges, and the file's main read;
// nil while no region still fetching is being played.
//
// The read-ahead is in seconds of playback. Each region holds its bytes ahead
// at its share of the bitrate, the share it delivered lately: a file's audio,
// stored apart from its video, plays a small share of its bytes, and its few
// megabytes last minutes. It is the shortest of the regions still fetching,
// since the player stalls when any runs dry, and at most maxAhead, which
// is plenty: a file fully fetched reports that. Played is what the regions
// being played delivered lately, which picks the lead among a session's files.
// Flowing is whether every worker of those regions had its upstream past its
// ramp since the last step at since, and a region short of bytes has one:
// else the step saw a start, a seek, a resume or a switch, whose setup any
// node would cost.
func (f *file) observe(now, since time.Time) (control.Observation, *head) {
	main, total := f.lead(now)
	if main == nil {
		return control.Observation{}, nil
	}
	secs, flowing := maxAhead.Seconds(), true
	for _, h := range f.heads {
		if !h.playing(now) || h.fetched() {
			continue
		}
		served := false
		for w := range f.workers {
			if w.h == h {
				served = true
				flowing = flowing && w.meter.upSince(since)
			}
		}
		ahead := h.ahead()
		if !served && ahead < h.target()/2 {
			flowing = false // short of bytes, and nothing fetching them yet
		}
		share := 1.0
		if total > 0 {
			share = h.decayed(now) / total
		}
		if share > 0 { // else opened, not read yet: no share to judge it at
			secs = min(secs, float64(ahead)*8/(share*f.bitrate*1e6))
		}
	}
	return control.Observation{
		ReadAhead: time.Duration(secs * float64(time.Second)),
		Played:    total,
		Flowing:   flowing,
	}, main
}

const (
	stripeTrial = 3                // steps striping runs before it is judged
	stripeGain  = 1.2              // what it must deliver over one connection
	noStripeFor = 10 * time.Minute // how long a node where it did not help reads on one
)

// ewma folds v into avg, weighing it 0.5; a first v is the average.
func ewma(avg, v float64) float64 {
	if avg == 0 {
		return v
	}
	return avg/2 + v/2
}

func mean(vs []float64) float64 {
	sum := 0.0
	for _, v := range vs {
		sum += v
	}
	return sum / float64(len(vs))
}

// stripeAt is the read-ahead, as a share of the window, under which a file
// whose read falls short of the bitrate adds a connection.
const stripeAt = 0.5

// supervise runs the controller step for the file every 2 s while a region
// of it is being played. A switch moves every worker; a test reads past the
// main read's window, beside it. The file stripes while its read-ahead is
// thin and upstream delivers under 1.5x the bitrate, and unstripes once the
// read-ahead has filled three steps running.
func (f *file) supervise(ctx context.Context) {
	tick := time.NewTicker(stepEvery)
	defer tick.Stop()
	ra := f.ra
	ra.mu.Lock()
	fetched, at := f.fetched, time.Now()
	ra.mu.Unlock()
	for step := 1; ; step++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		ra.mu.Lock()
		now := time.Now()
		obs, main := f.observe(now, at)
		obs.Fetched = float64(f.fetched-fetched) * 8 / now.Sub(at).Seconds() / 1e6
		fetched, at = f.fetched, now
		obs.Full, f.filled = f.filled, false
		workers := slices.Collect(maps.Keys(f.workers))
		play := f.play
		if main != nil {
			f.adjust(obs)
			f.schedule()
		}
		obs.Conns = f.want
		f.limited = false
		var t *test
		testable := f.testable()
		warm := main != nil && f.want == 1 && step%warmEvery == 0 && f.req != nil
		req := f.req
		ra.mu.Unlock()
		if main == nil || play == nil {
			continue // nothing played: nothing to judge
		}
		if warm {
			go f.s.warm(ctx, play.Playback, req)
		}
		if n := play.Step(obs); n != nil {
			for _, w := range workers {
				w.redirect(switchTo{n})
			}
			continue
		}
		if !testable {
			continue // picking a node would spend its one test within window on nothing
		}
		if n := play.Explore(); n != nil {
			ra.mu.Lock()
			t = f.test(main)
			ra.mu.Unlock()
			if t != nil {
				go t.run(ctx, play, n)
			} else {
				play.Probed()
			}
		}
	}
}

// adjust sets how many connections the main read uses. Striping that
// fails to raise what upstream delivers by stripeGain over one connection,
// over stripeTrial steps, stops for noStripeFor on that node: some
// transports share one flow or one rate limit across connections.
func (f *file) adjust(obs control.Observation) {
	most := f.s.cfg.Load().Media.Connections
	if obs.Flowing && !obs.Full && obs.Fetched > 0 {
		f.connRate = obs.Fetched * 1e6 / 8 / float64(max(1, min(f.want, len(f.workers))))
	}
	if obs.Full {
		f.fullSteps++
	} else {
		f.fullSteps = 0
	}
	windowSecs := float64(f.window) * 8 / (f.bitrate * 1e6)
	if f.play == nil {
		return
	}
	node := f.play.Node()
	if node != f.rateNode {
		f.rateNode, f.soloMbps, f.striped = node, 0, f.striped[:0]
	}
	short := obs.Flowing && !obs.Full && obs.Fetched > 0
	if f.want == 1 {
		f.striped = f.striped[:0]
		if short {
			f.soloMbps = ewma(f.soloMbps, obs.Fetched)
		}
	} else if short {
		f.striped = append(f.striped, obs.Fetched)
	}
	held := f.noStripe == node && time.Now().Before(f.noStripeAt)
	switch {
	case f.want > most:
		f.want = most
	case f.want > 1 && len(f.striped) >= stripeTrial && f.soloMbps > 0 &&
		mean(f.striped[len(f.striped)-stripeTrial:]) < stripeGain*f.soloMbps:
		got := mean(f.striped[len(f.striped)-stripeTrial:])
		f.want, f.striped = 1, f.striped[:0]
		f.noStripe, f.noStripeAt = node, time.Now().Add(noStripeFor)
		slog.Info("striping", "session", f.play.Key(), "connections", 1, "why", "no gain on this node",
			"striped_mbps", round1(got), "solo_mbps", round1(f.soloMbps))
	case f.want < most && !held && len(f.striped) >= stripeTrial*(f.want-1) && obs.Flowing && !obs.Full && !f.limited &&
		obs.ReadAhead.Seconds() < stripeAt*windowSecs && obs.Fetched < 1.5*f.bitrate:
		f.want++
		f.capJobs()
		slog.Info("striping", "session", f.play.Key(), "connections", f.want,
			"ahead_s", round1(obs.ReadAhead.Seconds()), "fetched_mbps", round1(obs.Fetched), "bitrate_mbps", round1(f.bitrate))
	case f.want > 1 && f.fullSteps >= 3:
		f.want--
		slog.Info("striping", "session", f.play.Key(), "connections", f.want, "why", "the read-ahead filled")
	}
}

func round1(x float64) float64 { return math.Round(x*10) / 10 }

// Close ends every worker; players still reading get what is held. The disk
// cache saves its index.
func (s *Server) Close() {
	ra := s.ra
	ra.mu.Lock()
	for _, f := range ra.files {
		for w := range f.workers {
			w.cancel()
		}
		if f.stop != nil {
			f.stop()
		}
		for _, h := range f.heads {
			if h.idle != nil {
				h.idle.Stop()
			}
		}
	}
	ra.mu.Unlock()
	ra.stop()
	ra.done.Wait() // the last index is saved
}

// serveStatic answers a ranged read of a media file from the store. Held
// bytes answer at once a request whose credential upstream served this
// version; any other request asks upstream first, from its first missing
// byte, or for its first byte alone when that is held. A content checks a
// request's If-Match and If-Range itself, and answers when it holds the
// version they name. A request Embolt cannot answer from the store (several
// ranges, another conditional request, a version it does not hold) goes to
// upstream as is.
func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request, target *url.URL) {
	t0 := time.Now()
	key, mbps := s.catalog.session(r)
	req := s.outbound(r, target)
	first, last, ok := parseRange(r.Header.Get("Range"))
	if !ok || conditional(r.Header) {
		s.passThrough(w, req, key, mbps)
		return
	}
	want := versions{ifMatch: r.Header.Get("If-Match")}
	if r.Header.Get("Range") != "" { // without a Range, If-Range is ignored
		want.ifRange = r.Header.Get("If-Range")
	}
	ck := contentKey(target, r)
	fk := key + "\x00" + ck
	cred := credential(r)
	ra := s.ra
	for range 3 { // an answer for another version, or another request's open, starts over
		ra.mu.Lock()
		f := ra.file(s, fk, ck)
		c := f.c
		f.broken = false
		if c.known() && first >= c.total {
			total := c.total
			if len(f.heads) == 0 {
				f.close()
			}
			ra.mu.Unlock()
			unsatisfiable(w, total)
			return
		}
		if !c.known() && c.opening > 0 { // another request is asking: its answer may serve this one too
			wake := c.wake
			ra.mu.Unlock()
			select {
			case <-wake:
			case <-r.Context().Done():
				return
			}
			continue
		}
		if err := f.acquire(s, key, mbps); err != nil {
			if len(f.heads) == 0 {
				f.close()
			}
			ra.mu.Unlock()
			http.Error(w, "embolt: "+err.Error(), http.StatusBadGateway)
			return
		}
		rd := &reader{pos: first}
		h := f.join(rd)
		if h == nil {
			h = f.open(rd)
		}
		if c.known() && c.authorized(cred) {
			if !c.holds(want) {
				h.detach(rd)
				ra.mu.Unlock()
				s.passThrough(w, req, key, mbps) // upstream answers: 412, or the whole file
				return
			}
			if f.req == nil {
				f.req = req
			}
			mediaRequests.WithLabelValues("held").Inc()
			s.answered.held.Add(1)
			ra.mu.Unlock()
			s.read(w, r, h, rd, last, t0)
			return
		}
		ra.mu.Unlock()
		resp, retry, err := s.ask(f, h, rd, req, cred)
		switch {
		case err != nil:
			ra.mu.Lock()
			h.detach(rd)
			ra.mu.Unlock()
			http.Error(w, "embolt: no node could open the stream", http.StatusBadGateway)
			return
		case resp != nil:
			ra.mu.Lock()
			h.detach(rd)
			ra.mu.Unlock()
			if a, ok := resp.Body.(*attempt); ok {
				s.unserved(key, a.node, resp, "start")
			}
			relay(w, resp) // 401, 404, 416, a passed-on redirect: the player decides
			return
		case retry:
			ra.mu.Lock()
			h.detach(rd)
			ra.mu.Unlock()
			continue
		}
		ra.mu.Lock()
		ok := c.holds(want)
		if !ok {
			h.detach(rd)
		}
		ra.mu.Unlock()
		if !ok {
			s.passThrough(w, req, key, mbps)
			return
		}
		mediaRequests.WithLabelValues("upstream").Inc()
		s.answered.upstream.Add(1)
		s.read(w, r, h, rd, last, t0)
		return
	}
	http.Error(w, "embolt: no node could open the stream", http.StatusBadGateway)
}

// ask has upstream answer a request the store cannot answer by itself yet.
// It opens a worker at the request's first missing byte, or, when its first
// byte is held, reads that byte alone to learn the version and that the
// request's credential is served. An answer the store cannot use is
// returned for the caller to relay; retry is set when the file turned out
// to have changed, or a racing request answered first.
func (s *Server) ask(f *file, h *head, rd *reader, req *http.Request, cred string) (resp *http.Response, retry bool, err error) {
	ra, c := s.ra, f.c
	ra.mu.Lock()
	c.opening++
	gen := c.gen
	var w *worker
	from, end := rd.pos, rd.pos+1 // probe the version only
	if !c.present(rd.pos) {
		from = c.gapAt(rd.pos)
		end = math.MaxInt64
		if c.known() {
			end = c.nextHeld(from, c.total)
		}
		w = f.newWorker(job{h, from, end})
	}
	play := f.play
	ra.mu.Unlock()

	fd := w
	if fd == nil {
		fd = &worker{s: s, f: f, play: play, req: req, ctx: context.Background(), end: end}
	} else {
		fd.req = req
	}
	rng := fmt.Sprintf("bytes=%d-", from)
	if end != math.MaxInt64 {
		rng += strconv.FormatInt(end-1, 10)
	}
	resp, err = fd.start(rng)

	ra.mu.Lock()
	defer ra.mu.Unlock()
	c.opening--
	c.notify()
	discard := func() {
		if w != nil {
			w.leave()
		}
	}
	switch {
	case err != nil:
		discard()
		return nil, false, err
	case !fd.serves(resp, from):
		discard()
		return resp, false, nil
	case c.gen != gen: // another answer dropped the old version meanwhile
		resp.Body.Close()
		discard()
		return nil, true, nil
	}
	header := resp.Header.Clone()
	stripHopByHop(header)
	header.Del("Content-Length")
	header.Del("Content-Range")
	if c.answered(header, fd.total, fd.validator) {
		ra.retire(c, w) // they fetch the old version
	}
	c.authorize(cred)
	f.req, f.heldOff = fd.req, time.Time{} // fd's may carry a new ticket
	if w == nil {                          // the version probe
		resp.Body.Close()
		if !c.present(rd.pos) { // the answer dropped what was held: fetch it
			return nil, true, nil
		}
		return nil, false, nil
	}
	w.end, w.gen = min(w.end, c.total), c.gen
	go w.run(resp)
	return nil, false, nil
}

// versions are the preconditions on a request a content checks itself: the
// If-Match that VLC sends on every read once it knows the file's ETag, and
// the If-Range a player sends resuming a read. Empty means none.
type versions struct{ ifMatch, ifRange string }

// read answers rd's request from the store, waiting for the bytes it lacks.
func (s *Server) read(w http.ResponseWriter, r *http.Request, h *head, rd *reader, last int64, t0 time.Time) {
	ra, ctx, f := s.ra, r.Context(), h.f
	c := f.c
	ra.mu.Lock()
	defer func() {
		h.detach(rd)
		ra.mu.Unlock()
	}()
	if rd.pos >= c.total {
		ra.mu.Unlock()
		unsatisfiable(w, c.total)
		ra.mu.Lock()
		return
	}
	if last < 0 || last >= c.total {
		last = c.total - 1
	}
	header, total, first, gen := c.header, c.total, rd.pos, c.gen
	done := f.play.Watch()
	defer done()
	f.schedule()
	ra.mu.Unlock()

	hd := w.Header()
	maps.Copy(hd, header)
	hd.Set("Content-Length", strconv.FormatInt(last-first+1, 10))
	if r.Header.Get("Range") == "" {
		w.WriteHeader(http.StatusOK)
	} else {
		hd.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, total))
		w.WriteHeader(http.StatusPartialContent)
	}

	var buf *[chunkSize]byte
	defer func() {
		if buf != nil {
			chunks.Put(buf)
		}
	}()
	sent := false
	ra.mu.Lock()
	for rd.pos <= last {
		if c.gen != gen {
			return // the file changed upstream: the player re-requests
		}
		mem, seg, at, n := c.view(rd.pos, last)
		if n == 0 {
			if f.broken {
				return // no node can fetch it: the player re-requests
			}
			f.schedule()
			t := time.Now()
			ok := c.waitOr(ctx, nil) != cancelled
			underrun.Add(time.Since(t).Seconds())
			if !ok {
				return
			}
			continue
		}
		var b []byte
		if mem != nil {
			b = mem
			ra.mu.Unlock()
		} else {
			seg.busy++
			ra.mu.Unlock()
			if buf == nil {
				buf = chunks.Get().(*[chunkSize]byte)
			}
			k, err := seg.f.ReadAt(buf[:n], at)
			ra.mu.Lock()
			seg.busy--
			seg.release()
			if err != nil || int64(k) < n {
				if b := c.blocks[rd.pos/blockSize]; b != nil && b.mem == nil && b.disk && c.segs[rd.pos/blockSize/segBlocks] == seg {
					slog.Warn("media cache: read failed; dropping the segment", "err", err)
					c.dropSegment(rd.pos / blockSize / segBlocks)
				}
				continue
			}
			b = buf[:n]
			ra.mu.Unlock()
		}
		k, err := w.Write(b)
		if !sent && k > 0 {
			firstByte.Observe(time.Since(t0).Seconds())
			sent = true
		}
		ra.mu.Lock()
		was := rd.pos / blockSize
		h.advance(rd, int64(k))
		if err != nil {
			return // the player closed: a seek or a stop
		}
		if rd.pos/blockSize != was {
			f.schedule() // the read-ahead moved on: fetch its new end
		}
	}
}

// woke says why a wait on a content returned.
type woke int

const (
	changed   woke = iota // the content changed
	cancelled             // ctx ended
	alarmed               // the alarm fired
)

// waitOr releases ra.mu until the content changes, ctx ends or alarm fires.
func (c *content) waitOr(ctx context.Context, alarm <-chan time.Time) woke {
	wake, ra := c.wake, c.ra
	ra.mu.Unlock()
	defer ra.mu.Lock()
	select {
	case <-wake:
		return changed
	case <-ctx.Done():
		return cancelled
	case <-alarm:
		return alarmed
	}
}

// outbound is the upstream request template for a player's request.
func (s *Server) outbound(r *http.Request, target *url.URL) *http.Request {
	out := target.JoinPath(r.URL.EscapedPath())
	out.RawQuery = r.URL.RawQuery
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, out.String(), nil)
	req.Header = r.Header.Clone()
	stripHopByHop(req.Header)
	s.fixHeaders(req.Header, target)
	return s.tickets.refresh(req)
}

// passThrough sends a request Embolt cannot answer from the store to
// upstream as it is, on the session's media node, and relays the answer. A
// node that cannot connect is failed over, at most maxAttempts tries on
// distinct nodes in all; a final 403, once (deny.go), and once more in all
// with a new ticket.
func (s *Server) passThrough(w http.ResponseWriter, req *http.Request, key string, mbps float64) {
	play, err := s.ctrl.Play(key, mbps)
	if err != nil {
		http.Error(w, "embolt: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer play.Release()
	defer play.Watch()()
	ctx := req.Context()
	n := play.Node()
	var tried []*nodes.Node
	var d denials
	rk := requestKey(req)
	refused, renewed := s.refused.has(rk), false
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if n == nil {
			break
		}
		tried = append(tried, n)
		resp, _, err := s.fetch(play.Playback, n, req.Clone(ctx))
		s.observe(ctx, n, resp, err)
		if err == nil {
			if resp.StatusCode == http.StatusForbidden && ctx.Err() == nil {
				s.forbidden(play.Key(), n, resp, "passthrough")
				if d.add(n) || refused {
					s.refusedOn(&d, rk, play.Key(), "passthrough")
				} else if next := play.Failover(tried...); next != nil && attempt+1 < maxAttempts {
					resp.Body.Close()
					n = next
					continue
				}
				if !renewed {
					if again := s.renew(req, play.Playback); again != nil {
						resp.Body.Close()
						req, rk, renewed, refused = again, requestKey(again), true, false
						n, tried, d, attempt = play.Node(), nil, denials{}, -1
						continue
					}
				}
			} else if resp.StatusCode < 400 {
				s.allowed(&d, n)
				s.refused.forget(rk)
			}
			s.unserved(play.Key(), n, resp, "passthrough")
			relay(w, resp)
			return
		}
		if ctx.Err() != nil {
			return
		}
		n = play.Failover(tried...)
	}
	http.Error(w, "embolt: no node could open the stream", http.StatusBadGateway)
}

// parseRange reads a request's single byte range; no Range is the whole
// file. last is -1 for an open range. A suffix range or several ranges are
// not ok.
func parseRange(v string) (first, last int64, ok bool) {
	if v == "" {
		return 0, -1, true
	}
	spec, found := strings.CutPrefix(v, "bytes=")
	a, b, found2 := strings.Cut(spec, "-")
	if !found || !found2 || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	first, err := strconv.ParseInt(strings.TrimSpace(a), 10, 64)
	if err != nil || first < 0 {
		return 0, 0, false
	}
	if b = strings.TrimSpace(b); b == "" {
		return first, -1, true
	}
	last, err = strconv.ParseInt(b, 10, 64)
	return first, last, err == nil && last >= first
}

// conditional reports whether a request carries a precondition other than
// If-Match and If-Range, which a content checks itself.
func conditional(h http.Header) bool {
	for _, k := range []string{"If-None-Match", "If-Modified-Since", "If-Unmodified-Since"} {
		if h.Get(k) != "" {
			return true
		}
	}
	return false
}

func unsatisfiable(w http.ResponseWriter, total int64) {
	w.Header().Set("Content-Range", "bytes */"+strconv.FormatInt(total, 10))
	http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
}

// mediaDir is where the disk cache lives, or "" without one.
func mediaDir(cfg *config.Config) string {
	if cfg.Media.CacheMB <= 0 {
		return ""
	}
	return filepath.Join(cfg.DataDir, "media")
}
