package proxy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/zhousiru/embolt/internal/control"
	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
)

// Some servers sign each stream URL with a ticket bound to one play session,
// and may revoke it while the file plays. The player cannot tell: it reads
// on until the read-ahead runs dry, then fails. So Embolt keeps, in memory,
// the PlaybackInfo request that earned each ticket. When the server refuses
// the ticket (deny.go), Embolt asks again as the player did, on the session's
// media node, and reads on with the new one. Requests the player still sends with
// the old ticket go upstream with the new one.

const (
	grantCap     = 64
	grantTTL     = 24 * time.Hour
	renewTimeout = 20 * time.Second
	renewWait    = 30 * time.Second // between renewals of one grant, doubling
	renewWaitMax = 5 * time.Minute  // ...up to this
	renewCalm    = 10 * time.Minute // without a renewal: the wait starts over
)

// ticket is what a stream URL carries of its play session.
type ticket struct{ stream, play string }

func ticketOf(u *url.URL) ticket {
	q := u.Query()
	return ticket{stream: qget(q, "StreamTicket"), play: qget(q, "PlaySessionId")}
}

// grant is one media source a player was allowed to stream.
type grant struct {
	source string
	info   *http.Request // the PlaybackInfo request, with its credentials
	used   time.Time     // guarded by tickets.mu
	now    ticket        // guarded by tickets.mu

	mu    sync.Mutex // held while renewing
	last  time.Time  // the latest renewal
	waits int        // renewals since the last calm
}

// tickets finds the grant behind a stream URL, by any ticket it ever had.
// Only URLs that carry a StreamTicket have one.
type tickets struct {
	mu sync.Mutex
	m  map[string]*grant // by StreamTicket
}

// learn remembers that info earned t for source.
func (ts *tickets) learn(t ticket, source string, info *http.Request) {
	if t.stream == "" || source == "" || !replayable(info) {
		return
	}
	// Without the player's context: the grant outlives its request.
	info = info.Clone(context.Background())
	ts.mu.Lock()
	defer ts.mu.Unlock()
	now := time.Now()
	if ts.m == nil {
		ts.m = map[string]*grant{}
	}
	ts.trim(now)
	ts.m[t.stream] = &grant{source: source, info: info, used: now, now: t}
}

// trim drops the grants unused for grantTTL, and the least recently used
// while there is no room for one more. Requires ts.mu.
func (ts *tickets) trim(now time.Time) {
	var oldest *grant
	for k, g := range ts.m {
		if now.Sub(g.used) > grantTTL {
			delete(ts.m, k)
		} else if oldest == nil || g.used.Before(oldest.used) {
			oldest = g
		}
	}
	if len(ts.m) < grantCap || oldest == nil {
		return
	}
	for k, g := range ts.m {
		if g == oldest {
			delete(ts.m, k)
		}
	}
}

func (ts *tickets) find(t ticket) *grant {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	g := ts.m[t.stream]
	if g != nil {
		g.used = time.Now()
	}
	return g
}

func (ts *tickets) current(g *grant) ticket {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return g.now
}

// replace makes t the ticket of g; its old ones still find it.
func (ts *tickets) replace(g *grant, t ticket) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.trim(time.Now())
	g.now = t
	ts.m[t.stream] = g
}

// refresh returns req with its grant's latest ticket: req itself when it
// carries that one already, or has no grant.
func (ts *tickets) refresh(req *http.Request) *http.Request {
	t := ticketOf(req.URL)
	g := ts.find(t)
	if g == nil {
		return req
	}
	now := ts.current(g)
	if now.stream == t.stream {
		return req
	}
	return withTicket(req, now)
}

// withTicket copies req, with t in place of the ticket in its URL.
func withTicket(req *http.Request, t ticket) *http.Request {
	q := req.URL.Query()
	for k := range q {
		switch strings.ToLower(k) {
		case "streamticket":
			q.Set(k, t.stream)
		case "playsessionid":
			if t.play != "" {
				q.Set(k, t.play)
			}
		}
	}
	out := req.Clone(req.Context())
	out.URL.RawQuery = q.Encode()
	return out
}

