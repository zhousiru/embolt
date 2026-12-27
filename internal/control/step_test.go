package control

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zhousiru/embolt/internal/config"
	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
)

// testController has three direct nodes, a, b and c, with the given rate
// samples from 10 minutes ago.
func testController(t *testing.T, rates map[string][]float64) (*Controller, map[string]*nodes.Node) {
	t.Helper()
	return testControllerNodes(t, rates, `
  - {name: a, type: direct, udp: false}
  - {name: b, type: direct, udp: true}
  - {name: c, type: direct, mptcp: true}`)
}

func testControllerNodes(t *testing.T, rates map[string][]float64, proxies string) (*Controller, map[string]*nodes.Node) {
	t.Helper()
	cfg, err := config.Parse([]byte(`
upstream: {url: "http://127.0.0.1:1"}
proxies:` + proxies + `
data_dir: ` + t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	store := config.Static(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	pool := nodes.NewPool(store)
	go pool.Run(ctx)
	<-pool.Updated()
	stats := measure.NewStats()
	byName := map[string]*nodes.Node{}
	for _, n := range pool.All() {
		byName[n.Name] = n
		record(stats, n, 10*time.Minute, rates[n.Name]...)
	}
	if want := strings.Count(proxies, "name:"); len(byName) != want {
		t.Fatalf("nodes %v, want %d", byName, want)
	}
	c := New(store, pool, stats)
	c.lookup = func(context.Context, *nodes.Node) (string, error) {
		return "", errors.New("no lookups in tests")
	}
	return c, byName
}

// record records rate samples on n, one per window, the last taken age ago.
func record(stats *measure.Stats, n *nodes.Node, age time.Duration, mbps ...float64) {
	last := time.Now().Add(-age)
	for i, r := range mbps {
		at := last.Add(-time.Duration(len(mbps)-1-i) * measure.Window)
		stats.Record(n, measure.Sample{Kind: measure.KindPassive, Bytes: int64(r * 1e6 / 8 * 2), Dur: measure.Window, Time: at})
	}
}

// step runs s's step as if stepGap passed since the last, so a deficit
// accrues as it does between real steps.
func step(s *Stream, o Observation) *nodes.Node {
	if !s.stepped.IsZero() {
		s.stepped = s.stepped.Add(-stepGap)
	}
	return s.Step(o)
}

// behind is an observation of a read-ahead of secs seconds on a node
// delivering almost nothing: each step adds most of stepGap to the deficit.
func behind(secs float64) Observation {
	return Observation{ReadAhead: time.Duration(secs * float64(time.Second)), Fetched: 1, Flowing: true}
}

func TestStartsOnTheFastestNode(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {20}, "b": {80}})
	if s, _ := c.Play("tv/1", 10); s.Node() != n["b"] {
		t.Errorf("media node %v, want b, the fastest", s.Node())
	}
}

// TestStartPrefersAFastEnoughPrimary: a session starts on the primary when
// its rate has headroom over the bitrate, so it shares the browsing exit IP.
func TestStartPrefersAFastEnoughPrimary(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {100}, "b": {30}})
	c.primary = n["b"]
	if s, _ := c.Play("tv/1", 20); s.Node() != n["b"] {
		t.Errorf("20 Mbps: media node %v, want b, the primary, at 30 Mbps", s.Node())
	}
	if s, _ := c.Play("tv/2", 30); s.Node() != n["a"] {
		t.Errorf("30 Mbps: media node %v, want a: the primary has no headroom", s.Node())
	}
}

