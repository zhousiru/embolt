package control

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
)

// exitSession plays on a, which the server saw, with a limit of 4 exit IPs.
// a and b share one, and c to h each have their own.
func exitSession(t *testing.T, rates map[string][]float64) (*Controller, *Stream, map[string]*nodes.Node) {
	t.Helper()
	c, n := testControllerNodes(t, rates, `
  - {name: a, type: direct}
  - {name: b, type: direct, udp: true}
  - {name: c, type: direct, tfo: true}
  - {name: d, type: direct, mptcp: true}
  - {name: e, type: direct, udp: true, tfo: true}
  - {name: f, type: direct, udp: true, mptcp: true}
  - {name: g, type: direct, tfo: true, mptcp: true}
  - {name: h, type: direct, udp: true, tfo: true, mptcp: true}`)
	for name, ip := range map[string]string{"a": "1", "b": "1", "c": "3", "d": "4", "e": "5", "f": "6", "g": "7", "h": "8"} {
		c.exits[n[name].ID] = exit{ip: ip}
		c.stats.Healthy(n[name])
	}
	s, _ := c.Play("tv/1", 10)
	if s.Node() != n["a"] {
		t.Fatalf("media node %v, want a", s.Node())
	}
	s.Reached(n["a"])
	return c, s, n
}

// allowed names the nodes p may move to.
func allowed(c *Controller, s *Stream) string {
	out := map[string]bool{}
	for _, o := range c.options(s.Playback, other(s.node)) {
		out[o.n.Name] = true
	}
	names := ""
	for _, x := range "abcdefgh" {
		if out[string(x)] {
			names += string(x)
		}
	}
	return names
}

// TestExitIPsPerWindow: a session reads through at most media.exit_ips exit
// IPs in any window, then only through the nodes behind those; one it has
// not used for window makes room for another.
func TestExitIPsPerWindow(t *testing.T) {
	c, s, n := exitSession(t, map[string][]float64{"a": {100}})
	record(c.stats, n["h"], 0, 900)
	if got := allowed(c, s); got != "bcdefgh" {
		t.Errorf("1 of 4 used: may use %q, want every other node", got)
	}
	s.Reached(n["b"]) // a's exit IP: no more used
	s.Reached(n["c"])
	s.Reached(n["d"])
	if got := allowed(c, s); got != "bcdefgh" {
		t.Errorf("3 of 4 used: may use %q, want every other node", got)
	}
	if got := s.Failover(n["e"]); got == nil || c.exitOf(got.ID) > "5" {
		t.Errorf("3 of 4 used, e under way: Failover = %v, want one behind those", got)
	}
	s.Reached(n["e"])
	if got := allowed(c, s); got != "bcde" {
		t.Errorf("4 of 4 used: may use %q, want bcde, behind them", got)
	}
	if got := c.Session("tv/1").Session.ExitIPs; got != 4 {
		t.Errorf("the pane shows %d exit IPs, want 4", got)
	}
	// Whoever asks, and however low the read-ahead is.
	s.ahead = 0
	if got := s.Failover(n["b"], n["c"], n["d"], n["e"]); got != nil {
		t.Errorf("every node behind them tried, but not down: Failover = %v, want none", got)
	}
	for range 3 {
		step(s, behind(40))
	}
	for range 4 {
		if got := s.Explore(); got != nil {
			if c.exitOf(got.ID) > "5" {
				t.Errorf("explored %v, past the limit", got)
			}
			s.Probed()
		}
	}
	s.reached[n["c"].ID] = time.Now().Add(-window)
	if got := allowed(c, s); got != "bcdefgh" {
		t.Errorf("c not used for window: may use %q, want every other node", got)
	}
	if got := s.Failover(); got != n["h"] {
		t.Errorf("Failover = %v, want h, the fastest", got)
	}
}

// TestTheLimitLeavesAWayOut: a session whose limit is used up may use one
// more exit IP once every node behind those it used is down, not while one
// of them is only slow.
func TestTheLimitLeavesAWayOut(t *testing.T) {
	c, s, n := exitSession(t, map[string][]float64{"a": {100}})
	record(c.stats, n["h"], 0, 900)
	for _, name := range []string{"c", "d", "e"} {
		s.Reached(n[name])
	}
	down := func(names ...string) {
		for _, name := range names {
			c.stats.Record(n[name], measure.Sample{Kind: measure.KindPassive, Err: "timeout"})
		}
	}
	down("a", "b", "c", "d")
	if got := s.Failover(); got != n["e"] {
		t.Errorf("e still works: Failover = %v, want e", got)
	}
	down("e")
	if got := s.Failover(); got != n["h"] {
		t.Fatalf("every node it used is down: Failover = %v, want h", got)
	}
	s.Reached(n["h"])
	s.Switched(n["h"], "error")
	if got := allowed(c, s); got != "abcde" {
		t.Errorf("h works: may use %q, want abcde, no sixth exit IP", got)
	}
}

