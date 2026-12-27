package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// ticketServer signs stream URLs as embygo does: a ticket is bound to its
// play session, and only the newest is served once revoke ran.
type ticketServer struct {
	*httptest.Server
	mu      sync.Mutex
	file    []byte
	cut     int  // the first answer breaks off after this many bytes, revoking its ticket
	locked  bool // PlaybackInfo refuses too
	issued  int
	valid   string
	infos   int
	streams int
	starts  []string // the Range of each stream request served
}

func newTicketServer(t *testing.T, file []byte, cut int) *ticketServer {
	ts := &ticketServer{file: file, cut: cut}
	ts.Server = httptest.NewServer(ts)
	t.Cleanup(ts.Close)
	return ts
}

func (ts *ticketServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/PlaybackInfo") {
		ts.infos++
		body, _ := io.ReadAll(r.Body)
		if ts.locked || r.Header.Get("X-Emby-Token") != "tok" || string(body) != `{"DeviceProfile":{}}` {
			http.Error(w, "session gone", http.StatusUnauthorized)
			return
		}
		ts.issued++
		ts.valid = fmt.Sprintf("t%d", ts.issued)
		json.NewEncoder(w).Encode(map[string]any{
			"PlaySessionId": "p" + ts.valid,
			"MediaSources": []any{
				map[string]any{"Id": "other", "DirectStreamUrl": "/Videos/42/stream?MediaSourceId=other&StreamTicket=wrong"},
				map[string]any{"Id": "src", "DirectStreamUrl": "/Videos/42/stream?MediaSourceId=src&Static=true&PlaySessionId=p" + ts.valid + "&StreamTicket=" + ts.valid},
			},
		})
		return
	}
	ts.streams++
	q := r.URL.Query()
	if q.Get("StreamTicket") != ts.valid || q.Get("PlaySessionId") != "p"+ts.valid {
		http.Error(w, `{"Message":"ticket revoked eyJhbGciOiJIUzI1NiJ9abcdefgh"}`, http.StatusForbidden)
		return
	}
	ts.starts = append(ts.starts, r.Header.Get("Range"))
	w.Header().Set("ETag", `"v1"`)
	if ts.cut > 0 && len(ts.starts) == 1 {
		ts.valid = "none"
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(ts.file)-1, len(ts.file)))
		w.Header().Set("Content-Length", fmt.Sprint(len(ts.file)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(ts.file[:ts.cut])
		return
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(ts.file))
}

func (ts *ticketServer) set(f func()) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	f()
}

// play asks px for PlaybackInfo as a player does, and returns the stream URL.
func play(t *testing.T, px string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, px+"/Items/42/PlaybackInfo?UserId=u1", strings.NewReader(`{"DeviceProfile":{}}`))
	req.Header.Set("X-Emby-Token", "tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var info struct {
		MediaSources []struct{ DirectStreamUrl string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil || len(info.MediaSources) != 2 {
		t.Fatalf("PlaybackInfo: status %d, %v", resp.StatusCode, err)
	}
	return px + info.MediaSources[1].DirectStreamUrl
}

func fetchRange(t *testing.T, u, rng string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, u, nil)
	req.Header.Set("Range", rng)
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, got
}

// TestRevokedTicketIsRenewedMidStream: the server revokes the ticket while
// the player reads. The player sees one unbroken answer, resumed at the
// next byte with a new ticket earned with the player's own request.
func TestRevokedTicketIsRenewedMidStream(t *testing.T) {
	file := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	cut := 3 * chunkSize
	up := newTicketServer(t, file, cut)
	s, _ := newTestServerNodes(t, up.URL, fourDirectNodes)
	px := httptest.NewServer(s)
	defer px.Close()

	u := play(t, px.URL)
	code, got := fetchRange(t, u, "bytes=0-")
	if code != http.StatusPartialContent || !bytes.Equal(got, file) {
		t.Fatalf("status %d, %d bytes; want the whole file of %d", code, len(got), len(file))
	}
	up.set(func() {
		if up.infos != 2 {
			t.Errorf("%d PlaybackInfo requests, want the player's and one renewal", up.infos)
		}
		if len(up.starts) != 2 || !strings.HasPrefix(up.starts[1], fmt.Sprintf("bytes=%d-", cut)) {
			t.Errorf("served ranges %q, want a resume at %d", up.starts, cut)
		}
	})
	if n := openBreakers(s); n != 0 {
		t.Errorf("%d breakers open; the ticket was refused, not the nodes", n)
	}
}