// TestStepMovesWhenBehind: a node delivering under the bitrate with the
// read-ahead under RiskAhead moves the session to a node measured lately to
// carry it, else to one that was faster, and to no other.
func TestStepMovesWhenBehind(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {100}, "c": {10}})
	record(c.stats, n["b"], 2*time.Hour, 50)
	s, _ := c.Play("tv/1", 22)
	if s.Node() != n["a"] {
		t.Fatalf("media node %v, want a", s.Node())
	}
	for _, secs := range []float64{15, 14, 13} {
		if got := step(s, behind(secs)); got != nil {
			t.Fatalf("a behind, the fastest node: Step = %v, want stay", got)
		}
	}
	record(c.stats, n["a"], 0, 5, 5, 5) // a sags under b
	if got := step(s, behind(12)); got != n["b"] {
		t.Errorf("a sagging: Step = %v, want a move to b", got)
	}

	c, n = testController(t, map[string][]float64{"a": {100}, "b": {50}})
	s, _ = c.Play("tv/1", 22)
	step(s, behind(15))
	step(s, behind(14))
	if got := step(s, behind(13)); got != n["b"] {
		t.Errorf("a behind, b measured lately at twice the bitrate: Step = %v, want b, whatever a's average", got)
	}
}

// TestStepReturnsWhenNothingElseIsFaster: a node the session left comes last,
// but is still a way out when the others are slower than its own.
func TestStepReturnsWhenNothingElseIsFaster(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {100}, "b": {15}, "c": {5}})
	s, _ := c.Play("tv/1", 22)
	s.Switched(n["b"], "stall")
	s.switched = time.Time{}
	step(s, behind(16))
	step(s, behind(15))
	if got := step(s, behind(14)); got != n["a"] {
		t.Errorf("b behind, c slower: Step = %v, want a, left but faster", got)
	}
	fail := func(name string) {
		c.stats.Record(n[name], measure.Sample{Kind: measure.KindPassive, Err: "timeout"})
	}
	fail("a")
	for range 3 {
		if got := step(s, behind(13)); got != nil {
			t.Errorf("a down: Step = %v, want stay", got)
		}
	}
	c.stats.Healthy(n["a"])
	fail("c")
	if got := s.Failover(); got != n["a"] {
		t.Errorf("c down: Failover = %v, want a, left but working", got)
	}
}

// TestStepStaysWhileTheNodeKeepsUp: a thin read-ahead is no reason to move
// while upstream delivers the bitrate, as a player filling its own buffer
// after a start or a seek leaves it; nor is one that is full or long.
func TestStepStaysWhileTheNodeKeepsUp(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {100}, "b": {50}})
	s, _ := c.Play("tv/1", 22)
	record(c.stats, n["a"], 0, 1, 1, 1) // a's average sagged under b, but it delivers
	for _, o := range []Observation{
		{ReadAhead: time.Second, Fetched: 22, Flowing: true},
		{ReadAhead: 0, Fetched: 22, Flowing: true},
		{ReadAhead: 14 * time.Second, Full: true, Fetched: 1, Flowing: true},
		{ReadAhead: CalmAhead, Fetched: 1, Flowing: true},
	} {
		for range 3 {
			if got := step(s, o); got != nil || s.state != "ok" {
				t.Errorf("%+v: Step = %v, state %q; want stay, ok", o, got, s.state)
			}
		}
	}
}

// TestStepRidesOutNoise: a node that delivers the bitrate on average, in
// steps that swing far under and over it, never falls behind.
func TestStepRidesOutNoise(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {100}, "b": {50}})
	s, _ := c.Play("tv/1", 22)
	record(c.stats, n["a"], 0, 1, 1, 1) // b is faster on paper: only the rule holds the session
	for i := range 30 {
		mbps := 34.0
		if i%2 == 0 {
			mbps = 10
		}
		if got := step(s, Observation{Fetched: mbps, Flowing: true}); got != nil || s.state != "ok" {
			t.Fatalf("step %d at %v Mbps: Step = %v, state %q, deficit %v; want stay, ok", i, mbps, got, s.state, s.deficit)
		}
	}
	// Under the bitrate for good, it falls behind and moves.
	for range 4 {
		if got := step(s, Observation{Fetched: 10, Flowing: true}); got != nil {
			if got != n["b"] {
				t.Errorf("behind: moved to %v, want b", got)
			}
			return
		}
	}
	t.Errorf("a node at 10 Mbps for 8 s on a 22 Mbps file: still there, deficit %v", s.deficit)
}

