package proxy

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhousiru/embolt/internal/control"
)

// mediaUpstream serves file at /Videos/1/original.mp4 and counts the reads.
func mediaUpstream(t *testing.T, file []byte) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var reads atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/Videos/1/") {
			http.NotFound(w, r)
			return
		}
		reads.Add(1)
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	}))
	t.Cleanup(upstream.Close)
	return upstream, &reads
}

func randomFile(size int) []byte {
	file := make([]byte, size)
	rand.NewChaCha8([32]byte{1}).Read(file)
	return file
}

// openMedia sends a player's ranged read; the caller reads and closes the body.
func openMedia(t *testing.T, url, rng, device string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url+"/Videos/1/original.mp4?Static=true", nil)
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	req.Header.Set("X-Emby-Device-Id", device)
	resp, err := http.DefaultTransport.RoundTrip(req) // a fresh connection, as a player opens one per jump
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// jump reads n bytes from first, as one player jump, and checks them.
func jump(t *testing.T, url, device string, file []byte, first, n int) {
	t.Helper()
	resp := openMedia(t, url, fmt.Sprintf("bytes=%d-", first), device)
	defer resp.Body.Close()
	want := fmt.Sprintf("bytes %d-%d/%d", first, len(file)-1, len(file))
	if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Range") != want {
		t.Fatalf("read at %d: %d %q, want 206 %q", first, resp.StatusCode, resp.Header.Get("Content-Range"), want)
	}
	got := make([]byte, n)
	if _, err := io.ReadFull(resp.Body, got); err != nil {
		t.Fatalf("read at %d: %v", first, err)
	}
	if !bytes.Equal(got, file[first:first+n]) {
		t.Fatalf("read at %d: wrong bytes", first)
	}
}

// heldRuns reports the runs of bytes the store holds of every file.
func heldRuns(s *Server) [][2]int64 {
	s.ra.mu.Lock()
	defer s.ra.mu.Unlock()
	var out [][2]int64
	for _, c := range s.ra.contents {
		if !c.known() {
			continue
		}
		for pos := int64(0); pos < c.total; {
			if end := c.run(pos, c.total); end > pos {
				out = append(out, [2]int64{pos, end})
				pos = end
				continue
			}
			next := c.nextHeld(pos, c.total)
			if next == pos {
				next++
			}
			pos = next
		}
	}
	return out
}

// TestInterleavedJumpsShareOneFetch replays a player reading a badly
// interleaved file through one connection at a time: it jumps between two
// regions 18 MB apart, dropping the connection at every jump. Every jump is
// answered from the first fetch's read-ahead: one upstream read in all.
func TestInterleavedJumpsShareOneFetch(t *testing.T) {
	file := randomFile(40 << 20)
	upstream, reads := mediaUpstream(t, file)
	px := newTestProxy(t, upstream.URL)
	s := px.Config.Handler.(*Server)

	const audio, video = 2 << 20, 20 << 20
	first := openMedia(t, px.URL, fmt.Sprintf("bytes=%d-", audio), "tv")
	deadline := time.Now().Add(5 * time.Second)
	for runs := heldRuns(s); len(runs) == 0 || runs[0][1] < video+(8<<20); runs = heldRuns(s) {
		if time.Now().After(deadline) {
			t.Fatalf("the read-ahead never reached past the video region: %v", runs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	first.Body.Close()

	for i := range 20 {
		jump(t, px.URL, "tv", file, audio+i*50_000, 30_000)
		jump(t, px.URL, "tv", file, video+i*300_000, 200_000)
	}
	if n := reads.Load(); n != 1 {
		t.Errorf("upstream saw %d reads, want 1: every jump should come from the read-ahead", n)
	}
	if runs := heldRuns(s); len(runs) != 1 || runs[0][0] > audio {
		t.Errorf("runs %v: the audio region should still be held, where the player left it", runs)
	}
}

// TestSeekBackIsHeld: a player plays, seeks far ahead, then back to where
// it was and to a little before: what was fetched before answers both, and
// upstream reads only past it.
func TestSeekBackIsHeld(t *testing.T) {
	file := randomFile(64 << 20)
	var mu sync.Mutex
	var ranges []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	}))
	t.Cleanup(upstream.Close)
	px := newTestProxy(t, upstream.URL, "control: {read_ahead: 1s}") // a 5 MB window at 40 Mbps
	jump(t, px.URL, "tv", file, 0, 4<<20)
	jump(t, px.URL, "tv", file, 40<<20, 1<<20) // a seek: upstream asked again
	mu.Lock()
	before := len(ranges)
	mu.Unlock()
	jump(t, px.URL, "tv", file, 3<<20, 1<<20)   // back to where it was
	jump(t, px.URL, "tv", file, 1<<20, 512<<10) // and a little before
	mu.Lock()
	defer mu.Unlock()
	if before != 2 || ranges[0] != "bytes=0-" || ranges[1] != fmt.Sprintf("bytes=%d-", 40<<20) {
		t.Errorf("a play and a seek asked upstream for %q", ranges[:before])
	}
	for _, r := range ranges[before:] {
		var first int64
		fmt.Sscanf(r, "bytes=%d-", &first)
		if first < 4<<20 {
			t.Errorf("seeking back asked upstream for %q: those bytes were held", r)
		}
	}
}