// TestRevokedTicketAsksNoOtherNode: a node the ticket worked on is refused
// it now. The worker renews it at once and reads on through the same node:
// no other shows the server its exit IP.
func TestRevokedTicketAsksNoOtherNode(t *testing.T) {
	file := make([]byte, 1<<20)
	up := newTicketServer(t, file, 0)
	s, _ := newTestServerNodes(t, up.URL, fourDirectNodes)
	px := httptest.NewServer(s)
	defer px.Close()
	u := play(t, px.URL)
	stream, err := s.ctrl.Play("tv/1", 20)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Release()
	req, _ := http.NewRequest(http.MethodGet, up.URL+strings.TrimPrefix(u, px.URL), nil)
	size := int64(len(file))
	w := testWorker(s, "tv/1", stream, req, 0, size, size, `"v1"`)
	longAhead(w)
	media := stream.Node()
	resume := func(cause error, streams, infos int) {
		t.Helper()
		resp, err := w.reopen(cause)
		if err != nil {
			t.Fatalf("resume after %v: %v", cause, err)
		}
		resp.Body.Close()
		up.set(func() {
			if up.streams != streams || up.infos != infos {
				t.Errorf("%d stream requests and %d for PlaybackInfo, want %d and %d", up.streams, up.infos, streams, infos)
			}
		})
	}
	resume(nil, 1, 1)
	w.live.got = 1 // it carried video before the ticket went
	up.set(func() { up.valid = "none" })
	resume(errStall, 3, 2) // refused, then served with the new ticket
	if ses := s.ctrl.Sessions()[0]; w.node != media || ses.ExitIPs != 1 || ses.Failovers != 0 {
		t.Errorf("on %v after %d failovers and %d exit IPs, want %v after 0 and 1", w.node, ses.Failovers, ses.ExitIPs, media)
	}
}

// TestRevokedTicketIsRenewedForNewRequests: a new request with the old URL,
// and one Embolt passes through, both work after a revocation, on one renewal.
func TestRevokedTicketIsRenewedForNewRequests(t *testing.T) {
	file := bytes.Repeat([]byte("x"), 4096)
	for _, rng := range []string{"bytes=0-", "bytes=-100"} { // from the store; passed through
		t.Run(rng, func(t *testing.T) {
			up := newTicketServer(t, file, 0)
			s, _ := newTestServerNodes(t, up.URL, fourDirectNodes)
			px := httptest.NewServer(s)
			defer px.Close()
			u := play(t, px.URL)
			up.set(func() { up.valid = "none" })
			for range 2 {
				if code, _ := fetchRange(t, u, rng); code != http.StatusPartialContent {
					t.Fatalf("status %d, want 206 with a new ticket", code)
				}
			}
			if code, _ := fetchRange(t, u, "bytes=-7"); code != http.StatusPartialContent {
				t.Fatalf("later request: status %d", code)
			}
			up.set(func() {
				if up.infos != 2 {
					t.Errorf("%d PlaybackInfo requests, want 2", up.infos)
				}
			})
		})
	}
}

// TestRefusedRenewalReachesThePlayer: when the session itself is gone the
// player gets the 403, and its retries do not each ask for a new ticket.
func TestRefusedRenewalReachesThePlayer(t *testing.T) {
	up := newTicketServer(t, []byte("x"), 0)
	s, _ := newTestServerNodes(t, up.URL, fourDirectNodes)
	px := httptest.NewServer(s)
	defer px.Close()
	u := play(t, px.URL)
	up.set(func() { up.valid, up.locked = "none", true })
	for range 3 {
		code, body := fetchRange(t, u, "bytes=0-")
		if code != http.StatusForbidden || !strings.Contains(string(body), "eyJhbGciOiJIUzI1NiJ9abcdefgh") {
			t.Fatalf("status %d %q, want the server's 403 whole", code, body)
		}
	}
	up.set(func() {
		if up.infos != 2 {
			t.Errorf("%d PlaybackInfo requests, want the player's and one renewal", up.infos)
		}
	})
}

// TestRefusedFileRests: a file refused mid-stream does not ask upstream
// again and again while the player reads what is held.
func TestRefusedFileRests(t *testing.T) {
	file := bytes.Repeat([]byte("0123456789abcdef"), 1<<20) // 16 MiB
	up := newTicketServer(t, file, 8<<20)
	s, _ := newTestServerNodes(t, up.URL, fourDirectNodes)
	s.ctrl.Refused() // no test: its stream request would count here
	px := httptest.NewServer(s)
	defer px.Close()
	u := play(t, px.URL)
	up.set(func() { up.locked = true })
	resp, err := http.DefaultClient.Do(func() *http.Request {
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		req.Header.Set("Range", "bytes=0-")
		return req
	}())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	for range 50 { // read slowly, so that every block handed over schedules
		io.CopyN(io.Discard, resp.Body, 100<<10)
		time.Sleep(50 * time.Millisecond)
	}
	up.set(func() {
		if up.streams > 1+denyNodes {
			t.Errorf("%d stream requests, want the read and %d refusals", up.streams, denyNodes)
		}
	})
}

func TestReasonHidesSecrets(t *testing.T) {
	resp := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ticket\n eyJhbGciOiJIUzI1NiJ9abcdefgh  revoked"))}
	if got := reason(resp); got != "ticket *** revoked" {
		t.Errorf("reason %q", got)
	}
	if b, _ := io.ReadAll(resp.Body); !strings.Contains(string(b), "eyJ") {
		t.Errorf("the body is not whole after reason: %q", b)
	}
}

func TestTicketsForgetTheLeastUsed(t *testing.T) {
	var ts tickets
	info := httptest.NewRequest(http.MethodPost, "/Items/1/PlaybackInfo", nil)
	for i := range grantCap + 5 {
		ts.learn(ticketOf(&url.URL{RawQuery: fmt.Sprintf("streamticket=t%d", i)}), "src", info)
		ts.find(ticket{stream: "t0"}) // in use
	}
	if len(ts.m) != grantCap {
		t.Errorf("%d grants kept, want %d", len(ts.m), grantCap)
	}
	if ts.find(ticket{stream: "t0"}) == nil || ts.find(ticket{stream: "t1"}) != nil {
		t.Error("the grant in use was dropped, or the least used kept")
	}
}