func TestOnlyTheLeadStreamDecides(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {100}, "b": {50}})
	play, _ := c.Play("tv/1", 22)
	if play.Node() != n["a"] {
		t.Fatalf("media node %v, want a", play.Node())
	}
	scan, _ := c.Play("tv/1", 22)
	record(c.stats, n["a"], 0, 1, 1, 1)
	step(play, Observation{ReadAhead: 30 * time.Second, Played: 1e6, Fetched: 22, Flowing: true})
	// The scan reads a little, slowly: alone it would look behind.
	for range 3 {
		if got := scan.Step(Observation{ReadAhead: time.Second, Played: 1e3, Fetched: 1, Flowing: true}); got != nil {
			t.Errorf("a side connection switched the session to %v", got)
		}
	}
	// The same on the lead stream does move the session.
	step(play, Observation{ReadAhead: time.Second, Played: 1e6, Fetched: 1, Flowing: true})
	if got := step(play, Observation{ReadAhead: time.Second, Played: 1e6, Fetched: 1, Flowing: true}); got != n["b"] {
		t.Errorf("lead stream behind: Step = %v, want a switch to b", got)
	}
}

// TestStepDoesNotReturnToANodeItJustLeft replays 14:32 of the 2026-10-05
// session 5e82c7d6: a 40 Mbps video flapping between two nodes every 22 s.
// The session left b when it sagged to ~25 Mbps and now reads a, a little
// under the bitrate. b's average follows its sag, so it is no way out.
func TestStepDoesNotReturnToANodeItJustLeft(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {40, 44, 37, 42, 39, 41, 36, 45}, "b": {33, 35, 37, 33, 35, 37}})
	a, b := n["a"], n["b"]
	record(c.stats, b, 25*time.Second, 24, 27, 22, 26, 25, 23, 27, 24, 26, 22)
	record(c.stats, a, 0, 37, 35, 39, 36, 38, 34, 37, 36, 38, 35, 37)
	s, _ := c.Play("tv/1512410", 40)
	if s.Node() != a {
		t.Fatalf("media node %v, want a, the faster of late", s.Node())
	}
	for _, secs := range []float64{19, 18, 17} {
		if got := step(s, behind(secs)); got != nil {
			t.Errorf("Step = %v, want stay: b sagged half a minute ago", got)
		}
	}
}

func TestStepWaitsAfterASwitch(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {100}, "b": {50}})
	s, _ := c.Play("tv/1", 22)
	s.Switched(n["c"], "stall")
	for _, secs := range []float64{3, 2, 1} {
		if got := step(s, behind(secs)); got != nil {
			t.Errorf("moments after a switch: Step = %v, want stay", got)
		}
	}
	s.switched = s.switched.Add(-minSwitchGap)
	if got := step(s, behind(1)); got != nil {
		t.Errorf("one step after the switch settled: Step = %v, want stay: the deficit starts afresh", got)
	}
	if got := step(s, behind(1)); got != n["b"] {
		t.Errorf("once the switch settled: Step = %v, want b: the session just left a, though it is faster", got)
	}
}

// TestStepJudgesOnlyAFlowingNode: while a region's upstream opens or ramps
// up, as after a start, a seek or a resume, any node delivers little; the
// session neither holds that against its node nor forgets what the node
// fell short before.
func TestStepJudgesOnlyAFlowingNode(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {100}, "b": {50}})
	s, _ := c.Play("tv/1", 22)
	record(c.stats, n["a"], 0, 1, 1, 1) // b is faster on paper: only the rule holds the session
	step(s, behind(1))
	step(s, behind(1))
	short := s.deficit
	for range 5 {
		if got := step(s, Observation{Fetched: 0}); got != nil || s.deficit != short {
			t.Fatalf("an upstream opening: Step = %v, deficit %v; want stay, deficit %v", got, s.deficit, short)
		}
	}
	if got := step(s, behind(1)); got != n["b"] {
		t.Errorf("flowing again and behind: Step = %v, deficit %v; want a move to b", got, s.deficit)
	}
}

