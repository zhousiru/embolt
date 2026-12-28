package proxy

import (
	"bytes"
	"context"
	"fmt"
	"github.com/zhousiru/embolt/internal/measure"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const fourDirectNodes = `
  - {name: a, type: direct, udp: false}
  - {name: b, type: direct, udp: true}
  - {name: c, type: direct, udp: false, ip-version: ipv4}
  - {name: d, type: direct, udp: true, ip-version: ipv4}
`

// A truncated body followed by a denied exit must still arrive intact in
// one player response, using the original byte offset and validator.
func TestForbiddenFailoverPreservesStream(t *testing.T) {
	for _, midstream := range []bool{false, true} {
		t.Run(fmt.Sprintf("midstream=%v", midstream), func(t *testing.T) {
			file := bytes.Repeat([]byte("0123456789abcdef"), 1<<17)
			var requests atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := requests.Add(1)
				w.Header().Set("ETag", `"v1"`)
				if midstream && call == 1 {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 1000-%d/%d", len(file)-1, len(file)))
					w.Header().Set("Content-Length", fmt.Sprint(len(file)-1000))
					w.WriteHeader(http.StatusPartialContent)
					w.Write(file[1000 : 1000+chunkSize])
					return // unexpected EOF
				}
				if (!midstream && call == 1) || (midstream && call == 2) {
					http.Error(w, "exit forbidden", http.StatusForbidden)
					return
				}
				if midstream && (r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", 1000+chunkSize) || r.Header.Get("If-Range") != `"v1"`) {
					t.Errorf("resume headers: Range=%q If-Range=%q", r.Header.Get("Range"), r.Header.Get("If-Range"))
				}
				http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
			}))
			defer upstream.Close()
			s, pool := newTestServerNodes(t, upstream.URL, fourDirectNodes)
			px := httptest.NewServer(s)
			defer px.Close()
			req, _ := http.NewRequest(http.MethodGet, px.URL+"/Videos/42/stream?Static=true&PlaySessionId=forbidden", nil)
			req.Header.Set("Range", "bytes=1000-")
			client := &http.Client{Timeout: 10 * time.Second}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusPartialContent || !bytes.Equal(got, file[1000:]) {
				t.Fatalf("status=%d bytes=%d err=%v; want intact 206", resp.StatusCode, len(got), err)
			}
			open := 0
			for _, n := range pool.All() {
				if s.stats.Open(n, time.Now()) {
					open++
				}
			}
			if open != 1 {
				t.Fatalf("open breakers=%d, want denied node only", open)
			}
			want := int32(2)
			if midstream {
				want = 3
			}
			if requests.Load() != want {
				t.Fatalf("requests=%d want=%d", requests.Load(), want)
			}
		})
	}
}

// A 403 is tried on one other node, and with both refusing no node is
// blamed; other client errors retain their original response instead of
// cycling through exits.
func TestMediaHTTPErrorPolicy(t *testing.T) {
	for _, code := range []int{401, 403, 404, 410, 416, 429} {
		for _, passthrough := range []bool{false, true} {
			t.Run(fmt.Sprintf("status=%d/passthrough=%v", code, passthrough), func(t *testing.T) {
				var mu sync.Mutex
				peers := map[string]int{}
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					peers[r.RemoteAddr]++
					mu.Unlock()
					http.Error(w, "denied", code)
				}))
				defer upstream.Close()
				logs := captureLogs(t)
				s, pool := newTestServerNodes(t, upstream.URL, fourDirectNodes)
				req := httptest.NewRequest(http.MethodGet, "/Videos/42/stream?Static=true&PlaySessionId=denied", nil)
				req.Header.Set("Range", "bytes=0-")
				if passthrough {
					req.Header.Set("Range", "bytes=-100")
				}
				w := httptest.NewRecorder()
				s.ServeHTTP(w, req)
				if w.Code != code {
					t.Fatalf("status=%d want=%d", w.Code, code)
				}
				if body := w.Body.String(); body != "denied\n" {
					t.Fatalf("body=%q, want upstream's whole", body)
				}
				logged := regexp.MustCompile(fmt.Sprintf(`msg="media request not served" session=192\.0\.2\.1/42 node=\w+ status=%d .*reason=denied`, code)).
					MatchString(logs.String())
				if logged != (code != 403) { // a 403 has its own log
					t.Fatalf("logged=%v for %d:\n%s", logged, code, logs)
				}
				want := 1
				if code == 403 {
					want = denyNodes
				}
				open := 0
				for _, n := range pool.All() {
					if s.stats.Open(n, time.Now()) {
						open++
					}
				}
				if wantOpen := 0; open != wantOpen {
					t.Fatalf("open breakers=%d want=%d", open, wantOpen)
				}
				mu.Lock()
				defer mu.Unlock()
				if len(peers) != want {
					t.Fatalf("peers=%v want %d distinct exits", peers, want)
				}
				for peer, count := range peers {
					if count != 1 {
						t.Errorf("exit %s retried %d times", peer, count)
					}
				}
			})
		}
	}
}