// TestJumpsDoNotWait: a player opens a file as most do, reading its header,
// then its index at the end, then where it resumes, and later seeks. The
// first read runs to the file's end, yet every jump is fetched at once,
// whether or not the player keeps its earlier connections open, and after a
// pause long enough that the earlier region no longer counts as played.
func TestJumpsDoNotWait(t *testing.T) {
	file := randomFile(200 << 20)
	const soon = 5 * time.Second // well under pauseLimit
	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep=%v", keep), func(t *testing.T) {
			upstream, _ := mediaUpstream(t, file)
			px := newTestProxy(t, upstream.URL, "control: {read_ahead: 5s}") // a 25 MB window at 40 Mbps
			for _, at := range []int{0, 195 << 20, 100 << 20} {
				start := time.Now()
				resp := openMedia(t, px.URL, fmt.Sprintf("bytes=%d-", at), "tv")
				defer resp.Body.Close()
				got := make([]byte, 1<<20)
				if _, err := io.ReadFull(resp.Body, got); err != nil || !bytes.Equal(got, file[at:at+len(got)]) {
					t.Fatalf("read at %d: wrong bytes (%v)", at, err)
				}
				if d := time.Since(start); d > soon {
					t.Errorf("the jump to %d waited %v", at, d)
				}
				if !keep {
					resp.Body.Close()
				}
			}
		})
	}
	t.Run("after a pause", func(t *testing.T) {
		upstream, _ := mediaUpstream(t, file)
		px := newTestProxy(t, upstream.URL, "control: {read_ahead: 5s}")
		s := px.Config.Handler.(*Server)
		jump(t, px.URL, "tv", file, 0, 1<<20)
		deadline := time.Now().Add(soon)
		for gone := false; !gone; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the player's first connection never closed")
			}
			s.ra.mu.Lock()
			for _, f := range s.ra.files {
				for _, h := range f.heads {
					if gone = len(h.readers) == 0; gone {
						h.recentAt = h.recentAt.Add(-2 * revisit)
					}
				}
			}
			s.ra.mu.Unlock()
		}
		start := time.Now()
		jump(t, px.URL, "tv", file, 100<<20, 1<<20)
		if d := time.Since(start); d > soon {
			t.Errorf("the seek waited %v", d)
		}
	})
}

// TestHeldAfterRestart: a disk cache outlives the process. A new run serves
// what an earlier one fetched, to the same credential, without asking
// upstream.
func TestHeldAfterRestart(t *testing.T) {
	file := randomFile(6 << 20)
	upstream, reads := mediaUpstream(t, file)
	dir := t.TempDir()
	extra := "data_dir: " + dir + "\nmedia: {cache_mb: 64}"
	s, _ := newTestServer(t, upstream.URL, extra)
	px := httptest.NewServer(s)
	jump(t, px.URL, "tv", file, 0, len(file))
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.ra.mu.Lock()
		on := s.ra.onDisk
		s.ra.mu.Unlock()
		if on == int64(len(file)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d bytes on disk, want the whole file", on)
		}
		time.Sleep(10 * time.Millisecond)
	}
	px.Close()
	s.Close()

	s2, _ := newTestServer(t, upstream.URL, extra)
	px2 := httptest.NewServer(s2)
	defer px2.Close()
	before := reads.Load()
	jump(t, px2.URL, "phone", file, 2<<20, 3<<20)
	if n := reads.Load() - before; n != 0 {
		t.Errorf("after a restart upstream was read %d times, want none", n)
	}
}

