package proxy

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/zhousiru/embolt/internal/control"
	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
)

const (
	chunkSize   = 64 << 10
	stallAfter  = 4 * time.Second  // no bytes this long: fail over at once
	answerAfter = 2 * stallAfter   // no answer this long: the same
	pauseLimit  = 30 * time.Second // read-ahead full this long: close the upstream
	stepEvery   = 2 * time.Second  // controller evaluation period
	maxAttempts = 3

	// refusedPause is how long a file the server refuses fetches nothing on
	// its own. A player's next request still asks at once.
	refusedPause = 30 * time.Second
)

var (
	errStall   = errors.New("stall")
	errPaused  = errors.New("paused")
	errChanged = errors.New("file changed upstream")

	underrun = promauto.NewCounter(prometheus.CounterOpts{
		Name: "embolt_session_stall_seconds_total",
		Help: "Seconds player connections waited on an empty read-ahead buffer.",
	})
	exploreBytes = promauto.NewCounter(prometheus.CounterOpts{
		Name: "embolt_explore_bytes_total",
		Help: "Bytes read by speed tests through explored nodes; kept as read-ahead when the file is unchanged.",
	})
	chunks = sync.Pool{New: func() any { return new([chunkSize]byte) }}
)

// switchTo is the cause given when the controller moves a worker off a node
// that puts playback at risk.
type switchTo struct{ n *nodes.Node }

func (switchTo) Error() string { return "risk" }

// worker fetches a file's stretches from upstream into the store, one job
// at a time, on the session's media node. When its connection fails, it
// resumes at its next byte, on a new one or on another node, so the players
// reading the store see one unbroken stream.
type worker struct {
	s    *Server
	f    *file
	play *control.Stream // the file's
	req  *http.Request   // outbound template: target URL and a served player's headers

	ctx    context.Context // ends when the file closes
	cancel context.CancelFunc

	// The job, guarded by ra.mu: the head it serves, its next byte, and the
	// end of its stretch, exclusive. gen is the content version it writes.
	h        *head
	off, end int64
	gen      int

	// Owned by the worker's goroutine once it runs.
	node      *nodes.Node
	last      int64 // last byte the live attempt asked for
	total     int64 // full size from Content-Range, -1 if unknown
	validator string
	meter     meter

	mu   sync.Mutex
	live *attempt // the latest upstream attempt
}

// newWorker claims j for a new worker of f. Requires ra.mu.
func (f *file) newWorker(j job) *worker {
	ctx, cancel := context.WithCancel(context.Background())
	w := &worker{s: f.s, f: f, play: f.play, req: f.req, ctx: ctx, cancel: cancel,
		h: j.h, off: j.from, end: j.end, gen: f.c.gen, last: -1, total: -1}
	f.workers[w] = struct{}{}
	upstreamConns.Inc()
	return w
}

// leave ends the worker's claim. Requires ra.mu.
func (w *worker) leave() {
	if _, ok := w.f.workers[w]; !ok {
		return
	}
	delete(w.f.workers, w)
	w.cancel()
	upstreamConns.Dec()
	w.f.c.notify()
}

// serves reports whether resp can fill the store from first: a 206 from that
// byte, or a 200 of the whole file, of a known size.
func (w *worker) serves(resp *http.Response, first int64) bool {
	switch resp.StatusCode {
	case http.StatusPartialContent:
		off := w.parseRange(resp)
		return off == first && w.total >= 0
	case http.StatusOK:
		w.parseRange(resp)
		return first == 0 && w.total >= 0
	}
	return false
}

// redirect ends the worker's live attempt with cause, for reopen to act on.
// A worker that is paused or already reopening follows the session by itself.
func (w *worker) redirect(cause error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if a := w.live; a != nil {
		a.cancel(cause)
	}
}

func (w *worker) setLive(a *attempt) {
	w.mu.Lock()
	w.live = a
	w.mu.Unlock()
}