func TestResumeHTTPErrorPolicy(t *testing.T) {
	for _, code := range []int{200, 206, 401, 403, 404, 410, 416, 429, 503} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var requests atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("ETag", `"changed"`)
				if code == 206 {
					w.Header().Set("Content-Range", "bytes 100-1024/1025")
				}
				w.WriteHeader(code)
			}))
			defer upstream.Close()
			s, pool := newTestServerNodes(t, upstream.URL, fourDirectNodes)
			play, err := s.ctrl.Play("tv/1", 20)
			if err != nil {
				t.Fatal(err)
			}
			defer play.Release()
			req, _ := http.NewRequest(http.MethodGet, upstream.URL+"/Videos/42/stream", nil)
			w := testWorker(s, "tv/1", play, req, 100, 1024, 1024, `"original"`)
			resp, err := w.reopen(switchTo{play.Node()})
			if resp != nil {
				resp.Body.Close()
				t.Fatal("unexpected successful resume")
			}
			if err == nil {
				t.Fatal("missing error")
			}
			if (code == 200 || code == 206) && err != errChanged {
				t.Fatalf("got %v, want file changed", err)
			}
			want := int32(1)
			if code == 403 {
				want = denyNodes
				if err != errRefused {
					t.Fatalf("got %v, want the request refused", err)
				}
			}
			if code == 503 {
				want = 2
			}
			if requests.Load() != want {
				t.Fatalf("requests=%d want=%d", requests.Load(), want)
			}
			open := 0
			for _, n := range pool.All() {
				if s.stats.Open(n, time.Now()) {
					open++
				}
			}
			if open != 0 {
				t.Fatalf("open breakers=%d, want none: no node was allowed the request", open)
			}
			if s.ctrl.Sessions()[0].Failovers != 0 {
				t.Fatal("failed resume counted as successful switch")
			}
		})
	}
}

// A denied node stays excluded across independent requests, successful control
// traffic and probe samples, rather than only within one failover loop.
func TestDeniedNodeStaysExcluded(t *testing.T) {
	s, pool := newTestServerNodes(t, "http://emby", fourDirectNodes)
	n := pool.All()[0]
	s.deny(n)
	until := s.stats.State(n).OpenUntil
	for _, code := range []int{200, 206, 302, 401, 404, 429, 503} {
		s.observe(t.Context(), n, &http.Response{StatusCode: code}, nil)
	}
	s.stats.Record(n, measure.Sample{Kind: measure.KindPing, TTFB: time.Millisecond})
	s.stats.Record(n, measure.Sample{Kind: measure.KindPassive, Bytes: 1 << 20, Dur: time.Second})
	if s.stats.State(n).OpenUntil != until || !s.stats.Open(n, time.Now()) {
		t.Fatal("success cleared active cooldown")
	}
	play, err := s.ctrl.Play("fresh/session", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer play.Release()
	if play.Node() == n {
		t.Fatal("new playback selected denied node")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	other := pool.All()[1]
	s.observe(ctx, other, &http.Response{StatusCode: 403}, nil)
	s.observe(t.Context(), other, &http.Response{StatusCode: 403}, nil)
	if s.stats.Open(other, time.Now()) {
		t.Fatal("a 403 tripped the breaker before another node was allowed the request")
	}
}

func TestPingHTTPOutcomes(t *testing.T) {
	for _, code := range []int{200, 403, 401, 429, 503} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
			defer upstream.Close()
			s, pool := newTestServerNodes(t, upstream.URL, fourDirectNodes)
			n := pool.All()[0]
			base, _ := url.Parse(upstream.URL)
			sample, err := measure.Ping(t.Context(), n, base)
			if err != nil {
				t.Fatal(err)
			}
			s.stats.Record(n, sample)
			if s.stats.Open(n, time.Now()) != (code == 403) {
				t.Fatal("incorrect ping breaker outcome")
			}
			if s.stats.State(n).RTT.Measured() != (code == 200) {
				t.Fatal("HTTP error measured as healthy ping")
			}
		})
	}
}

// An explored stretch the server refuses pauses exploration, and blames no
// node: the session's own node reads the file at the same time, so a
// refusal may be of the second connection, not of the node.
func TestExploreDenialPausesExploration(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }))
	defer upstream.Close()
	s, pool := newTestServerNodes(t, upstream.URL, fourDirectNodes)
	play, err := s.ctrl.Play("main/session", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer play.Release()
	for _, n := range pool.All() {
		if n == play.Node() {
			continue
		}
		req, _ := http.NewRequest(http.MethodGet, upstream.URL+"/Videos/42/stream", nil)
		probe := test{s: s, req: req, from: 0, end: 100}
		probe.run(t.Context(), play, n)
		if s.stats.Open(n, time.Now()) || s.stats.Open(play.Node(), time.Now()) {
			t.Fatal("a refused exploration tripped a breaker")
		}
		if _, paused := s.ctrl.Testing(); paused.IsZero() {
			t.Fatal("a refused exploration did not pause exploration")
		}
		break
	}
}

func TestExpiredCachedLinkDoesNotTripBreaker(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/expired" {
			w.WriteHeader(403)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader([]byte("media")))
	}))
	defer upstream.Close()
	s, _ := newTestServerNodes(t, upstream.URL, fourDirectNodes)
	play, err := s.ctrl.Play("link/session", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer play.Release()
	n := play.Node()
	req, _ := http.NewRequest(http.MethodGet, upstream.URL+"/Videos/42/stream", nil)
	expired, _ := url.Parse(upstream.URL + "/expired")
	s.links.put(n, req.URL.String(), expired)
	w := &worker{s: s, play: play, req: req, ctx: t.Context()}
	resp, err := w.open(t.Context(), n, "bytes=0-", "")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 206 || s.stats.Open(n, time.Now()) {
		t.Fatal("expired link was treated as final denial")
	}
}

// logBuffer is what the server logged, as text.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// captureLogs collects the default logger's output until the test ends.
func captureLogs(t *testing.T) *logBuffer {
	l, was := &logBuffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(l, nil)))
	t.Cleanup(func() { slog.SetDefault(was) })
	return l
}
