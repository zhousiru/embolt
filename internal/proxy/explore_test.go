package proxy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhousiru/embolt/internal/control"
	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
)

// served is a stretch of the file upstream sent: [from, end).
type served struct{ from, end int64 }

// countingWriter counts the body bytes a handler writes.
type countingWriter struct {
	http.ResponseWriter
	n  *int64
	mu *sync.Mutex
}

func (w countingWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.mu.Lock()
	*w.n += int64(n)
	w.mu.Unlock()
	return n, err
}

// exploreSetup serves file, has a player read its first mb, and waits until
// the main read's window is full. It returns the server, the upstream's log
// of Range headers and of the stretches it sent, the player's answer, the
// main head, and a node other than the media node. failTests makes upstream
// drop every bounded range: a test.
func exploreSetup(t *testing.T, file []byte, failTests bool) (*Server, func() ([]string, []served), *http.Response, *head, *nodes.Node) {
	t.Helper()
	var mu sync.Mutex
	var ranges []string
	var sent []*int64
	var starts []int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		var first int64
		fmt.Sscanf(rng, "bytes=%d-", &first)
		n := new(int64)
		mu.Lock()
		ranges = append(ranges, rng)
		sent, starts = append(sent, n), append(starts, first)
		mu.Unlock()
		if failTests && !strings.HasSuffix(rng, "-") {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(countingWriter{w, n, &mu}, r, "", time.Time{}, bytes.NewReader(file))
	}))
	t.Cleanup(upstream.Close)
	// A 1 s read-ahead at the first-run 40 Mbps is a 5 MB window.
	s, pool := newTestServer(t, upstream.URL, "control: {read_ahead: 1s}")
	px := httptest.NewServer(s)
	t.Cleanup(px.Close)

	resp := openMedia(t, px.URL, "bytes=0-", "tv")
	t.Cleanup(func() { resp.Body.Close() })
	if _, err := io.ReadFull(resp.Body, make([]byte, 1<<20)); err != nil {
		t.Fatal(err)
	}
	var h *head
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.ra.mu.Lock()
		for _, f := range s.ra.files {
			if len(f.heads) > 0 {
				h = f.heads[0]
			}
		}
		full := h != nil && h.ahead() >= h.target()
		s.ra.mu.Unlock()
		if full {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the read-ahead never filled")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var other *nodes.Node
	for _, n := range pool.All() {
		if n != h.f.play.Node() {
			other = n
		}
	}
	log := func() ([]string, []served) {
		mu.Lock()
		defer mu.Unlock()
		var got []served
		for i, n := range sent {
			got = append(got, served{starts[i], starts[i] + *n})
		}
		return slices.Clone(ranges), got
	}
	return s, log, resp, h, other
}

// runTest runs a test of h's file through n to its end, and returns the
// range it asked for.
func runTest(t *testing.T, s *Server, h *head, n *nodes.Node) string {
	t.Helper()
	s.ra.mu.Lock()
	tt := h.f.test(h)
	play := h.f.play
	s.ra.mu.Unlock()
	tt.run(t.Context(), play, n)
	return fmt.Sprintf("bytes=%d-%d", tt.from, tt.end)
}