// run fills the worker's job, then takes the next, until no stretch needs
// it, the file closes, or no node can continue. resp, if not nil, is its
// first job's answer.
func (w *worker) run(resp *http.Response) {
	ra := w.s.ra
	defer func() {
		ra.mu.Lock()
		w.leave()
		ra.mu.Unlock()
	}()
	var err error
	if resp == nil {
		if resp, err = w.reopen(nil); err != nil {
			w.failed(err)
			return
		}
	}
	for {
		err = w.pump(resp.Body.(*attempt))
		resp.Body.Close()
		if w.ctx.Err() != nil {
			return
		}
		if err == nil || errors.Is(err, errPaused) {
			ra.mu.Lock()
			now := time.Now()
			j, ok := job{}, w.f.busy(now, w) < w.f.allowed(now)
			if ok {
				j, ok = w.f.nextJob(w)
			}
			if ok {
				w.h, w.off, w.end, w.gen = j.h, j.from, j.end, w.f.c.gen
				w.req = cmp.Or(w.f.req, w.req)
			}
			ra.mu.Unlock()
			if !ok {
				return
			}
			resp, err = w.reopen(nil)
		} else {
			resp, err = w.reopen(err)
		}
		if err != nil {
			w.failed(err)
			return
		}
	}
}

// failed ends a worker no node could continue. A file that changed upstream
// drops its old bytes; else, with no other worker left, readers waiting at
// a gap give up, and their players re-request. A request the server refuses
// also loses its players' right to the held bytes, so their next request
// reaches upstream and they get the refusal.
func (w *worker) failed(err error) {
	if w.ctx.Err() != nil {
		return
	}
	ra := w.s.ra
	ra.mu.Lock()
	defer ra.mu.Unlock()
	f := w.f
	if errors.Is(err, errRefused) {
		f.c.deauthorize()
		f.heldOff = time.Now().Add(refusedPause)
	}
	if errors.Is(err, errChanged) && f.c.gen == w.gen {
		f.c.purge()
	} else if len(f.workers) <= 1 || errors.Is(err, errRefused) {
		f.broken = true
	}
	f.c.notify()
	node := "none" // a worker whose first job no node could open has none
	if w.node != nil {
		node = w.node.Name
	}
	slog.Warn("stream ended early; the player will re-request", "session", w.play.Key(), "node", node, "err", measure.Redact(err))
}

// start opens the first job, once more with a new ticket if upstream
// refuses the request's.
func (w *worker) start(rng string) (*http.Response, error) {
	resp, err := w.tryStart(rng)
	if err == nil && resp.StatusCode == http.StatusForbidden && w.ctx.Err() == nil && w.renew() {
		resp.Body.Close()
		return w.tryStart(rng)
	}
	return resp, err
}

// renew gives the worker, and its file, a request with a new stream ticket
// (ticket.go), and reports whether it could.
func (w *worker) renew() bool {
	req := w.s.renew(w.req, w.play.Playback)
	if req == nil {
		return false
	}
	w.req = req
	w.s.ra.mu.Lock()
	defer w.s.ra.mu.Unlock()
	if w.f.req != nil {
		w.f.req = req
	}
	return true
}

// tryStart opens the first job on the session's media node, failing over if
// the node cannot connect, or once if upstream refuses it (deny.go).
func (w *worker) tryStart(rng string) (*http.Response, error) {
	n := w.play.Node()
	var tried []*nodes.Node
	var d denials
	key := requestKey(w.req)
	refused := w.s.refused.has(key)
	w.meter.begin()
	for i := range maxAttempts {
		tried = append(tried, n)
		resp, err := w.open(w.ctx, n, rng, "")
		if err == nil {
			if resp.StatusCode == http.StatusForbidden && w.ctx.Err() == nil {
				w.s.forbidden(w.play.Key(), n, resp, "start")
				if d.add(n) || refused || w.revoked(n, key) {
					w.s.refusedOn(&d, key, w.play.Key(), "start")
					return resp, nil // the server refuses the request: the player decides
				}
				if next := w.play.Failover(tried...); next != nil && i+1 < maxAttempts {
					resp.Body.Close()
					n = next
					continue
				}
				return resp, nil // preserve the final denial for the player
			}
			if resp.StatusCode < 400 {
				w.allowed(&d, n, key)
			}
			if n != w.play.Node() {
				w.play.Switched(n, "error")
			}
			w.node = n
			w.setLive(resp.Body.(*attempt))
			return resp, nil
		}
		if w.ctx.Err() != nil {
			return nil, w.ctx.Err()
		}
		if n = w.play.Failover(tried...); n == nil {
			break
		}
	}
	return nil, control.ErrNoNode
}

