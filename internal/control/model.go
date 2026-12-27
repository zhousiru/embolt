package control

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
)

// LowMark is the low mark: a session behind with a read-ahead under it is
// draining its player, which has only its own buffer left.
const LowMark = 10 * time.Second

// The primary is judged on a control burst: a library page of images, about
// 3 MB over a few round trips. RTT alone would pick a node that answers 40 ms
// sooner but takes seconds longer to deliver the page. A node whose rate is
// not measured yet is taken at guessMbps.
const (
	burstRTTs = 4
	burstMbit = 24.0 // 3 MB
	guessMbps = 20.0
)

// burstMs is how long a node takes for a control burst, in ms; +Inf with no
// measured RTT, so a guess never beats a measurement.
func burstMs(st measure.State) float64 {
	if !st.RTT.Measured() {
		return math.Inf(1)
	}
	mbps := guessMbps
	if st.Rate.Measured() {
		mbps = st.Rate.Value
	}
	return burstRTTs*st.RTT.Value + burstMbit*1000/mbps
}

// ranked is a node with its state as of the ranking.
type ranked struct {
	n     *nodes.Node
	st    measure.State
	tier  int
	grade grade
}

// faster orders nodes for media, fastest first: a measured rate before
// none, then the higher rate, then the lower RTT.
func faster(a, b measure.State) int {
	return cmp.Or(
		cmp.Compare(btoi(!a.Rate.Measured()), btoi(!b.Rate.Measured())),
		cmp.Compare(b.Rate.Value, a.Rate.Value),
		cmp.Compare(rttMs(a), rttMs(b)))
}

// rttMs is a node's RTT, +Inf if never pinged.
func rttMs(st measure.State) float64 {
	if !st.RTT.Measured() {
		return math.Inf(1)
	}
	return st.RTT.Value
}

// grade is what window says of a node for one playback.
type grade int

const (
	carries grade = iota // measured with headroom over the bitrate, and has not failed since
	unknown
	falls // the session left it, it carried nothing, or less than the bitrate
)

// grade judges n for p on what happened within window.
func (c *Controller) grade(p *Playback, n *nodes.Node, st measure.State) grade {
	bad := c.failed[n.ID]
	if at := p.left[n.ID]; at.After(bad) {
		bad = at
	}
	switch rate, now := st.Rate, time.Now(); {
	case rate.Measured() && now.Sub(rate.At) < window && rate.At.After(bad):
		switch {
		case rate.Value >= headroom*p.bitrate:
			return carries
		case rate.Value < p.bitrate:
			return falls
		}
	case now.Sub(bad) < window:
		return falls
	}
	return unknown
}

// rank orders ns for p: the healthiest tier first, then the best grade, then
// the fastest.
func (c *Controller) rank(p *Playback, ns []*nodes.Node) []ranked {
	out := make([]ranked, len(ns))
	for i, n := range ns {
		st := c.stats.State(n)
		out[i] = ranked{n, st, c.tier(n), c.grade(p, n, st)}
	}
	slices.SortStableFunc(out, func(a, b ranked) int {
		return cmp.Or(cmp.Compare(a.tier, b.tier), cmp.Compare(a.grade, b.grade), faster(a.st, b.st))
	})
	return out
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