// TestCredentialGatesHeldBytes: held bytes answer a request at once only
// for a credential upstream served. Another device with the same token
// shares them; another token makes upstream answer first, for one byte.
func TestCredentialGatesHeldBytes(t *testing.T) {
	file := randomFile(2 << 20)
	var ranges []string
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.URL.Query().Get("api_key")+" "+r.Header.Get("Range"))
		mu.Unlock()
		if r.URL.Query().Get("api_key") == "bad" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	}))
	defer upstream.Close()
	px := newTestProxy(t, upstream.URL)
	get := func(token, device string, first int) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, px.URL+"/Videos/1/original.mp4?Static=true&api_key="+token, nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", first))
		req.Header.Set("X-Emby-Device-Id", device)
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp
	}
	get("good", "tv", 0)
	get("good", "phone", 1000)
	if resp := get("bad", "laptop", 1000); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a token upstream refuses got %d from held bytes, want upstream's 401", resp.StatusCode)
	}
	if resp := get("other", "laptop", 2000); resp.StatusCode != http.StatusPartialContent {
		t.Errorf("another good token: %d", resp.StatusCode)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"good bytes=0-", "bad bytes=1000-1000", "other bytes=2000-2000"}
	if !slices.Equal(ranges, want) {
		t.Errorf("upstream saw %q, want %q", ranges, want)
	}
}

// TestStripes: a file whose one connection delivers under its bitrate adds
// a second, each fetching its own stretch, and the player gets every byte.
func TestStripes(t *testing.T) {
	file := randomFile(48 << 20)
	var mu sync.Mutex
	var ranges []string
	var live, most atomic.Int32
	// Each connection delivers 3 MB/s, 25 Mbps: under 1.5x the first-run 40 Mbps.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		n := live.Add(1)
		defer live.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(&throttled{ResponseWriter: w, bps: 3 << 20}, r, "", time.Time{}, bytes.NewReader(file))
	}))
	t.Cleanup(upstream.Close)
	px := newTestProxy(t, upstream.URL, "control: {read_ahead: 8s}", "media: {connections: 2, cache_mb: 0}")
	resp := openMedia(t, px.URL, "bytes=0-", "tv")
	defer resp.Body.Close()
	got := make([]byte, 30<<20)
	if _, err := io.ReadFull(resp.Body, got); err != nil || !bytes.Equal(got, file[:len(got)]) {
		t.Fatalf("the player got wrong bytes (%v)", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if m := most.Load(); m < 2 { // a stretch cut short may linger upstream a moment
		t.Errorf("upstream saw at most %d connections at once, want 2; ranges %q", m, ranges)
	}
	bounded := slices.ContainsFunc(ranges, func(r string) bool { return !strings.HasSuffix(r, "-") })
	if !bounded {
		t.Errorf("upstream saw %q, want stretches of a stripe", ranges)
	}
}

// throttled writes at most bps bytes a second.
type throttled struct {
	http.ResponseWriter
	bps int
}

func (t *throttled) Write(b []byte) (int, error) {
	n, err := t.ResponseWriter.Write(b)
	time.Sleep(time.Duration(n) * time.Second / time.Duration(t.bps))
	return n, err
}

// TestWholeFileAndErrors: a read without Range gets the whole file as a 200;
// upstream's errors reach the player as they are; a range past the end is
// answered here once the file's size is known.
func TestWholeFileAndErrors(t *testing.T) {
	file := randomFile(300_000)
	upstream, _ := mediaUpstream(t, file)
	px := newTestProxy(t, upstream.URL)

	resp := openMedia(t, px.URL, "", "tv")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, file) || resp.ContentLength != int64(len(file)) ||
		resp.Header.Get("ETag") != `"v1"` || resp.Header.Get("Content-Type") != "video/mp4" {
		t.Errorf("whole file: %d, %d bytes, length %d, %v", resp.StatusCode, len(body), resp.ContentLength, resp.Header)
	}

	resp = openMedia(t, px.URL, "bytes=1000-1999", "tv")
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, file[1000:2000]) ||
		resp.Header.Get("Content-Range") != fmt.Sprintf("bytes 1000-1999/%d", len(file)) {
		t.Errorf("bounded range: %d %q, %d bytes", resp.StatusCode, resp.Header.Get("Content-Range"), len(body))
	}

	resp = openMedia(t, px.URL, fmt.Sprintf("bytes=%d-", len(file)), "tv")
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("past the end: %d, want 416", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, px.URL+"/Videos/2/original.mp4?Static=true", nil)
	req.Header.Set("Range", "bytes=0-")
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Errorf("a missing file: %d, want upstream's 404", r.StatusCode)
	}
}