// allowed notes that n was allowed the request key, and judges the nodes
// refused it.
func (w *worker) allowed(d *denials, n *nodes.Node, key string) {
	w.s.allowed(d, n)
	w.s.refused.forget(key)
	w.s.ra.mu.Lock()
	defer w.s.ra.mu.Unlock()
	w.f.allowedOn[n.ID] = key
}

// revoked reports whether a 403 to the request key on n says the server
// revoked its ticket, and Embolt can ask for another: n was allowed the same
// before.
func (w *worker) revoked(n *nodes.Node, key string) bool {
	w.s.ra.mu.Lock()
	before := w.f.allowedOn[n.ID] == key
	w.s.ra.mu.Unlock()
	return before && w.s.tickets.find(ticketOf(w.req.URL)) != nil
}

// forbidden logs a final 403: the node, which may be what is refused, the
// host that answered, and what it says, without the signed media URL or the
// player's credentials.
func (s *Server) forbidden(session string, n *nodes.Node, resp *http.Response, phase string) {
	host := ""
	if resp.Request != nil {
		host = resp.Request.URL.Host
	}
	slog.Warn("media request forbidden", "session", session, "node", n.Name, "status", http.StatusForbidden, "phase", phase,
		"host", host, "reason", reason(resp))
}

// unserved logs an upstream error passed on to the player, which only shows
// it as a playback error. A 403 is logged by forbidden, for each node.
func (s *Server) unserved(session string, n *nodes.Node, resp *http.Response, phase string) {
	if resp.StatusCode < 400 || resp.StatusCode == http.StatusForbidden {
		return
	}
	host := ""
	if resp.Request != nil {
		host = resp.Request.URL.Host
	}
	attrs := []any{"session", session, "node", n.Name, "status", resp.StatusCode, "phase", phase, "host", host}
	if after := resp.Header.Get("Retry-After"); after != "" {
		attrs = append(attrs, "retry_after", after)
	}
	slog.Warn("media request not served", append(attrs, "reason", reason(resp))...)
}

// open sends one upstream attempt on n under its own cancellable context.
// An attempt that does not answer within answerAfter is a stall, as one that
// stops delivering is, so a node that cannot connect costs seconds, not the
// transport's timeouts. A redirect-fronted server's 302 is followed on the
// same node, with the player's headers, and the final link is reused for
// later seeks.
func (w *worker) open(ctx context.Context, n *nodes.Node, rng, ifRange string) (*http.Response, error) {
	actx, cancel := context.WithCancelCause(ctx)
	watchdog := time.AfterFunc(answerAfter, func() { cancel(errStall) })
	req := w.req.Clone(actx)
	setOrDel(req.Header, "Range", rng)
	setOrDel(req.Header, "If-Range", ifRange)

	t0 := time.Now()
	resp, via, err := w.s.fetch(w.play.Playback, n, req)
	watchdog.Stop()
	if err == nil && actx.Err() != nil { // it answered as time ran out, or as the file closed
		resp.Body.Close()
	}
	if err != nil || actx.Err() != nil {
		err = causeOf(actx, err)
		w.s.observe(ctx, n, resp, err)
		cancel(err)
		if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
			w.play.Tried(n, 0)
			slog.Warn("media attempt failed", "session", w.play.Key(), "node", n.Name, "phase", "answer",
				"err", measure.Redact(err), "link", via, "took_s", round1(time.Since(t0).Seconds()))
		}
		return nil, err
	}
	w.s.observe(ctx, n, resp, nil)
	resp.Body = &attempt{ReadCloser: resp.Body, ctx: actx, cancel: cancel, node: n, via: via, opened: time.Now()}
	return resp, nil
}