// renew answers a stream request the server refused with one it may allow:
// the same with a new ticket. It returns nil when the request has no ticket
// Embolt can renew, a renewal failed, or one ran a moment ago.
func (s *Server) renew(req *http.Request, play *control.Playback) *http.Request {
	session := play.Key()
	old := ticketOf(req.URL)
	g := s.tickets.find(old)
	if g == nil {
		if old.stream != "" {
			slog.Warn("stream ticket not renewed", "session", session, "err", "its PlaybackInfo request is not known")
		}
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if now := s.tickets.current(g); now.stream != old.stream {
		return withTicket(req, now) // another request renewed it meanwhile
	}
	since := time.Since(g.last)
	if since > renewCalm {
		g.waits = 0
	}
	if g.waits > 0 && since < min(renewWaitMax, renewWait<<min(g.waits-1, 10)) {
		return nil
	}
	g.last = time.Now()
	g.waits++
	t, err := s.askTicket(g, play.Node())
	if err == nil && t.stream == old.stream {
		err = errors.New("the server gave the same ticket again")
	}
	if err != nil {
		slog.Warn("stream ticket not renewed", "session", session, "err", measure.Redact(err))
		return nil
	}
	s.tickets.replace(g, t)
	slog.Info("stream ticket renewed", "session", session, "took_s", round1(time.Since(g.last).Seconds()))
	return withTicket(req, t)
}

// askTicket sends g's PlaybackInfo request again, on n, which will read with
// the ticket, and returns the ticket of g's source from the answer.
func (s *Server) askTicket(g *grant, n *nodes.Node) (ticket, error) {
	// Not the caller's context: others may be waiting for this ticket too.
	ctx, cancel := context.WithTimeout(context.Background(), renewTimeout)
	defer cancel()
	req, err := rewind(g.info.WithContext(ctx))
	if err != nil {
		return ticket{}, err
	}
	resp, err := s.send(n, req, true)
	if err != nil {
		if resp, err = s.failoverControl(req, n, err); err != nil {
			return ticket{}, err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ticket{}, fmt.Errorf("PlaybackInfo answered %s: %s", resp.Status, reason(resp))
	}
	var info struct {
		PlaySessionId string
		MediaSources  []struct{ Id, DirectStreamUrl string }
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&info); err != nil {
		return ticket{}, errors.New("PlaybackInfo is not JSON")
	}
	for _, ms := range info.MediaSources {
		if ms.Id != g.source {
			continue
		}
		u, err := url.Parse(ms.DirectStreamUrl)
		if err != nil {
			break // err quotes the URL
		}
		if t := ticketOf(u); t.stream != "" {
			t.play = cmp.Or(t.play, info.PlaySessionId)
			return t, nil
		}
	}
	return ticket{}, errors.New("PlaybackInfo has no ticket for the media source")
}

var reSecret = regexp.MustCompile(`[A-Za-z0-9_\-+/=.%]{24,}`)

const (
	reasonPeek = 1 << 10
	reasonMax  = 200
)

// reason is the start of an error answer's body, for the log. The body can
// still be read whole. Words long enough to be a token or an ID are cut.
func reason(resp *http.Response) string {
	body := resp.Body
	watchdog := time.AfterFunc(stallAfter, func() { body.Close() })
	head, _ := io.ReadAll(io.LimitReader(body, reasonPeek))
	watchdog.Stop()
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), body), body}
	if resp.Header.Get("Content-Encoding") != "" {
		return "(compressed)"
	}
	text := strings.Join(strings.Fields(strings.ToValidUTF8(string(head), "")), " ")
	text = reSecret.ReplaceAllString(text, "***")
	if r := []rune(text); len(r) > reasonMax {
		text = string(r[:reasonMax]) + "…"
	}
	return text
}