// TestExploreBesideTheMediaNode: a test reads a stretch through another node
// while the media node reads on through one connection. The test's bytes
// join the store: the media node never fetches them again. The player gets
// every byte, and no failover is counted.
func TestExploreBesideTheMediaNode(t *testing.T) {
	file := randomFile(64 << 20)
	s, ranges, resp, h, other := exploreSetup(t, file, false)
	tested := runTest(t, s, h, other)

	rest, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(rest, file[1<<20:]) {
		t.Fatalf("the player got %d bytes after the first MB (%v), want the rest of the file", len(rest), err)
	}
	var from, end int64
	fmt.Sscanf(tested, "bytes=%d-%d", &from, &end)
	got, _ := ranges()
	if len(got) < 2 || got[0] != "bytes=0-" || got[1] != tested {
		t.Fatalf("upstream saw %q, want the media node's read, then the test %q", got, tested)
	}
	// The media node's workers read the file but the test's stretch, give
	// or take a block where they met.
	s.ra.mu.Lock()
	fetched := h.f.fetched
	s.ra.mu.Unlock()
	if want := int64(len(file)) - (end - from + 1); fetched > want+4<<20 {
		t.Errorf("upstream saw %q: the media node read %d bytes, want about %d: the test's stretch %q fetched again",
			got, fetched, want, tested)
	}
	if f := s.ctrl.Sessions()[0].Failovers; f != 0 {
		t.Errorf("a test counted %d failovers", f)
	}
	recent := s.stats.Recent(other)
	if len(recent) == 0 || recent[len(recent)-1].Kind != measure.KindExplore || recent[len(recent)-1].Err != "" {
		t.Errorf("the tested node's samples %+v, want an explore rate", recent)
	}
}

// TestFailedExploreCostsNothing: a test whose node fails leaves the media
// node reading on; the failure counts against the tested node only.
func TestFailedExploreCostsNothing(t *testing.T) {
	file := randomFile(24 << 20)
	s, ranges, resp, h, other := exploreSetup(t, file, true)
	tested := runTest(t, s, h, other)

	rest, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(rest, file[1<<20:]) {
		t.Fatalf("the player got %d bytes after the first MB (%v), want the rest of the file", len(rest), err)
	}
	if got, _ := ranges(); len(got) < 2 || got[0] != "bytes=0-" || slices.ContainsFunc(got[1:], func(r string) bool { return r != tested }) {
		t.Errorf("upstream saw %q, want the media node's read, then only the test %q", got, tested)
	}
	recent := s.stats.Recent(other)
	if len(recent) == 0 || recent[len(recent)-1].Err == "" {
		t.Errorf("the tested node's samples %+v, want its failure", recent)
	}
	for _, smp := range s.stats.Recent(h.f.play.Node()) {
		if smp.Err != "" {
			t.Errorf("the test's failure counted against the media node: %+v", smp)
		}
	}
}

// testWorker is a worker of the session's file key, fetching [off, end) of
// a file of total bytes, version validator, on the session's media node.
func testWorker(s *Server, key string, play *control.Stream, req *http.Request, off, end, total int64, validator string) *worker {
	s.ra.mu.Lock()
	defer s.ra.mu.Unlock()
	f := s.ra.file(s, key, key)
	f.c.total, f.c.validator = total, validator
	f.play, f.req, f.bitrate, f.window = play, req, 20, 1<<20
	h := f.join(&reader{pos: off})
	if h == nil {
		h = f.open(&reader{pos: off})
	}
	w := f.newWorker(job{h, off, end})
	w.node = play.Node()
	w.live = &attempt{node: play.Node(), got: 1, opened: time.Now()} // a connection that carried video
	return w
}

// TestWorkersMoveTogether: a switch moves each of a file's workers and
// counts one failover for the session; a worker that then stalls on the old
// node follows the session rather than picking a node of its own.
func TestWorkersMoveTogether(t *testing.T) {
	file := make([]byte, 1<<20)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	}))
	defer upstream.Close()

	s, pool := newTestServer(t, upstream.URL)
	play, err := s.ctrl.Play("tv/1", 20)
	if err != nil {
		t.Fatal(err)
	}
	defer play.Release()
	media := play.Node()
	var other *nodes.Node
	for _, n := range pool.All() {
		if n != media {
			other = n
		}
	}
	req, _ := http.NewRequest(http.MethodGet, upstream.URL+"/Videos/42/stream", nil)
	size := int64(len(file))
	resumeOn := func(w *worker, cause error, want *nodes.Node) {
		t.Helper()
		resp, err := w.reopen(cause)
		if err != nil {
			t.Fatalf("resume after %v: %v", cause, err)
		}
		resp.Body.Close()
		if w.node != want {
			t.Fatalf("after %v: on %v, want %v", cause, w.node, want)
		}
	}

	video := testWorker(s, "tv/1", play, req, 1000, size, size, `"v1"`)
	audio := testWorker(s, "tv/1", play, req, 400_000, size, size, `"v1"`)
	side := testWorker(s, "tv/1", play, req, 800_000, size, size, `"v1"`)
	resumeOn(video, switchTo{other}, other)
	resumeOn(audio, switchTo{other}, other)
	resumeOn(side, errStall, other) // the session already moved: follow it
	if f := s.ctrl.Sessions()[0].Failovers; f != 1 {
		t.Errorf("one move of three workers counted %d failovers, want 1", f)
	}
}

