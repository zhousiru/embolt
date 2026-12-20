package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func openBreakers(s *Server) int {
	open := 0
	for _, n := range s.ctrl.Nodes() {
		if n.BreakerOpen {
			open++
		}
	}
	return open
}

// TestRefusedStreamTriesOneNodeAfterward: a stream every node is refused
// reaches the player as 403 after two nodes, blames none, and later tries of
// the same request use one node until the server allows it again.
func TestRefusedStreamTriesOneNodeAfterward(t *testing.T) {
	var calls atomic.Int32
	var allow atomic.Bool
	file := bytes.Repeat([]byte("x"), 4096)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !allow.Load() {
			http.Error(w, "ticket revoked", http.StatusForbidden)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	}))
	defer upstream.Close()
	s, _ := newTestServerNodes(t, upstream.URL, fourDirectNodes)
	get := func() int {
		req := httptest.NewRequest(http.MethodGet, "/Videos/42/stream?Static=true&StreamTicket=t1", nil)
		req.Header.Set("Range", "bytes=0-")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w.Code
	}
	if code := get(); code != http.StatusForbidden || calls.Load() != denyNodes {
		t.Fatalf("first: status %d after %d upstream requests, want 403 after %d", code, calls.Load(), denyNodes)
	}
	if code := get(); code != http.StatusForbidden || calls.Load() != denyNodes+1 {
		t.Fatalf("again: status %d after %d upstream requests, want 403 after one more", code, calls.Load())
	}
	if open := openBreakers(s); open != 0 {
		t.Fatalf("%d breakers open; the request was refused, not the nodes", open)
	}
	allow.Store(true)
	if code := get(); code != http.StatusPartialContent {
		t.Fatalf("once allowed: status %d", code)
	}
	if s.refused.has("GET " + upstream.URL + "/Videos/42/stream?Static=true&StreamTicket=t1") {
		t.Error("an allowed request stays remembered as refused")
	}
}

// TestRefusedResumeReachesThePlayer: the server revokes a stream mid-play.
// The resume is refused on two nodes, the held bytes stop answering the
// player's credential, and the player's next request gets the 403 instead of
// reading held bytes and stalling at the gap forever.
func TestRefusedResumeReachesThePlayer(t *testing.T) {
	file := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // 1 MiB
	cut := 3 * chunkSize
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			http.Error(w, "ticket revoked", http.StatusForbidden)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(file)-1, len(file)))
		w.Header().Set("Content-Length", fmt.Sprint(len(file)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(file[:cut])
	}))
	defer upstream.Close()
	s, _ := newTestServerNodes(t, upstream.URL, fourDirectNodes)
	px := httptest.NewServer(s)
	defer px.Close()
	client := &http.Client{Timeout: 10 * time.Second}
	get := func(from int) (int, int) {
		req, _ := http.NewRequest(http.MethodGet, px.URL+"/Videos/42/stream?Static=true&StreamTicket=t1&api_key=tok", nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", from))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		got, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, len(got)
	}
	code, got := get(0)
	if code != http.StatusPartialContent || got < cut || got >= len(file) {
		t.Fatalf("first read: status %d, %d bytes; want the bytes before the cut", code, got)
	}
	if code, _ := get(got); code != http.StatusForbidden {
		t.Fatalf("after the refusal: status %d, want the 403", code)
	}
	if code, _ := get(0); code != http.StatusForbidden {
		t.Fatalf("held bytes still answer a refused request: status %d", code)
	}
	if open := openBreakers(s); open != 0 {
		t.Fatalf("%d breakers open; the request was refused, not the nodes", open)
	}
	if n := calls.Load(); n != 1+denyNodes+2 {
		t.Errorf("%d upstream requests, want the read, %d for the resume, and one per later request", n, denyNodes)
	}
}

// TestControlDenialIsJudgedOnAnotherNode: a browsing request refused on the
// primary is sent once more elsewhere. Allowed there, the primary is denied
// and replaced; refused there too, the 403 reaches the player and no node is
// blamed.
func TestControlDenialIsJudgedOnAnotherNode(t *testing.T) {
	for _, allowedElsewhere := range []bool{true, false} {
		t.Run(fmt.Sprintf("allowed elsewhere=%v", allowedElsewhere), func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 || !allowedElsewhere {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				w.Write([]byte(`{}`))
			}))
			defer upstream.Close()
			s, _ := newTestServerNodes(t, upstream.URL, fourDirectNodes)
			primary, _ := s.ctrl.Primary()
			get := func() int {
				w := httptest.NewRecorder()
				s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emby/Users/u1/Views", nil))
				return w.Code
			}
			code := get()
			now, _ := s.ctrl.Primary()
			switch {
			case allowedElsewhere && (code != http.StatusOK || openBreakers(s) != 1 || now == primary):
				t.Fatalf("status %d, %d breakers open, primary moved %v; want 200, the primary denied and replaced", code, openBreakers(s), now != primary)
			case !allowedElsewhere && (code != http.StatusForbidden || openBreakers(s) != 0 || now != primary || calls.Load() != 2):
				t.Fatalf("status %d after %d requests, %d breakers open, primary moved %v; want 403 after 2, none blamed",
					code, calls.Load(), openBreakers(s), now != primary)
			}
			if !allowedElsewhere {
				get()
				if calls.Load() != 3 {
					t.Errorf("a refused request was sent to %d nodes again, want one", calls.Load()-2)
				}
			}
		})
	}
}