// TestStepStartsAfreshAfterAGap replays 15:09:56 of the 2026-10-06 session
// ZHOUSIRU-PC/1513207: the player came back after 97 s without a stream, and
// its first step, upstream still connecting, counted two steps of nothing
// on top of the deficit it left with. The session moved off a node that had
// kept up.
func TestStepStartsAfreshAfterAGap(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {43}, "b": {47.5}})
	s, _ := c.Play("tv/1513207", 55.5)
	if s.Node() != n["b"] {
		t.Fatalf("media node %v, want b", s.Node())
	}
	s.Switched(n["a"], "risk")
	s.switched = s.switched.Add(-minSwitchGap)
	step(s, Observation{ReadAhead: 8 * time.Second, Fetched: 43, Flowing: true})
	step(s, Observation{ReadAhead: 9 * time.Second, Fetched: 41, Flowing: true})
	s.stepped = s.stepped.Add(-97 * time.Second)
	for _, o := range []Observation{{Fetched: 0, Flowing: true}, {Fetched: 0}, {Fetched: 14, Flowing: true}} {
		if got := s.Step(o); got != nil {
			t.Fatalf("back after 97 s: Step(%+v) = %v, deficit %v; want stay", o, got, s.deficit)
		}
		s.stepped = s.stepped.Add(-stepGap)
	}
}

// TestFailoverTakesTheFastestOther: a hard failure goes to the fastest node
// but the one that failed and the session's own; one the session left lately
// comes last.
func TestFailoverTakesTheFastestOther(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {100}, "b": {50}, "c": {20}})
	s, _ := c.Play("tv/1", 10)
	if got := s.Failover(n["a"]); got != n["b"] {
		t.Errorf("a failed: Failover = %v, want b", got)
	}
	s.Switched(n["b"], "stall")
	if got := s.Failover(n["b"]); got != n["c"] {
		t.Errorf("b failed: Failover = %v, want c: the session just left a", got)
	}
	if got := s.Failover(n["b"], n["c"]); got != n["a"] {
		t.Errorf("b and c failed: Failover = %v, want a, the last left", got)
	}
	s.left[n["a"].ID] = time.Now().Add(-window)
	if got := s.Failover(n["b"]); got != n["a"] {
		t.Errorf("b failed, a left window ago: Failover = %v, want a", got)
	}
}

// TestPrimaryWeighsSpeed: the primary carries images too, so a node 43 ms
// slower to answer but 6× faster to deliver wins it.
func TestPrimaryWeighsSpeed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rate       map[string][]float64
		rttA, rttB time.Duration
		want       string
	}{
		{"faster node wins", map[string][]float64{"a": {12}, "b": {75}}, 230 * time.Millisecond, 273 * time.Millisecond, "b"},
		{"same speed, lower RTT wins", map[string][]float64{"a": {50}, "b": {50}}, 120 * time.Millisecond, 50 * time.Millisecond, "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, n := testController(t, tc.rate)
			for name, rtt := range map[string]time.Duration{"a": tc.rttA, "b": tc.rttB} {
				c.stats.Record(n[name], measure.Sample{Kind: measure.KindPing, TTFB: rtt})
			}
			if got, _ := c.Primary(); got != n[tc.want] {
				t.Errorf("primary %v, want %s (a %.0f ms, b %.0f ms)", got, tc.want, c.burst(n["a"]), c.burst(n["b"]))
			}
		})
	}
}