// TestTheMediaNodeStaysInTheWindow: the exit IP a session plays through
// counts for as long as bytes arrive, and for window after it leaves.
func TestTheMediaNodeStaysInTheWindow(t *testing.T) {
	c, s, n := exitSession(t, map[string][]float64{"a": {100}})
	old := func() { s.reached[n["a"].ID] = time.Now().Add(-2 * window) }
	old()
	step(s, Observation{ReadAhead: CalmAhead, Fetched: 10, Flowing: true})
	if got := len(c.used(s.Playback)); got != 1 {
		t.Errorf("while a delivers: %d exit IPs used, want 1", got)
	}
	old()
	s.Reached(n["c"])
	s.Switched(n["c"], "stall")
	if got := len(c.used(s.Playback)); got != 2 {
		t.Errorf("after a move: %d exit IPs used, want 2", got)
	}
}

func TestNoLimitOnExitIPs(t *testing.T) {
	c, s, n := exitSession(t, map[string][]float64{"a": {100}})
	c.cfg.Load().Media.ExitIPs = 0
	for _, m := range n {
		s.Reached(m)
	}
	delete(s.reached, n["h"].ID)
	if got := allowed(c, s); got != "bcdefgh" {
		t.Errorf("may use %q, want every other node", got)
	}
}

// TestResumeKeepsTheWindow: playing the same item again starts on a node
// the server saw it through within window, though another is faster; unless
// none of those works.
func TestResumeKeepsTheWindow(t *testing.T) {
	c, s, n := exitSession(t, map[string][]float64{"a": {100}, "c": {80}})
	for _, name := range []string{"c", "d", "e"} {
		s.Reached(n[name])
	}
	record(c.stats, n["h"], 0, 900, 900, 900)
	end := func(s *Stream) {
		s.Release()
		s.idle = time.Now().Add(-playLinger - time.Second)
		c.expire()
	}
	end(s)
	c.primary = n["h"]
	s, _ = c.Play("tv/1", 10)
	if s.Node() == n["h"] || len(c.used(s.Playback)) != 4 {
		t.Errorf("played again on %v with %d exit IPs used, want one of its 4", s.Node(), len(c.used(s.Playback)))
	}
	if o, _ := c.Play("tv/2", 10); o.Node() != n["h"] {
		t.Errorf("another item on %v, want h, the primary", o.Node())
	}
	end(s)
	for _, m := range n {
		if m != n["h"] {
			c.stats.Record(m, measure.Sample{Kind: measure.KindPassive, HTTPStatus: 403, Err: "denied"})
		}
	}
	s, err := c.Play("tv/1", 10)
	if err != nil || s.Node() != n["h"] {
		t.Fatalf("with every node it had down: %v, want h", err)
	}
	for id := range s.reached {
		s.reached[id] = time.Now().Add(-window)
	}
	end(s)
	if len(c.past) != 0 {
		t.Errorf("%d ended sessions remembered past window", len(c.past))
	}
}

// TestFindExits: a node's exit is looked up once it answered a ping, and
// kept: a lookup that fails is tried again, and leaves what was known.
func TestFindExits(t *testing.T) {
	c, n := testController(t, nil)
	c.stats.Healthy(n["a"])
	c.stats.Healthy(n["b"])
	var asked atomic.Int32
	down := n["b"]
	c.lookup = func(_ context.Context, m *nodes.Node) (string, error) {
		asked.Add(1)
		if m == down {
			return "", errors.New("timeout")
		}
		return "1", nil
	}
	c.findExits(t.Context())
	if asked.Load() != 2 || c.exitOf(n["a"].ID) != "1" || c.exitOf(n["b"].ID) != n["b"].ID {
		t.Fatalf("%d lookups, a at %q, b at %q; want 2, a at 1 and b an exit of its own", asked.Load(), c.exitOf(n["a"].ID), c.exitOf(n["b"].ID))
	}
	down = nil
	c.findExits(t.Context())
	if asked.Load() != 3 || c.exitOf(n["b"].ID) != "1" {
		t.Fatalf("%d lookups in all, b at %q; want 3, only b again, at 1", asked.Load(), c.exitOf(n["b"].ID))
	}
	c.exits[n["a"].ID] = exit{"1", time.Now().Add(-exitTTL - time.Second)}
	down = n["a"]
	c.findExits(t.Context())
	if asked.Load() != 4 || c.exitOf(n["a"].ID) != "1" {
		t.Errorf("%d lookups in all, a at %q; want 4, a's failed and its last kept", asked.Load(), c.exitOf(n["a"].ID))
	}
	c.cfg.Load().Media.ExitIPs = 0
	c.findExits(t.Context())
	if asked.Load() != 4 {
		t.Error("looked up exits without a limit on them")
	}
}

// TestFaults: a session gives up on a node at its third failure in window;
// connections lost together are one failure.
func TestFaults(t *testing.T) {
	_, s, n := exitSession(t, map[string][]float64{"a": {100}})
	a := n["a"]
	past := func(ages ...time.Duration) {
		s.faults[a.ID] = nil
		for _, age := range ages {
			s.faults[a.ID] = append(s.faults[a.ID], time.Now().Add(-age))
		}
	}
	for range maxFaults {
		if !s.Fault(a) {
			t.Error("connections lost together: want another try")
		}
	}
	if past(window+time.Second, time.Minute); !s.Fault(a) {
		t.Error("two failures within window: want another try")
	}
	if past(2*time.Minute, time.Minute); s.Fault(a) {
		t.Error("the third failure within window: want another node")
	}
}