// TestServerErrorKeepsTheNode: a worker resuming after a stall whose answer
// is a server error ends there, rather than trying more nodes that would get
// the same answer.
func TestServerErrorKeepsTheNode(t *testing.T) {
	var mu sync.Mutex
	asked := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked++
		mu.Unlock()
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	defer upstream.Close()

	s, _ := newTestServer(t, upstream.URL)
	play, err := s.ctrl.Play("tv/1", 20)
	if err != nil {
		t.Fatal(err)
	}
	defer play.Release()
	req, _ := http.NewRequest(http.MethodGet, upstream.URL+"/Videos/42/stream", nil)
	w := testWorker(s, "tv/1", play, req, 1000, 1<<20+1, 1<<20+1, `"v1"`)
	if _, err := w.reopen(errStall); err == nil || errors.Is(err, control.ErrNoNode) {
		t.Fatalf("resume = %v, want the server's error", err)
	}
	if asked != 4 {
		t.Errorf("upstream asked %d times, want 4: two nodes at once, each retried once", asked)
	}
	if f := s.ctrl.Sessions()[0].Failovers; f != 0 {
		t.Errorf("a server error counted %d failovers", f)
	}
}

// TestStallRacesTwoNodes: a worker whose read-ahead is low and whose node
// stalls opens the rest on that node and the best other at once, and keeps
// the one that answers first.
func TestStallRacesTwoNodes(t *testing.T) {
	file := make([]byte, 1<<20)
	var mu sync.Mutex
	var peers []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		peers = append(peers, r.RemoteAddr)
		first := len(peers) == 1
		mu.Unlock()
		if first { // the first to ask never answers
			<-r.Context().Done()
			return
		}
		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	}))
	defer upstream.Close()
	s, _ := newTestServerNodes(t, upstream.URL, fourDirectNodes)
	play, err := s.ctrl.Play("tv/1", 20)
	if err != nil {
		t.Fatal(err)
	}
	defer play.Release()
	req, _ := http.NewRequest(http.MethodGet, upstream.URL+"/Videos/42/stream", nil)
	size := int64(len(file))
	w := testWorker(s, "tv/1", play, req, 1000, size, size, `"v1"`)
	start := time.Now()
	resp, err := w.reopen(errStall)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if d := time.Since(start); d > answerAfter/2 {
		t.Errorf("the race took %v: it waited on the node that never answers", d)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(peers) != 2 {
		t.Errorf("upstream was asked %d times, want 2 at once", len(peers))
	}
}

// longAhead gives w a read-ahead of minutes.
func longAhead(w *worker) {
	ra := w.s.ra
	ra.mu.Lock()
	defer ra.mu.Unlock()
	w.f.bitrate = 0.001
	w.off = w.f.c.store(0, make([]byte, chunkSize))
}

