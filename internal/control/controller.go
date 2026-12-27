// Package control assigns the two roles, primary and media, from each node's
// measured rate and RTT; the proxy asks for a role, never a node. Every
// choice it makes is logged at info, with what it weighed, so a deployment's
// logs show the strategy at work.
package control

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/zhousiru/embolt/internal/config"
	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
)

const (
	primaryMargin = 100.0 // ms another node's burst must be quicker by to take the primary, see burstMs
	activeWindow  = 10 * time.Minute
	playLinger    = 2 * time.Minute // keeps a session's nodes across seeks
	firstRunMbps  = 40.0            // the bitrate to judge at before any session reports one
	peakMemory    = 7 * 24 * time.Hour
	minKickGap    = time.Minute // between ping rounds a failed control request asks for
)

var ErrNoNode = errors.New("no usable node")

var failovers = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "embolt_failovers_total", Help: "Media node switches, by reason.",
}, []string{"reason"})

type Controller struct {
	cfg   *config.Store
	pool  *nodes.Pool
	stats *measure.Stats
	base  *url.URL

	lastActive atomic.Int64
	kick       chan struct{}                                             // asks Run for an early ping round
	pinged     atomic.Int64                                              // when the last ping round ended, unix ns
	finding    atomic.Bool                                               // exits are being looked up
	lookup     func(context.Context, *nodes.Node) (ip string, err error) // measure.Exit

	mu      sync.Mutex
	primary *nodes.Node
	plays   map[string]*Playback
	refused time.Time                       // exploration paused until
	exits   map[string]exit                 // by node ID, as last looked up
	past    map[string]map[string]time.Time // by session key: an ended session's reached, until window after
	testing *nodes.Node                     // under a speed test, nil if none
	tested  map[string]time.Time            // when each node, by ID, last took a test's turn
	failed  map[string]time.Time            // when each node, by ID, was last tried at a session's video and did not carry it
	ended   []ended                         // newest last, within keepEnded
	peak    float64                         // highest bitrate played within peakMemory
	peakAt  time.Time
}

func New(cfg *config.Store, pool *nodes.Pool, stats *measure.Stats) *Controller {
	return &Controller{
		cfg:    cfg,
		pool:   pool,
		stats:  stats,
		base:   cfg.Load().Upstream.Base(),
		plays:  map[string]*Playback{},
		tested: map[string]time.Time{},
		failed: map[string]time.Time{},
		exits:  map[string]exit{},
		past:   map[string]map[string]time.Time{},
		lookup: measure.Exit,
		kick:   make(chan struct{}, 1),
	}
}

// Touch marks a client as active, which speeds up pinging.
func (c *Controller) Touch() { c.lastActive.Store(time.Now().UnixNano()) }

func (c *Controller) active() bool {
	return time.Since(time.Unix(0, c.lastActive.Load())) < activeWindow
}

// Run pings on schedule and expires idle playbacks. Rates are learned from
// playback alone: its own samples, and the stretches sessions explore.
func (c *Controller) Run(ctx context.Context) {
	ping := time.NewTimer(0)
	expire := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	defer expire.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.pool.Updated():
			c.pingAll(ctx)
			ping.Reset(c.pingInterval())
		case <-ping.C:
			c.pingAll(ctx)
			ping.Reset(c.pingInterval())
		case <-c.kick:
			if time.Since(time.Unix(0, c.pinged.Load())) >= minKickGap {
				c.pingAll(ctx)
				ping.Reset(c.pingInterval())
			}
		case <-expire.C:
			c.expire()
		}
	}
}

func (c *Controller) pingInterval() time.Duration {
	switch {
	case len(c.usable(nil)) == 0:
		return 30 * time.Second
	case c.active():
		return 10 * time.Minute
	default:
		return time.Hour
	}
}

// Refused pauses exploration for window: the server answered an explored
// stretch with 403 or 429.
func (c *Controller) Refused() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refused = time.Now().Add(window)
	slog.Warn("server refused an explored node; pausing exploration for 15 min")
}

