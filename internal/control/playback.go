package control

import (
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
	"github.com/zhousiru/embolt/internal/view"
)

const (
	CalmAhead    = 60 * time.Second // a read-ahead this long clears what the node fell short
	RiskAhead    = 20 * time.Second // under this, one whose node is behind moves
	minSwitchGap = 20 * time.Second // after a switch, before the next
	maxDeficit   = 3 * time.Second  // a node this much media short of the bitrate is behind
	stepGap      = 2 * time.Second  // between steps, as the proxy runs them
	headroom     = 1.2              // over the bitrate, for a node to be sure to carry a session
	logEvery     = 30 * time.Second // of a session's state
)

// A test reads up to ProbeBytes through an explored node, beside the media
// node, for up to ProbeTime.
const (
	ProbeBytes = 32 << 20
	ProbeTime  = 8 * time.Second
)

// Playback is one viewing session: one device watching one item. It holds
// the media node and the controller's view of the read-ahead. The player's
// own buffer is unknown and never guessed at: a read-ahead that runs out
// is not a stall, but a node behind the bitrate drains the player.
// Seeks and the player's side connections join the same Playback, so the
// session keeps one exit IP.
// A playback lasts while it has a stream: a file it reads from upstream,
// which any number of player connections read.
type Playback struct {
	c       *Controller
	key     string
	started time.Time

	// Guarded by c.mu.
	bitrate   float64
	node      *nodes.Node
	switched  time.Time
	tests     int
	failovers int
	reached   map[string]time.Time   // when the server last saw its stream through each node, by ID
	left      map[string]time.Time   // when it left each node, by ID
	faults    map[string][]time.Time // when each node, by ID, failed its stream lately
	streams   map[*Stream]struct{}
	viewers   int // player connections
	idle      time.Time
	ahead     time.Duration
	deficit   time.Duration // media the node fell short of the bitrate while the read-ahead was under CalmAhead
	logged    time.Time

	// What the pane shows, as of the last step.
	state   string        // starting, ok, risk or low
	fetched float64       // Mbps read from upstream over the last step
	conns   int           // upstream connections of the main read
	low     time.Duration // behind with the read-ahead under the low mark
	stepped time.Time
	history []view.Point // the last historyLen steps
}

// historyLen steps make the pane's 10 min of a session.
const historyLen = 300

// Stream is one file a playback reads from upstream, judged as a whole: its
// observation covers every region the player reads.
type Stream struct {
	*Playback
	played float64 // bytes handed to players lately; guarded by c.mu
}

// Observation is what a stream reports at each step.
type Observation struct {
	ReadAhead time.Duration // media in Embolt's read-ahead
	Played    float64       // bytes handed to players lately, decaying
	Full      bool          // the read-ahead filled since the last step
	Fetched   float64       // Mbps read from upstream since the last step
	Flowing   bool          // every region played was read from upstream past its ramp all step
	Conns     int           // upstream connections of the main read, for the pane
}

// owe updates the session's deficit: the media its node fell short of the
// bitrate over the step, less what it delivered over, never under zero nor
// far over maxDeficit, so that a node that recovers is soon even. A
// player filling its own buffer takes all it is handed and leaves the
// read-ahead thin, so the read-ahead alone says nothing; what the node
// delivers does. One step's rate swings widely, so the shortfall adds up
// over consecutive steps; a session's first step, or its first after a
// spell unplayed, starts afresh. A full or long read-ahead, or a fresh
// switch, clears it: each node answers for its own delivery. A step that
// is not flowing changes nothing: a start, a seek, a resume or a switch
// costs a connection's setup on any node.
func (p *Playback) owe(o Observation, now time.Time) {
	dt := now.Sub(p.stepped)
	switch {
	case p.stepped.IsZero() || dt > 2*stepGap || o.Full || o.ReadAhead >= CalmAhead ||
		now.Sub(p.switched) < minSwitchGap:
		p.deficit = 0
	case o.Flowing:
		p.deficit = min(2*maxDeficit, max(0, p.deficit+time.Duration(float64(dt)*(1-o.Fetched/p.bitrate))))
	}
}

// behind reports whether the session's node has fallen maxDeficit behind.
func (p *Playback) behind() bool { return p.deficit >= maxDeficit }

// Play joins or starts the session key with a new stream. bitrate is in
// Mbps, 0 if unknown. Callers must Release the stream when it ends.
func (c *Controller) Play(key string, bitrate float64) (*Stream, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if bitrate <= 0 {
		bitrate = c.typicalMbps()
	} else if bitrate >= c.peak || now.Sub(c.peakAt) > peakMemory {
		c.peak, c.peakAt = bitrate, now
	}
	p := c.plays[key]
	if p == nil {
		p = &Playback{c: c, key: key, started: now, bitrate: bitrate, streams: map[*Stream]struct{}{},
			reached: map[string]time.Time{}, left: map[string]time.Time{}, faults: map[string][]time.Time{}}
		if reached, ok := c.past[key]; ok {
			p.reached = reached
		}
		n, why, ranked := c.pickMedia(p)
		if n == nil {
			return nil, ErrNoNode
		}
		p.node = n
		c.plays[key] = p
		slog.Info("playback started", "session", key, "media", n.Name, "bitrate_mbps", round1(bitrate),
			"why", why, "options", top(ranked))
	}
	p.bitrate = bitrate
	s := &Stream{Playback: p}
	p.streams[s] = struct{}{}
	return s, nil
}