// fetch sends play's req through n, through n's cached redirect link when it
// has one, and says how it reached the file: "direct" from the server
// itself, "cached" through a link resolved earlier, or "resolved" through a
// redirect followed now.
func (s *Server) fetch(play *control.Playback, n *nodes.Node, req *http.Request) (*http.Response, string, error) {
	req = reaching(play, n, req)
	if s.cfg.Load().Upstream.Redirect == "pass" {
		resp, err := n.Media().RoundTrip(req)
		return resp, "direct", err
	}
	raw := req.URL.String()
	if lk, ok := s.links.get(n, raw); ok {
		cdn := req.Clone(req.Context())
		cdn.URL, cdn.Host = lk.u, ""
		resp, err := n.Media().RoundTrip(cdn)
		if err != nil || resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusGone {
			return resp, "cached", err
		}
		resp.Body.Close() // the signed link expired: resolve it again
		s.links.forget(n, raw, fmt.Sprintf("refused with %d", resp.StatusCode))
	}
	client := &http.Client{Transport: n.Media()}
	resp, err := retry5xx(req.Context(), func() (*http.Response, error) { return client.Do(req) })
	if err == nil && resp.Request.URL.Host != req.URL.Host {
		s.links.put(n, raw, resp.Request.URL)
		return resp, "resolved", nil
	}
	return resp, "direct", err
}

// warm keeps a spare connection to where play's node reads the file, so a
// seek's first request skips the connection's setup: it asks for one byte,
// which leaves the connection idle in the node's pool.
func (s *Server) warm(ctx context.Context, play *control.Playback, tmpl *http.Request) {
	ctx, cancel := context.WithTimeout(ctx, answerAfter)
	defer cancel()
	req := tmpl.Clone(ctx)
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Del("If-Range")
	resp, _, err := s.fetch(play, play.Node(), req)
	if err != nil {
		return
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, chunkSize))
	resp.Body.Close()
}