// Primary is the node for control traffic: the quickest to deliver a burst
// of browsing, which weighs speed as well as RTT; sticky.
func (c *Controller) Primary() (*nodes.Node, error) {
	if n := c.pinned(c.cfg.Load().Pins.Primary); n != nil {
		return n, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.primaryGone() {
		c.setPrimary(c.pickPrimary(nil))
	}
	if c.primary == nil {
		return nil, ErrNoNode
	}
	return c.primary, nil
}

// PrimaryFailed moves control traffic off nodes that failed a request:
// failed lists every node tried for it. It returns the quickest usable node
// not among them, which becomes the primary if the primary failed, or nil if
// none is left. A pinned primary stays pinned.
func (c *Controller) PrimaryFailed(failed ...*nodes.Node) *nodes.Node {
	c.mu.Lock()
	defer c.mu.Unlock()
	alt := c.pickPrimary(func(n *nodes.Node) bool { return !slices.Contains(failed, n) })
	if alt != nil && slices.Contains(failed, c.primary) {
		c.setPrimary(alt)
	}
	select {
	case c.kick <- struct{}{}:
	default:
	}
	return alt
}

// Spare is the node control traffic would take if not, every node given,
// failed: for sending one request again. It moves no traffic.
func (c *Controller) Spare(not ...*nodes.Node) *nodes.Node {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pickPrimary(func(n *nodes.Node) bool { return !slices.Contains(not, n) })
}

// pickPrimary is the quickest of the healthiest usable nodes that pass keep.
func (c *Controller) pickPrimary(keep func(*nodes.Node) bool) *nodes.Node {
	return c.quickest(c.healthiest(c.usable(keep)))
}

// tier is the health rule every choice of node follows, control and media
// alike: nodes whose latest attempt succeeded (0), then nodes not tried since
// start (1), then nodes whose latest attempt failed or was denied (2). Old
// speed estimates only order nodes within a tier, so they never send traffic
// to a node that just failed while another is known to answer.
func (c *Controller) tier(n *nodes.Node) int {
	switch c.stats.Health(n) {
	case measure.HealthUp:
		return 0
	case measure.HealthUnknown:
		return 1
	default:
		return 2
	}
}

// healthiest keeps the nodes of ns in its best tier.
func (c *Controller) healthiest(ns []*nodes.Node) []*nodes.Node {
	best := 3
	for _, n := range ns {
		best = min(best, c.tier(n))
	}
	return slices.DeleteFunc(slices.Clone(ns), func(n *nodes.Node) bool { return c.tier(n) != best })
}

// primaryGone reports whether there is no primary, or it left the pool or
// tripped its breaker.
func (c *Controller) primaryGone() bool {
	return c.primary == nil || c.pool.Get(c.primary.ID) == nil || c.open(c.primary)
}

func (c *Controller) setPrimary(n *nodes.Node) {
	if n != nil && n != c.primary {
		slog.Info("primary switched", "from", c.primary, "to", n.Name,
			"from_burst_ms", c.burstLog(c.primary), "to_burst_ms", c.burstLog(n))
	}
	c.primary = n
}

// reconsiderPrimary runs after each ping round. Another node takes over only
// when nothing is playing and its burst is primaryMargin quicker.
func (c *Controller) reconsiderPrimary() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.primaryGone() {
		c.setPrimary(c.pickPrimary(nil))
		return
	}
	best := c.pickPrimary(func(n *nodes.Node) bool { return n != c.primary })
	switch {
	case best == nil:
	case c.tier(best) < c.tier(c.primary):
		c.setPrimary(best) // a healthier node beats any speed margin, even during playback
	case c.tier(best) == c.tier(c.primary) && !c.playing() && c.burst(best)+primaryMargin < c.burst(c.primary):
		c.setPrimary(best)
	}
}

// pingAll pings every node. A 403 counts against a node only when another
// node's ping in the round was answered: else the server refuses the ping,
// not the nodes.
func (c *Controller) pingAll(ctx context.Context) {
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	start := time.Now()
	var ok atomic.Int32
	var mu sync.Mutex
	denied := map[*nodes.Node]measure.Sample{}
	all := c.pool.All()
	for _, n := range all {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			s, err := measure.Ping(ctx, n, c.base)
			switch {
			case err != nil:
			case s.HTTPStatus == http.StatusForbidden:
				mu.Lock()
				denied[n] = s
				mu.Unlock()
			default:
				c.stats.Record(n, s)
				if s.Err == "" {
					ok.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if ok.Load() > 0 {
		for n, s := range denied {
			c.stats.Record(n, s)
		}
	}
	c.pinged.Store(time.Now().UnixNano())
	slog.Info("pinged", "nodes", len(all), "ok", ok.Load(), "took_s", round1(time.Since(start).Seconds()))
	c.reconsiderPrimary()
	go c.findExits(ctx)
}

// typicalMbps is the bitrate to judge at when none is known: the highest
// played lately. Caller holds c.mu.
func (c *Controller) typicalMbps() float64 {
	if c.peak == 0 {
		return firstRunMbps
	}
	return c.peak
}

// playing reports whether any session has a stream. Caller holds c.mu.
func (c *Controller) playing() bool {
	for _, p := range c.plays {
		if len(p.streams) > 0 {
			return true
		}
	}
	return false
}

func (c *Controller) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range []map[string]time.Time{c.tested, c.failed} {
		maps.DeleteFunc(m, func(_ string, at time.Time) bool { return time.Since(at) >= window })
	}
	for key, p := range c.plays {
		if len(p.streams) == 0 && time.Since(p.idle) > playLinger {
			delete(c.plays, key)
			c.past[key] = p.reached
			c.end(p)
			slog.Info("playback ended", "session", key, "media", p.node.Name, "failovers", p.failovers,
				"tests", p.tests, "minutes", round1(p.idle.Sub(p.started).Minutes()))
		}
	}
	maps.DeleteFunc(c.past, func(_ string, reached map[string]time.Time) bool {
		maps.DeleteFunc(reached, func(_ string, at time.Time) bool { return time.Since(at) >= window })
		return len(reached) == 0
	})
}

// usable lists nodes whose breaker is closed and that pass keep (nil = all).
func (c *Controller) usable(keep func(*nodes.Node) bool) []*nodes.Node {
	var out []*nodes.Node
	for _, n := range c.pool.All() {
		if (keep == nil || keep(n)) && !c.open(n) {
			out = append(out, n)
		}
	}
	return out
}

func (c *Controller) open(n *nodes.Node) bool { return c.stats.Open(n, time.Now()) }

func (c *Controller) pinned(ref string) *nodes.Node {
	if n := c.pool.Find(ref); n != nil && !c.open(n) {
		return n
	}
	return nil
}

// quickest is the node with the shortest burst time.
func (c *Controller) quickest(ns []*nodes.Node) *nodes.Node {
	return minBy(ns, c.burst)
}

func (c *Controller) burst(n *nodes.Node) float64 { return burstMs(c.stats.State(n)) }

// burstLog is n's burst time for the logs: -1 for none.
func (c *Controller) burstLog(n *nodes.Node) float64 {
	if n == nil {
		return -1
	}
	if b := c.burst(n); b < 1e9 {
		return round1(b)
	}
	return -1
}

func minBy[T any](xs []T, key func(T) float64) T {
	var best T
	bestKey := 0.0
	for i, x := range xs {
		if k := key(x); i == 0 || k < bestKey {
			best, bestKey = x, k
		}
	}
	return best
}