// Watch counts a player connection reading the playback until done is
// called.
func (p *Playback) Watch() (done func()) {
	p.c.mu.Lock()
	p.viewers++
	p.c.mu.Unlock()
	return func() {
		p.c.mu.Lock()
		p.viewers--
		p.c.mu.Unlock()
	}
}

func (s *Stream) Release() {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	if delete(s.streams, s); len(s.streams) == 0 {
		s.idle = time.Now()
	}
}

// leads reports whether s drives the session: it delivered the most lately.
func (s *Stream) leads() bool {
	for o := range s.streams {
		if o.played > s.played {
			return false
		}
	}
	return true
}

func (p *Playback) Key() string { return p.key }

func (p *Playback) Node() *nodes.Node {
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	return p.node
}

func (p *Playback) Bitrate() float64 {
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	return p.bitrate
}

// pickMedia chooses at play start and says why: the primary when its rate
// has headroom over the bitrate, so browsing and playback share one exit
// IP; else the fastest node. A session keeps to the exit IPs the last one
// with its key had. It returns the nodes it ranked, for the logs.
func (c *Controller) pickMedia(p *Playback) (*nodes.Node, string, []ranked) {
	if n := c.pinned(c.cfg.Load().Pins.Media); n != nil {
		return n, "pinned", nil
	}
	r := c.options(p, nil)
	if len(r) == 0 {
		return nil, "", nil
	}
	if i := slices.IndexFunc(r, func(o ranked) bool { return o.n == c.primary }); i >= 0 && r[i].tier <= r[0].tier && r[i].grade <= r[0].grade {
		if rate := r[i].st.Rate; rate.Measured() && rate.Value >= headroom*p.bitrate {
			return c.primary, "the primary is fast enough", r
		}
	}
	if !r[0].st.Rate.Measured() {
		return r[0].n, "nothing measured; lowest RTT", r
	}
	return r[0].n, "fastest", r
}

// Step is the controller loop for one session, called every 2 s by each of
// its streams; only the lead stream decides. It returns a node to switch to,
// or nil to stay. See decide.
func (s *Stream) Step(o Observation) *nodes.Node {
	p, c := s.Playback, s.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if s.played = o.Played; !s.leads() {
		return nil
	}
	now := time.Now()
	p.ahead = o.ReadAhead
	if o.Fetched > 0 {
		p.reached[p.node.ID] = now
	}
	p.owe(o, now)
	to, why := c.decide(p, now)
	p.record(o, now)
	rate := c.stats.State(p.node).Rate
	if to == nil {
		if now.Sub(p.logged) >= logEvery {
			p.logged = now
			slog.Info("session", "session", p.key, "media", p.node.Name, "ahead_s", round1(p.ahead.Seconds()),
				"deficit_s", round1(p.deficit.Seconds()), "full", o.Full, "fetched_mbps", round1(o.Fetched), "node_mbps", mbpsLog(rate),
				"bitrate_mbps", round1(p.bitrate), "conns", o.Conns, "exit_ips", len(c.used(p)), "verdict", why)
		}
		return nil
	}
	slog.Info("move", "session", p.key, "from", p.node.Name, "to", to.Name, "reason", "risk", "why", why,
		"ahead_s", round1(p.ahead.Seconds()), "deficit_s", round1(p.deficit.Seconds()), "fetched_mbps", round1(o.Fetched),
		"bitrate_mbps", round1(p.bitrate), "node_mbps", mbpsLog(rate), "options", top(c.options(p, other(p.node))))
	p.deficit = 0 // the next node starts afresh, and the move is not asked again before it lands
	return to
}

// Tried notes that n was tried at carrying the session's video, and what it
// delivered, in Mbps; 0 if nothing.
func (p *Playback) Tried(n *nodes.Node, mbps float64) {
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	if mbps < headroom*p.bitrate {
		p.c.failed[n.ID] = time.Now()
	}
}

// record keeps what the step saw for the pane.
func (p *Playback) record(o Observation, now time.Time) {
	under := p.behind() && p.ahead < LowMark
	if under && !p.stepped.IsZero() {
		p.low += now.Sub(p.stepped)
	}
	switch {
	case under:
		p.state = "low"
	case p.behind():
		p.state = "risk"
	default:
		p.state = "ok"
	}
	p.fetched, p.conns, p.stepped = o.Fetched, o.Conns, now
	if len(p.history) == historyLen {
		p.history = slices.Delete(p.history, 0, 1)
	}
	p.history = append(p.history, view.Point{At: now, Ahead: p.ahead.Seconds(), Mbps: o.Fetched, Conns: o.Conns})
}