// pump reads one upstream attempt into the store while the worker's head
// has room, until its job ends: at the stretch's end, or at a byte held
// already. Its watchdog fails the attempt when no byte arrives for 4 s while
// it has room.
func (w *worker) pump(a *attempt) error {
	watchdog := time.AfterFunc(stallAfter, func() { a.cancel(errStall) })
	defer watchdog.Stop()
	buf := chunks.Get().(*[chunkSize]byte)
	defer chunks.Put(buf)
	ra, f := w.s.ra, w.f
	c := f.c
	for {
		ra.mu.Lock()
		if w.done() {
			ra.mu.Unlock()
			return nil
		}
		if !w.room() {
			watchdog.Stop()
			t0 := time.Now()
			err := w.awaitRoom(a)
			a.paused, a.resumed = a.paused+time.Since(t0), time.Now()
			if err != nil {
				ra.mu.Unlock()
				return err
			}
			if w.done() {
				ra.mu.Unlock()
				return nil
			}
		}
		size := min(chunkSize, w.end-w.off, w.last+1-w.off, blockSize-w.off%blockSize)
		ra.mu.Unlock()

		watchdog.Reset(stallAfter)
		t0 := time.Now()
		n, err := io.ReadFull(a, buf[:size])
		a.got += int64(n)
		if s, ok := w.meter.read(n, time.Since(t0)); ok {
			w.s.stats.Record(w.node, s)
		}
		if n > 0 {
			ra.mu.Lock()
			to := w.off
			if c.gen == w.gen {
				to = c.store(w.off, buf[:n])
			}
			held := to == w.off+int64(n)
			w.off = to
			f.fetched += int64(n)
			ra.mu.Unlock()
			if !held {
				return nil // a write was refused: the job ends here
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			if w.off > w.last {
				return nil
			}
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return a.cause(err)
		}
	}
}

// skipThrough is the longest stretch of held bytes a worker reads through
// and drops, rather than ending its job: shorter than what a reopen costs.
const skipThrough = 2 << 20

// done reports whether the worker's job ends at its position: the file
// changed, the job is read, the bytes ahead are held for more than
// skipThrough, or the next gap is an explore test's to fill, as nextJob
// sees it. Requires ra.mu.
func (w *worker) done() bool {
	c, f := w.f.c, w.f
	if c.gen != w.gen || w.off >= w.end || w.off > w.last {
		return true
	}
	gap := w.off
	if c.present(w.off) {
		if gap = c.run(w.off, w.end); gap >= w.end || gap-w.off > skipThrough {
			return true
		}
	}
	t := f.probe
	return t != nil && t.at <= gap && gap <= t.end && w.h != nil && !w.h.short()
}

// room reports whether the worker may read on: its head is being played and
// holds less than its target; no other region is starved, unless its own
// is; and memory allows, which never starves a region below minAhead.
// Requires ra.mu.
func (w *worker) room() bool {
	h, f := w.h, w.f
	now := time.Now()
	if h == nil || !h.playing(now) {
		return false
	}
	ahead := w.off - h.reach
	if target := h.target(); ahead >= target {
		// A worker at the window's end does not make it full: while the file
		// stripes, another may still be far behind, at a gap the player
		// reaches first.
		if main, _ := f.lead(now); main == h && h.ahead() >= target {
			f.filled = true
		}
		return false
	}
	if ahead < minAhead {
		return true
	}
	for _, o := range f.heads {
		if o != h && o.playing(now) && !o.fetched() && o.ahead() < min(minAhead, o.target()) {
			return false // a seek: the new region first
		}
	}
	if !f.ra.evict() {
		f.limited = true
		return false
	}
	return true
}

// awaitRoom waits until the worker has room, its job ended, or the file
// changed. When it stays without room for 30 s its players have paused or
// left: the attempt closes, and the job ends; a worker starts again once
// there is need. A redirect ends the wait at once. Requires ra.mu.
func (w *worker) awaitRoom(a *attempt) error {
	c := w.f.c
	w.meter.paused()
	idle := time.NewTimer(pauseLimit)
	defer idle.Stop()
	for !w.room() && c.gen == w.gen && w.off < w.end && !c.present(w.off) {
		switch c.waitOr(a.ctx, idle.C) {
		case cancelled:
			return context.Cause(a.ctx)
		case alarmed:
			a.cancel(errPaused)
			return errPaused
		}
	}
	return nil
}

// ahead is the read-ahead of the worker's head.
func (w *worker) ahead() time.Duration {
	w.s.ra.mu.Lock()
	defer w.s.ra.mu.Unlock()
	h, f := w.h, w.f
	if h == nil || f.bitrate <= 0 {
		return 0
	}
	return time.Duration(float64(h.ahead()) * 8 / (f.bitrate * 1e6) * float64(time.Second))
}

// reopen opens the rest of the worker's job, once more with a new ticket if
// upstream refuses the request's.
func (w *worker) reopen(cause error) (*http.Response, error) {
	resp, err := w.tryReopen(cause)
	if (errors.Is(err, errRefused) || errors.Is(err, errDenied)) && w.ctx.Err() == nil && w.renew() {
		resp, err = w.tryReopen(nil)
	}
	if err == nil {
		w.s.ra.mu.Lock()
		w.f.broken = false // readers at a gap may wait again
		w.s.ra.mu.Unlock()
	}
	return resp, err
}

// tryReopen opens the rest of the worker's job: for a new job, or after a
// stall or error, on the session's media node; after a controller's switch,
// on its choice. When the session's node fails the worker, it reconnects
// through it once, unless it keeps failing, since a dead connection says
// little of its node and another node costs the session an exit IP; then it
// tries others, best first. With the read-ahead under control.RiskAhead it
// asks two at once, and keeps whichever answers first. Until the new attempt
// is past its ramp, the node is not judged on what the worker delivers. A
// final 403 tries another node too, unless the ticket was revoked. The nodes
// tried are at most maxAttempts. Other HTTP errors end the worker. If-Range
// guards against a file that changed: a 200 instead of 206.
func (w *worker) tryReopen(cause error) (*http.Response, error) {
	ra := w.s.ra
	ra.mu.Lock()
	off, end, c := w.off, w.end, w.f.c
	total, validator := c.total, c.validator
	ra.mu.Unlock()
	rng := fmt.Sprintf("bytes=%d-", off)
	if end < total {
		rng += strconv.FormatInt(end-1, 10)
	}
	ctx := w.ctx
	var n *nodes.Node
	var tried []*nodes.Node
	var d denials
	key := requestKey(w.req)
	refused := w.s.refused.has(key)
	lastErr := error(control.ErrNoNode)
	reason := ""
	race := true // once
	home, faulted := w.play.Node(), false
	// next is the node to try once n failed the worker.
	next := func(n *nodes.Node) *nodes.Node {
		if n == home && !faulted {
			if faulted = true; w.play.Fault(n) {
				return n
			}
		}
		return w.play.Failover(tried...)
	}
	var sw switchTo
	switch {
	case cause == nil:
		n = home
		if n != w.node {
			w.meter.begin()
		} else {
			w.meter.restart() // the same node, a new stretch: its setup is the node's own
		}
	case errors.As(cause, &sw):
		n, reason = sw.n, sw.Error()
		w.meter.begin()
	default:
		w.meter.begin()
		reason = "error"
		if errors.Is(cause, errStall) {
			reason = "stall"
		}
		w.s.stats.Record(w.node, measure.Sample{Kind: measure.KindPassive, Err: measure.Redact(cause)})
		w.logFailed(cause)
		w.s.links.forget(w.node, w.req.URL.String(), measure.Redact(cause)) // a link that stalled may be revoked: resolve it afresh
		if n = home; n == w.node {
			tried = append(tried, n)
			faulted = !w.delivered() // nothing on it: not a connection lost, but a node that carries no video
			if faulted {
				w.play.Tried(n, 0)
			}
			n = next(n)
		} // else another worker of the session moved it already: follow
	}
	for attempts := 0; attempts < maxAttempts && n != nil; {
		ns := []*nodes.Node{n}
		if race && len(tried) > 0 && w.ahead() < control.RiskAhead {
			if alt := w.play.Failover(append(tried, n)...); alt != nil {
				ns = append(ns, alt)
			}
			race = false
		}
		for _, n := range ns {
			if !slices.Contains(tried, n) {
				tried = append(tried, n)
				attempts++
			}
		}
		got, resp, refusing, err := w.first(ctx, ns, rng, validator, off, total)
		for _, n := range refusing {
			d.add(n)
		}
		switch {
		case err != nil:
			lastErr = err
		case resp.StatusCode == http.StatusForbidden:
			lastErr = fmt.Errorf("upstream answered %s", resp.Status)
			if ctx.Err() != nil {
				resp.Body.Close()
				return nil, ctx.Err()
			}
			w.s.forbidden(w.play.Key(), got, resp, "resume")
			resp.Body.Close()
			if d.add(got) || refused || w.revoked(got, key) {
				w.s.refusedOn(&d, key, w.play.Key(), "resume")
				return nil, errRefused
			}
			reason, faulted, race = "error", true, false // not the connection's fault
		case resp.StatusCode == http.StatusPartialContent && w.sameFile(resp, off, total, validator):
			w.allowed(&d, got, key)
			w.node = got
			if got != w.play.Node() {
				w.play.Switched(got, cmp.Or(reason, "error"))
			} else if faulted {
				slog.Info("reconnected", "session", w.play.Key(), "node", got.Name, "reason", reason, "ahead_s", round1(w.ahead().Seconds()))
			}
			w.setLive(resp.Body.(*attempt))
			return resp, nil
		case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent:
			resp.Body.Close()
			return nil, errChanged
		default: // the server's fault, not the node's
			resp.Body.Close()
			return nil, fmt.Errorf("upstream answered %s", resp.Status)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		reason = cmp.Or(reason, "error")
		n = next(n)
	}
	if len(d.nodes) > 0 {
		return nil, errDenied
	}
	return nil, lastErr
}

// first opens rng on every node of ns at once and returns the first answer
// that resumes the file, closing the others; else the most telling failure:
// another version, a denial, another answer, a transport error. refusing
// are the other nodes that answered 403; one answering after the winner is
// denied at once, since the winner was allowed the same request.
func (w *worker) first(ctx context.Context, ns []*nodes.Node, rng, validator string, off, total int64) (got *nodes.Node, resp *http.Response, refusing []*nodes.Node, err error) {
	type opened struct {
		n    *nodes.Node
		resp *http.Response
		err  error
	}
	ch := make(chan opened, len(ns))
	for _, n := range ns {
		go func() {
			resp, err := w.open(ctx, n, rng, validator)
			if err == nil && len(ns) > 1 && resp.StatusCode == http.StatusPartialContent {
				if err = resp.Body.(*attempt).begin(); err != nil { // it answers, but carries no video
					resp.Body.Close()
					if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
						w.s.stats.Record(n, measure.Sample{Kind: measure.KindPassive, Err: measure.Redact(err)})
						w.play.Tried(n, 0)
						slog.Warn("media attempt failed", "session", w.play.Key(), "node", n.Name, "phase", "first byte", "err", measure.Redact(err))
					}
				}
			}
			ch <- opened{n, resp, err}
		}()
	}
	var fails []opened
	for i := range ns {
		o := <-ch
		if o.err == nil && o.resp.StatusCode == http.StatusPartialContent && w.sameFile(o.resp, off, total, validator) {
			go func() { // the losers
				for range len(ns) - i - 1 {
					if l := <-ch; l.err == nil {
						if l.resp.StatusCode == http.StatusForbidden && ctx.Err() == nil {
							w.s.deny(l.n)
						}
						l.resp.Body.Close()
					}
				}
			}()
			for _, f := range fails {
				if f.err == nil {
					if f.resp.StatusCode == http.StatusForbidden {
						refusing = append(refusing, f.n)
					}
					f.resp.Body.Close()
				}
			}
			if len(ns) > 1 {
				names := make([]string, len(ns))
				for i, n := range ns {
					names[i] = n.Name
				}
				slog.Info("raced", "session", w.play.Key(), "nodes", strings.Join(names, ", "), "won", o.n.Name)
			}
			return o.n, o.resp, refusing, nil
		}
		fails = append(fails, o)
	}
	rank := func(o opened) int {
		switch {
		case o.err != nil:
			return 0
		case o.resp.StatusCode == http.StatusOK || o.resp.StatusCode == http.StatusPartialContent:
			return 3
		case o.resp.StatusCode == http.StatusForbidden:
			return 2
		}
		return 1
	}
	best := slices.MaxFunc(fails, func(a, b opened) int { return cmp.Compare(rank(a), rank(b)) })
	for _, f := range fails {
		if f.err == nil && f.resp != best.resp {
			if f.resp.StatusCode == http.StatusForbidden {
				refusing = append(refusing, f.n)
			}
			f.resp.Body.Close()
		}
	}
	return best.n, best.resp, refusing, best.err
}

// parseRange reads an answer's version, size and range, and returns its
// first byte, or -1.
func (w *worker) parseRange(resp *http.Response) int64 {
	w.validator = validatorOf(resp)
	if first, last, total, ok := contentRange(resp.Header.Get("Content-Range")); ok {
		w.last, w.total = last, total
		return first
	} else if resp.ContentLength >= 0 {
		w.last, w.total = resp.ContentLength-1, resp.ContentLength
		return 0
	}
	return -1
}

// validatorOf names an answer's version: its strong ETag, or its
// Last-Modified date.
func validatorOf(resp *http.Response) string {
	v := resp.Header.Get("ETag")
	if v == "" || strings.HasPrefix(v, "W/") {
		v = resp.Header.Get("Last-Modified")
	}
	return v
}

// sameFile reports whether resp resumes the version held from off: a server
// that ignores If-Range is caught by the version it names.
func (w *worker) sameFile(resp *http.Response, off, total int64, validator string) bool {
	first, last, size, ok := contentRange(resp.Header.Get("Content-Range"))
	if !ok || first != off || total >= 0 && size != total {
		return false
	}
	if v := validatorOf(resp); validator != "" && v != "" && v != validator {
		return false
	}
	w.last = last
	return true
}

// contentRange parses "bytes first-last/total"; total is -1 for "*".
func contentRange(v string) (first, last, total int64, ok bool) {
	rng, size, found := strings.Cut(strings.TrimPrefix(v, "bytes "), "/")
	a, b, found2 := strings.Cut(rng, "-")
	if !found || !found2 {
		return 0, 0, 0, false
	}
	first, err1 := strconv.ParseInt(a, 10, 64)
	last, err2 := strconv.ParseInt(b, 10, 64)
	total, err3 := strconv.ParseInt(size, 10, 64)
	if size == "*" {
		total, err3 = -1, nil
	}
	return first, last, total, err1 == nil && err2 == nil && err3 == nil
}

// attempt is one upstream response body under its own cancellable context.
type attempt struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc

	// For the log when it fails; touched only by the worker that reads it.
	node    *nodes.Node
	via     string        // how it reached the file: direct, cached or resolved
	opened  time.Time     // when it answered
	got     int64         // bytes read
	paused  time.Duration // waiting for room, in all
	resumed time.Time     // when it last came back from a wait
}

