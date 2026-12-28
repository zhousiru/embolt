package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/zhousiru/embolt/internal/control"
	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
)

// A test reads a stretch of a file through an explored node, beside the
// main read's workers, which keep reading on the media node: the bytes just
// past its read-ahead window, up to control.ProbeBytes for up to
// control.ProbeTime. What it reads joins the store when the answer names the
// version held, and is read-ahead for later; a node that fails it costs the
// session nothing.

var errUnserved = errors.New("not served") // the node answered, but not with the stretch

// test is one speed test of a file's stretch.
type test struct {
	s         *Server
	play      *control.Playback
	req       *http.Request // the file's outbound template
	from, end int64         // first and last byte
	f         *file
	c         *content // where its bytes go, if c is still at gen
	gen       int
	at        int64  // the next byte it stores, while it is f's probe
	via       string // how it reached the file, for the log
	validator string
	total     int64
}

// testable reports whether a test can run: the file has had an answer, which
// says how long it is and how to ask for it. It requires ra.mu.
func (f *file) testable() bool { return f.c.known() && f.req != nil }

// test plans a test of the stretch past main's window, or of the file's
// last bytes when the window reaches its end; nil if the file has no answer
// yet. It requires ra.mu.
func (f *file) test(main *head) *test {
	c := f.c
	if !f.testable() {
		return nil
	}
	from := max(0, min(main.reach+f.window, c.total-control.ProbeBytes))
	from -= from % blockSize
	t := &test{s: f.s, f: f, req: f.req, from: from, at: from, end: min(from+control.ProbeBytes, c.total) - 1,
		c: c, gen: c.gen, validator: c.validator, total: c.total}
	if f.probe == nil {
		// Workers leave the stretch to the test while it reads, rather than
		// racing it block by block; then they fetch what it left.
		f.probe = t
	}
	return t
}

// leave hands the test's stretch back to the workers.
func (t *test) leave() {
	if t.f == nil {
		return
	}
	ra := t.s.ra
	ra.mu.Lock()
	defer ra.mu.Unlock()
	if t.f.probe == t {
		t.f.probe = nil
		t.f.schedule()
	}
}

// run reads the test through n and records what it says of n: its rate, or
// a failure, which never counts against the session's media node.
func (t *test) run(ctx context.Context, play *control.Stream, n *nodes.Node) {
	defer t.leave()
	t.play = play.Playback
	m := meter{kind: measure.KindExplore, warm: rampTime}
	got, err := t.read(ctx, n, &m)
	if smp, ok := m.end(); ok {
		t.s.stats.Record(n, smp)
	}
	mbps := 0.0
	if m.totalDur > 0 {
		mbps = math.Round(float64(m.total)*8/m.totalDur.Seconds()/1e5) / 10
	}
	switch {
	case err == nil:
		play.Tried(n, mbps)
	case !errors.Is(err, errUnserved) && !errors.Is(err, context.Canceled):
		t.s.stats.Record(n, measure.Sample{Kind: measure.KindExplore, Err: measure.Redact(err)})
		play.Tried(n, 0)
	}
	play.Probed()
	errMsg := ""
	if err != nil {
		errMsg = measure.Redact(err)
	}
	st := t.s.stats.State(n)
	slog.Info("explored", "session", play.Key(), "node", n.Name, "mb", got>>20, "mbps", mbps,
		"node_mbps", math.Round(st.Rate.Value*10)/10, "link", t.via, "err", errMsg)
}

// read fetches the stretch until it is done, its time is up, or the node
// fails as a feed does: no answer within answerAfter, or no byte for
// stallAfter. It returns the bytes read.
func (t *test) read(ctx context.Context, n *nodes.Node, m *meter) (int64, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watchdog := time.AfterFunc(answerAfter, func() { cancel(errStall) })
	defer watchdog.Stop()
	req := t.req.Clone(ctx)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", t.from, t.end))
	req.Header.Del("If-Range")
	resp, via, err := t.s.fetch(t.play, n, req)
	t.via = via
	if err != nil {
		err = causeOf(ctx, err)
		t.s.links.forget(n, req.URL.String(), measure.Redact(err))
		return 0, err
	}
	t.s.observe(ctx, n, resp, nil)
	defer resp.Body.Close()
	if first, _, _, ok := contentRange(resp.Header.Get("Content-Range")); resp.StatusCode != http.StatusPartialContent ||
		!ok || first != t.from {
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			t.s.ctrl.Refused()
		}
		return 0, errUnserved
	}
	ra := t.s.ra
	keep := validatorOf(resp) == t.validator && contentTotal(resp) == t.total
	if !keep {
		t.leave()
	}
	buf := chunks.Get().(*[chunkSize]byte)
	defer chunks.Put(buf)
	var got int64
	until := time.Now().Add(control.ProbeTime)
	for t.from+got <= t.end && time.Now().Before(until) {
		watchdog.Reset(stallAfter)
		t0 := time.Now()
		k, err := io.ReadFull(resp.Body, buf[:min(chunkSize, t.end+1-t.from-got)])
		if smp, ok := m.read(k, time.Since(t0)); ok {
			t.s.stats.Record(n, smp)
		}
		if keep && k > 0 {
			ra.mu.Lock()
			if t.c.gen == t.gen {
				t.c.store(t.from+got, buf[:k])
			}
			t.at = t.from + got + int64(k)
			ra.mu.Unlock()
		}
		got += int64(k)
		exploreBytes.Add(float64(k))
		if err != nil {
			return got, causeOf(ctx, err)
		}
	}
	return got, nil
}

// contentTotal is the full size an answer's Content-Range names, or -1.
func contentTotal(resp *http.Response) int64 {
	if _, _, total, ok := contentRange(resp.Header.Get("Content-Range")); ok {
		return total
	}
	return -1
}

// causeOf prefers why ctx was cancelled (a stall, the file closing) over the
// error the cancellation produced.
func causeOf(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}