// TestVersions: a player names the version of the file it reads. VLC sends
// If-Match on every read once it knows the ETag; a player resuming a read
// sends If-Range. When the header names the version the read-ahead holds,
// the store answers, and every read shares the first's fetch; when it names
// another, the request goes to upstream, which answers 412 for If-Match and
// the whole file for If-Range.
func TestVersions(t *testing.T) {
	file := randomFile(1 << 20)
	upstream, reads := mediaUpstream(t, file)
	px := newTestProxy(t, upstream.URL)
	read := func(first int, header, value string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, px.URL+"/Videos/1/original.mp4?Static=true", nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", first))
		req.Header.Set(header, value)
		req.Header.Set("X-Emby-Device-Id", "tv")
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp, body
	}

	for i, h := range []struct{ header, value string }{
		{"If-Range", `"v1"`}, // asks upstream
		{"If-Range", `"v1"`},
		{"If-Match", `"v1"`},
		{"If-Match", `"v0", "v1"`},
		{"If-Match", "*"},
	} {
		first := 1000 * (i + 1)
		resp, body := read(first, h.header, h.value)
		if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, file[first:]) {
			t.Errorf("%s: %s at %d: %d, %d bytes; want 206 from there", h.header, h.value, first, resp.StatusCode, len(body))
		}
	}
	if n := reads.Load(); n != 1 {
		t.Errorf("upstream saw %d reads, want 1: reads of the held version should come from the read-ahead", n)
	}

	if resp, body := read(9000, "If-Range", `"v0"`); resp.StatusCode != http.StatusOK || !bytes.Equal(body, file) {
		t.Errorf("If-Range of another version: %d, %d bytes; want 200 with the whole file", resp.StatusCode, len(body))
	}
	if resp, _ := read(9000, "If-Match", `"v0"`); resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("If-Match of another version: %d, want 412", resp.StatusCode)
	}
	if n := reads.Load(); n != 3 {
		t.Errorf("upstream saw %d reads, want 3: another version goes to upstream", n)
	}
}

func TestParseRange(t *testing.T) {
	for in, want := range map[string]struct {
		first, last int64
		ok          bool
	}{
		"":              {0, -1, true},
		"bytes=0-":      {0, -1, true},
		"bytes=69-":     {69, -1, true},
		"bytes=0-1":     {0, 1, true},
		"bytes=-500":    {0, 0, false},
		"bytes=0-1,5-9": {0, 0, false},
		"bytes=9-1":     {0, 0, false},
		"items=0-":      {0, 0, false},
	} {
		first, last, ok := parseRange(in)
		if ok != want.ok || ok && (first != want.first || last != want.last) {
			t.Errorf("parseRange(%q) = %d, %d, %v; want %+v", in, first, last, ok, want)
		}
	}
}

// testFile is a file of a session as its first request leaves it.
func testFile(total int64, bitrate float64) *file {
	ra := newReadAhead("", 0)
	c := ra.content("k")
	c.total, c.validator = total, `"v1"`
	f := &file{ra: ra, key: "k", c: c, workers: map[*worker]struct{}{}, bitrate: bitrate, window: 1 << 40, want: 1}
	c.files++
	ra.files["k"] = f
	return f
}