// TestPrimaryMovesOnlyWhenQuickerAndIdle: a node clearly quicker takes over
// after a ping round, but not while something plays.
func TestPrimaryMovesOnlyWhenQuickerAndIdle(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {40}})
	c.stats.Record(n["a"], measure.Sample{Kind: measure.KindPing, TTFB: 80 * time.Millisecond})
	if got, _ := c.Primary(); got != n["a"] {
		t.Fatalf("primary %v, want a, the only one pinged", got)
	}
	record(c.stats, n["b"], 0, 200)
	c.stats.Record(n["b"], measure.Sample{Kind: measure.KindPing, TTFB: 30 * time.Millisecond})
	s, _ := c.Play("tv/1", 10)
	c.reconsiderPrimary()
	if c.primary != n["a"] {
		t.Errorf("primary moved to %v during playback", c.primary)
	}
	s.Release()
	c.reconsiderPrimary()
	if c.primary != n["b"] {
		t.Errorf("primary %v once idle, want b (a %.0f ms, b %.0f ms)", c.primary, c.burst(n["a"]), c.burst(n["b"]))
	}
}

// TestSessionShowsItsSteps: the session view shows the last step, keeps the
// steps for the chart, and outlives the session once it ends.
func TestSessionShowsItsSteps(t *testing.T) {
	c, _ := testController(t, map[string][]float64{"a": {500}, "b": {20}})
	s, _ := c.Play("tv/1", 22.2)
	if st := c.Session("tv/1").Session.State; st != "starting" {
		t.Errorf("before a step: state %q, want starting", st)
	}
	step(s, Observation{ReadAhead: 30 * time.Second, Full: true, Fetched: 40})
	d := c.Session("tv/1")
	if d.Session.State != "ok" || d.Session.FetchedMbps != 40 || d.Session.NodeMbps != 500 ||
		len(d.History) != 1 || d.History[0].Ahead != 30 {
		t.Fatalf("full read-ahead: %+v, history %+v", d.Session, d.History)
	}

	step(s, behind(15))
	if st := c.Session("tv/1").Session.State; st != "ok" {
		t.Errorf("one step short: state %q, want ok", st)
	}
	step(s, behind(15))
	if st := c.Session("tv/1").Session.State; st != "risk" {
		t.Errorf("behind: state %q, want risk", st)
	}
	step(s, behind(1))
	if d := c.Session("tv/1"); d.Session.State != "low" || d.Session.LowSeconds < stepGap.Seconds() || len(d.History) != 4 {
		t.Errorf("behind under the low mark: %+v, want low", d.Session)
	}
	step(s, Observation{ReadAhead: CalmAhead, Fetched: 40})
	if d := c.Session("tv/1"); d.Session.State != "ok" || d.Session.LowSeconds >= 2*stepGap.Seconds() {
		t.Errorf("a long read-ahead again: %+v, want ok, low unchanged", d.Session)
	}

	s.Release()
	if st := c.Session("tv/1").Session.State; st != "idle" {
		t.Errorf("no stream: state %q, want idle", st)
	}
	c.plays["tv/1"].idle = time.Now().Add(-playLinger - time.Second)
	c.expire()
	if r := c.Recent(); len(r) != 1 || r[0].Key != "tv/1" || r[0].State != "ended" || r[0].Ended.IsZero() {
		t.Fatalf("recent %+v, want tv/1 ended", r)
	}
	if d := c.Session("tv/1"); d.Session == nil || d.Session.State != "ended" || len(d.History) != 5 {
		t.Errorf("an ended session: %+v", d)
	}
	if c.Session("tv/2").Session != nil {
		t.Error("an unknown session has a view")
	}
}

func TestUnknownBitrateUsesTheRecentPeak(t *testing.T) {
	c, _ := testController(t, map[string][]float64{"a": {50}, "b": {50}})
	c.Play("tv/1", 80)
	s, _ := c.Play("tv/2", 0)
	if s.Bitrate() != 80 {
		t.Errorf("bitrate %v, want the recent peak 80", s.Bitrate())
	}
}