// TestLongReadAheadReconnects: with a long read-ahead, a worker whose
// connection fails reconnects once through the session's node before it
// takes another; not at all with that node given up on, or when the
// connection carried nothing: the node answers, but brings no video.
func TestLongReadAheadReconnects(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fails int32 // requests cut before an answer
		open  bool  // the node's breaker is
		got   int64 // what the failed connection had read
		moves bool
		asked int32
	}{
		{"works again at once", 0, false, 1, false, 1},
		{"gone", 1, false, 1, true, 2},
		{"works, but its breaker is open", 0, true, 1, true, 1},
		{"answers, but carries nothing", 0, false, 0, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := make([]byte, 1<<20)
			var asked atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if asked.Add(1) <= tc.fails {
					conn, _, _ := w.(http.Hijacker).Hijack()
					conn.Close()
					return
				}
				w.Header().Set("ETag", `"v1"`)
				http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
			}))
			defer upstream.Close()
			s, _ := newTestServerNodes(t, upstream.URL, fourDirectNodes)
			play, err := s.ctrl.Play("tv/1", 20)
			if err != nil {
				t.Fatal(err)
			}
			defer play.Release()
			media := play.Node()
			req, _ := http.NewRequest(http.MethodGet, upstream.URL+"/Videos/42/stream", nil)
			size := int64(len(file))
			w := testWorker(s, "tv/1", play, req, 0, size, size, `"v1"`)
			longAhead(w)
			w.setLive(&attempt{node: media, got: tc.got, opened: time.Now()})
			if tc.open {
				s.deny(media)
			}
			resp, err := w.reopen(errStall)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if moved := w.node != media; moved != tc.moves || asked.Load() != tc.asked {
				t.Errorf("moved %v after %d requests, want %v after %d", moved, asked.Load(), tc.moves, tc.asked)
			}
			ses := s.ctrl.Sessions()[0]
			if want := btoi(tc.moves); ses.Failovers != want {
				t.Errorf("%d failovers, want %d", ses.Failovers, want)
			}
			if want := btoi(tc.moves && tc.fails > 0) + 1; ses.ExitIPs != want {
				t.Errorf("%d exit IPs used, want %d", ses.ExitIPs, want)
			}
		})
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TestWorkerFailsBeforeAnyNode: a scheduled worker whose first job no node
// can open ends the stream without a node to name, rather than crashing.
func TestWorkerFailsBeforeAnyNode(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := upstream.URL
	upstream.Close() // every node's connection is refused

	s, _ := newTestServer(t, url)
	play, err := s.ctrl.Play("tv/1", 20)
	if err != nil {
		t.Fatal(err)
	}
	defer play.Release()
	req, _ := http.NewRequest(http.MethodGet, url+"/Videos/42/stream", nil)
	w := testWorker(s, "tv/1", play, req, 0, 1<<20, 1<<20, `"v1"`)
	w.node = nil // as schedule leaves it

	w.run(nil)

	s.ra.mu.Lock()
	defer s.ra.mu.Unlock()
	if !w.f.broken {
		t.Error("the file was not marked broken after its only worker failed")
	}
}

// TestNoExploreBeforeAnAnswer: until upstream answers for the file there is
// nothing to test on, so no node spends its turn; once it does, one is tested.
func TestNoExploreBeforeAnAnswer(t *testing.T) {
	file := randomFile(64 << 20)
	answer := make(chan struct{})
	release := sync.OnceFunc(func() { close(answer) })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-answer
		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	}))
	defer upstream.Close()
	defer release()
	logs := captureLogs(t)
	s, _ := newTestServer(t, upstream.URL, "control: {read_ahead: 1s}")
	px := httptest.NewServer(s)
	defer px.Close()

	time.AfterFunc(stepEvery*3/2, func() { // past the first step
		if strings.Contains(logs.String(), "msg=explore ") {
			t.Error("a node was picked for a test before upstream answered")
		}
		release()
	})
	resp := openMedia(t, px.URL, "bytes=0-", "tv")
	defer resp.Body.Close()
	for deadline := time.Now().Add(3 * stepEvery); !strings.Contains(logs.String(), "msg=explored "); {
		if time.Now().After(deadline) {
			t.Fatalf("no test ran once upstream answered:\n%s", logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