// testHead is a head at reach whose store holds [from, to), which delivered
// recent bytes lately, as of at.
func testHead(f *file, from, to, reach int64, recent float64, at time.Time, connected bool) *head {
	for i := from / blockSize; i < to/blockSize; i++ { // whole blocks, with no memory: only their places matter
		n := f.c.blockLen(i)
		f.c.blocks[i] = &block{p: n, lo: n, n: n}
	}
	h := &head{f: f, reach: reach, recent: recent, recentAt: at, readers: map[*reader]struct{}{}}
	if connected {
		h.readers[&reader{pos: reach}] = struct{}{}
	}
	f.heads = append(f.heads, h)
	return h
}

// TestReadAheadIsTheShortestRegion: the read-ahead is counted in seconds of
// playback over the regions being played and still fetching, each at its
// share of the bitrate, and is the shortest of them.
func TestReadAheadIsTheShortestRegion(t *testing.T) {
	now := time.Now()
	const mb = 1 << 20
	secs := func(d time.Duration) float64 { return float64(d.Round(10*time.Millisecond)) / float64(time.Second) }
	at := func(bytes, share float64) float64 {
		return secs(time.Duration(bytes * 8 / (share * 8e6) * float64(time.Second)))
	}

	one := testFile(1000*mb, 8) // 1 MB/s
	only := testHead(one, 0, 20*mb, 10*mb, 1, now, true)
	if obs, main := one.observe(now, now); main != only || secs(obs.ReadAhead) != at(10*mb, 1) {
		t.Errorf("one head: %v, main %v; want 10 MB at the full bitrate", obs.ReadAhead, main == only)
	}

	// A badly interleaved file: video plays 95% of the bytes, audio 5%. The
	// audio's 1 MB lasts 1/0.05 times longer than at the full bitrate, but
	// still less than the video's 50 MB.
	mixed := testFile(1000*mb, 8)
	video := testHead(mixed, 0, 60*mb, 10*mb, 95, now, true)
	testHead(mixed, 100*mb, 102*mb, 101*mb, 5, now, false) // read within revisit
	if obs, main := mixed.observe(now, now); main != video || secs(obs.ReadAhead) != at(mb, 0.05) {
		t.Errorf("interleaved: %v, main is video %v; want the audio's %.2fs", obs.ReadAhead, main == video, at(mb, 0.05))
	}

	// A region read to the end of the file, such as a tail index, holds
	// nothing ahead but cannot run dry; a connected region that has gone
	// quiet holds a vanishing share, which lasts too long to matter. Neither
	// is the shortest.
	tail := testFile(100*mb, 8)
	testHead(tail, 0, 60*mb, 10*mb, 50, now, true)
	testHead(tail, 90*mb, 100*mb, 100*mb, 50, now, true)
	testHead(tail, 70*mb, 71*mb, 70*mb, 1e-12, now, true)
	if obs, _ := tail.observe(now, now); secs(obs.ReadAhead) != at(50*mb, 0.5) {
		t.Errorf("with a fetched and a quiet region: %v, want the video's %.2fs", obs.ReadAhead, at(50*mb, 0.5))
	}

	// After a seek, the head left behind still holds a big history, but no
	// player has read it within revisit: the new head alone counts.
	seek := testFile(1000*mb, 8)
	old := testHead(seek, 0, 300*mb, 290*mb, 1e9, now.Add(-time.Hour), false)
	old.recentAt = now.Add(-2 * revisit)
	jumped := testHead(seek, 500*mb, 502*mb, 500*mb, 1, now, true)
	obs, main := seek.observe(now, now)
	if main != jumped || secs(obs.ReadAhead) != at(2*mb, 1) {
		t.Errorf("after a seek: %v, main is the new head %v; want the new head's 2 MB", obs.ReadAhead, main == jumped)
	}
}

