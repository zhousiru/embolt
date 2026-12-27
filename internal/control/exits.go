package control

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
)

// Some servers count the exit IPs one stream link is read through, and
// revoke a link read through too many in a short time. So a session keeps to
// media.exit_ips of them in any window, whatever it reads through them for:
// playing, a speed test, a failover; it uses more only when none of them
// works. An exit IP counts from the first request sent through it until
// window after the last. The same window is all that is remembered of a node:
// that a session left it, how often it failed one, and what a test said of it.

const (
	window    = 15 * time.Minute
	maxFaults = 3               // a node that fails a session this often within window is left
	faultGap  = 5 * time.Second // failures closer than this are one: a striped file loses its connections together
	exitTTL   = 6 * time.Hour   // a node's exit IP is looked up again after this
)

// exit is where a node's traffic leaves.
type exit struct {
	ip string
	at time.Time
}

// The methods below require c.mu, but those noted.

// exitOf names a node's exit by its IP. A node not looked up yet counts as an
// exit of its own, so a session never reads through more than it counts.
func (c *Controller) exitOf(id string) string {
	if e, ok := c.exits[id]; ok {
		return e.ip
	}
	return id
}

// used are the exits the server saw p's stream through within window.
func (c *Controller) used(p *Playback) map[string]bool {
	out := map[string]bool{}
	for id, at := range p.reached {
		if time.Since(at) < window {
			out[c.exitOf(id)] = true
		}
	}
	return out
}

// options ranks the nodes that pass keep and p may read through now, besides
// those it is trying already. With media.exit_ips used up they are the nodes
// behind those, as long as one of them works for p: else the limit would
// only have the player wait, and p may use one more.
func (c *Controller) options(p *Playback, keep func(*nodes.Node) bool, trying ...*nodes.Node) []ranked {
	limit, used := c.cfg.Load().Media.ExitIPs, c.used(p)
	for _, n := range trying {
		used[c.exitOf(n.ID)] = true
	}
	seen := func(n *nodes.Node) bool { return used[c.exitOf(n.ID)] }
	full := limit > 0 && len(used) >= limit && slices.ContainsFunc(c.usable(seen), func(n *nodes.Node) bool { return c.works(p, n) })
	return c.rank(p, c.usable(func(n *nodes.Node) bool { return (keep == nil || keep(n)) && (!full || seen(n)) }))
}

// works reports whether n carries p, as far as is known.
func (c *Controller) works(p *Playback, n *nodes.Node) bool {
	st := c.stats.State(n)
	if st.Health == measure.HealthDown {
		return false
	}
	if n == p.node {
		return !p.behind()
	}
	return c.grade(p, n, st) != falls
}

// Reached notes that the server saw the session's stream through n. It
// locks c.mu.
func (p *Playback) Reached(n *nodes.Node) {
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	p.reached[n.ID] = time.Now()
}

// Fault notes that n failed the session's stream, and reports whether the
// session may reconnect through it: a connection can die on a node that
// works. Not once it failed maxFaults times within window, left the pool or
// tripped its breaker. It locks c.mu.
func (p *Playback) Fault(n *nodes.Node) bool {
	c, now := p.c, time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	f := slices.DeleteFunc(p.faults[n.ID], func(at time.Time) bool { return now.Sub(at) > window })
	if len(f) == 0 || now.Sub(f[len(f)-1]) >= faultGap {
		f = append(f, now)
	}
	p.faults[n.ID] = f
	return len(f) < maxFaults && c.pool.Get(n.ID) != nil && !c.open(n)
}

// findExits looks up the exit of every node that answers and whose exit is
// not known, or was found over exitTTL ago. A lookup that fails leaves the
// node's last. It locks c.mu; one runs at a time.
func (c *Controller) findExits(ctx context.Context) {
	if c.cfg.Load().Media.ExitIPs <= 0 || !c.finding.CompareAndSwap(false, true) {
		return
	}
	defer c.finding.Store(false)
	var todo []*nodes.Node
	c.mu.Lock()
	for _, n := range c.pool.All() {
		if c.stats.Health(n) == measure.HealthUp && time.Since(c.exits[n.ID].at) > exitTTL {
			todo = append(todo, n)
		}
	}
	c.mu.Unlock()
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, n := range todo {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			ip, err := c.lookup(ctx, n)
			if err != nil {
				slog.Debug("exit lookup failed", "node", n.Name, "err", measure.Redact(err))
				return
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			c.exits[n.ID] = exit{ip, time.Now()}
		})
	}
	wg.Wait()
	if len(todo) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	known, ips := 0, map[string]bool{}
	for _, n := range c.pool.All() {
		if e, ok := c.exits[n.ID]; ok {
			known++
			ips[e.ip] = true
		}
	}
	slog.Info("exits found", "nodes", known, "exit_ips", len(ips), "unknown", len(c.pool.All())-known)
}