// decide moves a session, or keeps it, and says why:
//
//  1. Stay on a pinned node, or on one switched to moments ago.
//  2. Stay while the node keeps up, or the read-ahead lasts RiskAhead,
//     however fast another node is: a session that plays gains nothing from
//     a faster node, and a move costs it a connection's setup and an exit IP.
//  3. Else move to the best other node it may read through (exits.go) that
//     carried it within window, or else is faster than the media node. With
//     none, the server, not the node, is slow.
//
// Hard failures, no byte for 4 s or a connection error, never wait for a
// step: see Fault and Failover.
func (c *Controller) decide(p *Playback, now time.Time) (to *nodes.Node, why string) {
	switch {
	case c.pinned(c.cfg.Load().Pins.Media) == p.node:
		return nil, "pinned"
	case now.Sub(p.switched) < minSwitchGap:
		return nil, "switched moments ago"
	case !p.behind():
		return nil, "keeps up"
	case p.ahead >= RiskAhead:
		return nil, "behind; the read-ahead lasts"
	}
	r := c.options(p, other(p.node))
	if len(r) == 0 {
		return nil, "behind; no other usable node"
	}
	cur := c.stats.State(p.node)
	for _, o := range r {
		if o.tier == r[0].tier && (o.grade == carries || !cur.Rate.Measured() || faster(o.st, cur) < 0) {
			return o.n, "behind"
		}
	}
	return nil, "behind; no faster node"
}

// other keeps every node but n.
func other(n *nodes.Node) func(*nodes.Node) bool {
	return func(x *nodes.Node) bool { return x != n }
}

// Explore picks a node to test beside the session's media node, or nil: a
// read of the stretch past the read-ahead, and the only test Embolt runs. A
// session keeps one standby, a node measured within window at headroom over
// the bitrate, for when its own fails or falls behind. Without one it tests
// the nodes it may move to, best first, each once within window, until it
// has. One test runs at a time; the caller ends it with Probed.
func (s *Stream) Explore() *nodes.Node {
	p, c := s.Playback, s.c
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if !s.leads() || c.testing != nil || now.Before(c.refused) ||
		c.pinned(c.cfg.Load().Pins.Media) == p.node {
		return nil
	}
	for _, o := range c.options(p, other(p.node)) {
		if o.grade == carries {
			return nil // it has its standby
		}
		if o.grade == falls || now.Sub(c.tested[o.n.ID]) < window {
			continue
		}
		rate := o.st.Rate
		c.testing = o.n
		c.tested[o.n.ID] = now
		why := "never measured"
		if rate.Measured() {
			why = fmt.Sprintf("measured %.0f min ago", now.Sub(rate.At).Minutes())
		}
		slog.Info("explore", "session", p.key, "media", p.node.Name, "node", o.n.Name, "why", why, "ahead_s", round1(p.ahead.Seconds()),
			"node_mbps", mbpsLog(rate), "media_mbps", mbpsLog(c.stats.State(p.node).Rate))
		return o.n
	}
	return nil
}

// Probed ends the session's test.
func (s *Stream) Probed() {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	s.c.testing = nil
	s.tests++
}

// Failover picks the best node the session may read through other than the
// current session node and every node already tried during this recovery.
func (p *Playback) Failover(failed ...*nodes.Node) *nodes.Node {
	c := p.c
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.options(p, func(n *nodes.Node) bool { return !slices.Contains(failed, n) && n != p.node }, failed...); len(r) > 0 {
		return r[0].n
	}
	return nil
}

// Switched records that the stream now runs on n, having left its node for
// failing it.
func (p *Playback) Switched(n *nodes.Node, reason string) {
	c := p.c
	c.mu.Lock()
	defer c.mu.Unlock()
	p.failovers++
	slog.Info("switched", "session", p.key, "from", p.node.Name, "to", n.Name, "reason", reason,
		"ahead_s", round1(p.ahead.Seconds()), "from_mbps", mbpsLog(c.stats.State(p.node).Rate),
		"to_mbps", mbpsLog(c.stats.State(n).Rate), "bitrate_mbps", round1(p.bitrate), "failovers", p.failovers, "exit_ips", len(c.used(p)))
	failovers.WithLabelValues(reason).Inc()
	now := time.Now()
	p.left[p.node.ID] = now
	if _, ok := p.reached[p.node.ID]; ok { // else it never got through to the server
		p.reached[p.node.ID] = now
	}
	p.node, p.switched = n, now
	p.deficit = 0
}

// top describes the fastest nodes for the logs, up to five: each with its
// rate in Mbps, or ? if never measured.
func top(r []ranked) string {
	var b strings.Builder
	for i, o := range r[:min(5, len(r))] {
		if i > 0 {
			b.WriteString(", ")
		}
		if o.st.Rate.Measured() {
			fmt.Fprintf(&b, "%s %.1f", o.n.Name, o.st.Rate.Value)
		} else {
			fmt.Fprintf(&b, "%s ?", o.n.Name)
		}
	}
	return b.String()
}

// mbpsLog is an estimate's value for the logs: -1 for none.
func mbpsLog(e measure.Estimate) float64 {
	if !e.Measured() {
		return -1
	}
	return round1(e.Value)
}

func round1(x float64) float64 { return math.Round(x*10) / 10 }