// TestObserveFlowsOnlyPastEveryRamp: a step flows when every worker of the
// regions being played read from upstream past its ramp since the last step.
func TestObserveFlowsOnlyPastEveryRamp(t *testing.T) {
	now := time.Now()
	last := now.Add(-stepEvery)
	f := testFile(1<<30, 8)
	video := testHead(f, 0, 20<<20, 10<<20, 95, now, true)
	audio := testHead(f, 100<<20, 101<<20, 100<<20, 5, now, true)
	vw, aw := &worker{f: f, h: video}, &worker{f: f, h: audio}
	f.workers[vw], f.workers[aw] = struct{}{}, struct{}{}
	vw.meter.upAt.Store(last.Add(-time.Second).UnixNano())
	aw.meter.upAt.Store(last.Add(-time.Second).UnixNano())
	if obs, _ := f.observe(now, last); !obs.Flowing {
		t.Error("both regions up since before the last step: not flowing")
	}
	aw.meter.begin() // the audio region resumes on another node
	if obs, _ := f.observe(now, last); obs.Flowing {
		t.Error("a region reopening: flowing")
	}
	aw.meter.upAt.Store(now.Add(-time.Second).UnixNano())
	if obs, _ := f.observe(now, last); obs.Flowing {
		t.Error("a region up only since mid-step: flowing")
	}
	delete(f.workers, aw)
	if obs, _ := f.observe(now, last); obs.Flowing {
		t.Error("a region short of bytes with nothing fetching: flowing")
	}
}

// TestAGapIsNotFull replays what a session logged: while striping, one
// connection had read to the end of the window and waited there, and the one
// before it crawled. The read-ahead counted as full with nothing in it, so
// the session dropped a connection and stayed on a node delivering 0.5 Mbps
// for 100 s.
func TestAGapIsNotFull(t *testing.T) {
	const mb = 1 << 20
	f := testFile(1000*mb, 8)
	f.window = 100 * mb
	h := testHead(f, 60*mb, 100*mb, 0, 1, time.Now(), true) // [0, 60 MB) is still to come
	front := &worker{f: f, h: h, off: 0, end: 60 * mb}
	back := &worker{f: f, h: h, off: 100 * mb, end: 1000 * mb}
	f.workers[front], f.workers[back] = struct{}{}, struct{}{}
	if back.room() || f.filled {
		t.Errorf("the far worker at the window's end, a gap before it: room, filled %v; want neither", f.filled)
	}
	if !front.room() {
		t.Error("the worker at the gap has no room")
	}

	for i := int64(0); i < 60; i++ {
		f.c.blocks[i] = &block{p: mb, lo: mb, n: mb}
	}
	if back.room() || !f.filled {
		t.Errorf("the gap closed: filled %v, want true", f.filled)
	}
}

// TestStripingWithoutGainStops: a file stripes while upstream delivers
// under the bitrate; when two connections deliver no more than one did, it
// reads on one again, and does not stripe on that node for a while.
func TestStripingWithoutGainStops(t *testing.T) {
	s, _ := newTestServer(t, "http://emby", "media: {connections: 2, cache_mb: 0}")
	play, err := s.ctrl.Play("tv/1", 40)
	if err != nil {
		t.Fatal(err)
	}
	defer play.Release()
	req, _ := http.NewRequest(http.MethodGet, "http://emby/Videos/42/stream", nil)
	w := testWorker(s, "tv/1", play, req, 0, 1<<30, 1<<30, `"v1"`)
	f := w.f
	s.ra.mu.Lock()
	defer s.ra.mu.Unlock()
	f.bitrate, f.window, f.want = 40, 200<<20, 1
	short := func(mbps float64) control.Observation {
		return control.Observation{ReadAhead: 5 * time.Second, Fetched: mbps, Flowing: true}
	}

	f.adjust(short(30))
	if f.want != 2 {
		t.Fatalf("under the bitrate on one connection: want %d, want 2", f.want)
	}
	for range stripeTrial {
		f.adjust(short(31))
	}
	if f.want != 1 {
		t.Fatalf("two connections delivering what one did: want %d, want 1", f.want)
	}
	f.adjust(short(30))
	if f.want != 1 {
		t.Errorf("striped again on the node where it did not help")
	}

	// On a node where it helps, it stays.
	f.noStripe = nil
	f.adjust(short(30))
	for range stripeTrial + 2 {
		f.adjust(short(55))
	}
	if f.want != 2 {
		t.Errorf("two connections delivering 55 Mbps over one's 30: want %d, want 2", f.want)
	}
}