// TestExploreKeepsAStandby: a session whose node holds stays on it, and tests
// the others one at a time, only until one is known to carry it; again once
// that is window old, or it fails.
func TestExploreKeepsAStandby(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {100}})
	s, _ := c.Play("tv/1", 22)
	if s.Node() != n["a"] {
		t.Fatalf("media node %v, want a", s.Node())
	}
	calm := Observation{ReadAhead: 100 * time.Second, Full: true, Fetched: 22, Flowing: true}
	step(s, calm)
	first := s.Explore()
	if first == nil || first == n["a"] {
		t.Fatalf("no standby known: Explore = %v, want b or c", first)
	}
	if got := s.Explore(); got != nil {
		t.Errorf("explored %v while a test runs", got)
	}
	s.Tried(first, 0)
	s.Probed()
	second := s.Explore()
	if second == nil || second == first || second == n["a"] {
		t.Fatalf("the first carried nothing: Explore = %v, want the node not tested yet", second)
	}
	record(c.stats, second, 0, 60)
	s.Tried(second, 60)
	s.Probed()
	for range 5 {
		if to, test := step(s, calm), s.Explore(); to != nil || test != nil {
			t.Fatalf("%v is known to carry it: moved to %v, explored %v; want neither", second, to, test)
		}
	}
	for id := range c.tested {
		c.tested[id] = time.Now().Add(-window)
	}
	s.Tried(second, 0)
	if got := s.Explore(); got != nil {
		t.Errorf("both failed within window: Explore = %v, want nothing to test", got)
	}
}

// TestExploreStopsOnceItKnows: tests go to the best node first, and end once
// one is known to carry the bitrate; the session moves there only when its
// read-ahead runs low.
func TestExploreStopsOnceItKnows(t *testing.T) {
	c, n := testControllerNodes(t, map[string][]float64{"a": {100}}, `
  - {name: a, type: direct}
  - {name: b, type: direct, udp: true}
  - {name: c, type: direct, tfo: true}
  - {name: never tested, type: direct, mptcp: true}`)
	record(c.stats, n["b"], 2*time.Hour, 80)
	record(c.stats, n["c"], 2*time.Hour, 60)
	s, _ := c.Play("tv/1", 22)
	record(c.stats, n["a"], 0, 5, 5, 5, 5, 5, 5, 5, 5) // a sags for good
	for range 3 {
		step(s, behind(40))
	}
	if got := s.Explore(); got != n["b"] {
		t.Fatalf("Explore = %v, want b, the fastest known", got)
	}
	record(c.stats, n["b"], 0, 3, 3, 3, 3, 3, 3, 3, 3) // no longer
	s.Probed()
	if got := s.Explore(); got != n["c"] {
		t.Fatalf("b tested slow: Explore = %v, want c", got)
	}
	record(c.stats, n["c"], 0, 60)
	s.Probed()
	if got := s.Explore(); got != nil {
		t.Errorf("c carries the bitrate: explored %v, want nothing", got)
	}
	if got := step(s, behind(25)); got != nil {
		t.Errorf("with 25 s of read-ahead: Step = %v, want stay", got)
	}
	if got := step(s, behind(18)); got != n["c"] {
		t.Errorf("with 18 s of read-ahead: Step = %v, want c", got)
	}
}

// TestDeficitIsSoonPaid: a node that recovers after a long sag is even
// within a few steps.
func TestDeficitIsSoonPaid(t *testing.T) {
	c, _ := testController(t, map[string][]float64{"a": {100}})
	s, _ := c.Play("tv/1", 20)
	for range 20 {
		step(s, behind(40))
	}
	for range 4 {
		step(s, Observation{ReadAhead: 25 * time.Second, Fetched: 40, Flowing: true})
	}
	if s.behind() {
		t.Errorf("deficit %v after 8 s at twice the bitrate, want under %v", s.deficit, maxDeficit)
	}
}