// delivered reports whether the worker's live attempt read anything.
func (w *worker) delivered() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.live != nil && w.live.got > 0
}

// logFailed says how the worker's live attempt ended, when cause failed it
// mid-transfer: the node, the error, what it delivered first, whether it
// went through a cached link, and whether it had just come back from a
// pause, which a remote end may have closed meanwhile.
func (w *worker) logFailed(cause error) {
	w.mu.Lock()
	a := w.live
	w.mu.Unlock()
	if a == nil || a.node == nil {
		return
	}
	attrs := []any{"session", w.play.Key(), "node", a.node.Name, "phase", "transfer", "err", measure.Redact(cause),
		"link", a.via, "mb", round1(float64(a.got) / (1 << 20)), "age_s", round1(time.Since(a.opened).Seconds())}
	if a.paused > 0 {
		attrs = append(attrs, "paused_s", round1(a.paused.Seconds()), "since_pause_s", round1(time.Since(a.resumed).Seconds()))
	}
	slog.Warn("media attempt failed", attrs...)
}

// begin waits for the attempt's first byte, and leaves it to be read.
func (a *attempt) begin() error {
	watchdog := time.AfterFunc(stallAfter, func() { a.cancel(errStall) })
	defer watchdog.Stop()
	b := make([]byte, 1)
	if _, err := io.ReadFull(a.ReadCloser, b); err != nil {
		return a.cause(err)
	}
	a.ReadCloser = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(b), a.ReadCloser), a.ReadCloser}
	return nil
}

func (a *attempt) Close() error {
	err := a.ReadCloser.Close()
	a.cancel(nil)
	return err
}

// cause prefers why the attempt was cancelled (stall, switch, pause) over
// the read error that the cancellation produced.
func (a *attempt) cause(err error) error {
	if a.ctx.Err() != nil {
		return context.Cause(a.ctx)
	}
	return err
}

func relay(w http.ResponseWriter, resp *http.Response) {
	defer resp.Body.Close()
	writeHeader(w, resp)
	io.Copy(w, resp.Body)
}

// writeHeader sends resp's status and end-to-end headers.
func writeHeader(w http.ResponseWriter, resp *http.Response) {
	maps.Copy(w.Header(), resp.Header)
	stripHopByHop(w.Header())
	w.WriteHeader(resp.StatusCode)
}

var hopByHop = []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func stripHopByHop(h http.Header) {
	for _, f := range h.Values("Connection") {
		for _, k := range strings.Split(f, ",") {
			h.Del(strings.TrimSpace(k))
		}
	}
	for _, k := range hopByHop {
		h.Del(k)
	}
}

func setOrDel(h http.Header, k, v string) {
	if v == "" {
		h.Del(k)
	} else {
		h.Set(k, v)
	}
}
