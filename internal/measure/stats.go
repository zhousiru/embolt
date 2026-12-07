package measure

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/zhousiru/embolt/internal/nodes"
)

// Window is the length of a passive rate sample.
const Window = 2 * time.Second

const (
	minRateDur  = 200 * time.Millisecond
	minRateMbps = 0.1 // a stalled window still counts, as very slow

	keepVanished = 7 * 24 * time.Hour
	recentLen    = 20
)

type Kind string

const (
	KindPing    Kind = "ping"
	KindPassive Kind = "passive"
	KindExplore Kind = "explore" // playback read through another node for a stretch
)

// Failed reports whether the sample counts against its node: a transport
// fault or a denial, not another HTTP error.
func (s Sample) Failed() bool { o := s.outcome(); return o == failure || o == rejected }

// Sample is one measurement of a node's route to the Emby server.
type Sample struct {
	HTTPStatus int           `json:"http_status,omitempty"` // final HTTP response, when available
	Node       string        `json:"node"`
	Time       time.Time     `json:"time"`
	Kind       Kind          `json:"kind"`
	Bytes      int64         `json:"bytes,omitempty"`
	Dur        time.Duration `json:"dur,omitempty"`  // transfer time after the first byte
	TTFB       time.Duration `json:"ttfb,omitempty"` // a ping's TTFB on a warm connection is its RTT
	Err        string        `json:"err,omitempty"`  // transport faults or HTTP errors
}

// outcome separates transport faults, explicit denials and other HTTP errors.
// An HTTP error other than a denial is not evidence of route health.
func (s Sample) outcome() outcome {
	switch {
	case s.HTTPStatus == http.StatusForbidden:
		return rejected
	case s.HTTPStatus >= 400:
		return neutral
	case s.Err != "":
		return failure
	default:
		return success
	}
}

// Mbps is the sample's transfer rate, or 0 if it has none: a failed sample,
// a ping, or a transfer too short to time.
func (s Sample) Mbps() float64 {
	if s.Err != "" || s.Kind == KindPing || s.Dur < minRateDur {
		return 0
	}
	return max(float64(s.Bytes)*8/s.Dur.Seconds()/1e6, minRateMbps)
}

// State is a copy of what is known about one node: moving averages of its
// RTT in ms and its rate in Mbps, and its breaker.
type State struct {
	RTT, Rate Estimate
	OpenUntil time.Time
	Backoff   time.Duration // the breaker's last cooldown
	Health    Health
}

func (s State) Open(now time.Time) bool { return now.Before(s.OpenUntil) }

// Stats holds every node's estimates and breaker.
type Stats struct {
	mu    sync.Mutex
	nodes map[string]*entry
}

type entry struct {
	RTT     Estimate  `json:"rtt_ms"`
	Rate    Estimate  `json:"mbps"`
	Seen    time.Time `json:"seen"`
	breaker breaker
	health  Health
	samples []Sample
}

// Health is how a node's latest request or probe in this run ended. It is
// not persisted: after a restart every node is HealthUnknown until used.
type Health uint8

const (
	HealthUnknown Health = iota // not tried since start
	HealthUp                    // the latest attempt succeeded
	HealthDown                  // the latest attempt faulted or was denied
)

func (h *Health) note(result outcome) {
	switch result {
	case success:
		*h = HealthUp
	case failure, rejected:
		*h = HealthDown
	}
}

// NewStats keeps estimates for every node.
func NewStats() *Stats {
	return &Stats{nodes: map[string]*entry{}}
}

// Record folds a sample into the node's estimates and breaker.
func (s *Stats) Record(n *nodes.Node, smp Sample) {
	result := smp.outcome()
	smp.Node = n.ID
	if smp.Time.IsZero() {
		smp.Time = time.Now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entry(n)
	e.Seen = smp.Time
	e.health.note(result)
	e.samples = append(e.samples, smp)
	if len(e.samples) > recentLen {
		e.samples = e.samples[1:]
	}
	if e.breaker.record(result, smp.Time) {
		slog.Warn("breaker open", "node", n.Name, "until", e.breaker.until.Format(time.TimeOnly), "err", smp.Err)
	}
	if result != success {
		return
	}
	if smp.Kind == KindPing && smp.TTFB > 0 {
		e.RTT.Observe(float64(smp.TTFB)/float64(time.Millisecond), smp.Time)
	}
	if r := smp.Mbps(); r > 0 {
		e.Rate.Observe(r, smp.Time)
	}
}

// Healthy notes a successful request, resetting a closed or expired breaker without
// logging a sample: control traffic is too chatty to log.
func (s *Stats) Healthy(n *nodes.Node) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entry(n)
	e.health.note(success)
	e.breaker.record(success, time.Now())
}

// Health reports how n's latest attempt ended.
func (s *Stats) Health(n *nodes.Node) Health {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.nodes[n.ID]; e != nil {
		return e.health
	}
	return HealthUnknown
}

// State returns the node's estimates.
func (s *Stats) State(n *nodes.Node) State {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entry(n)
	return State{RTT: e.RTT, Rate: e.Rate, OpenUntil: e.breaker.until, Backoff: e.breaker.backoff, Health: e.health}
}

// Open reports whether n's breaker is open.
func (s *Stats) Open(n *nodes.Node, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.nodes[n.ID]
	return e != nil && now.Before(e.breaker.until)
}

// Recent returns n's latest samples, oldest first.
func (s *Stats) Recent(n *nodes.Node) []Sample {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.nodes[n.ID]; e != nil {
		return slices.Clone(e.samples)
	}
	return nil
}

func (s *Stats) entry(n *nodes.Node) *entry {
	if e := s.nodes[n.ID]; e != nil {
		return e
	}
	e := &entry{}
	s.nodes[n.ID] = e
	return e
}

// Persist restores estimates from path, then saves them every 5 min and on
// exit. Recent samples, which only the pane shows, start empty.
func (s *Stats) Persist(ctx context.Context, path string) {
	if err := s.Restore(path); err != nil {
		slog.Warn("could not restore estimates; starting fresh", "err", err)
	}
	tick := time.NewTicker(5 * time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
		if err := s.Save(path); err != nil {
			slog.Error("could not save estimates", "err", err)
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// Save writes estimates to path, dropping nodes unseen for 7 days.
func (s *Stats) Save(path string) error {
	s.mu.Lock()
	for id, e := range s.nodes {
		if time.Since(e.Seen) > keepVanished {
			delete(s.nodes, id)
		}
	}
	raw, err := json.Marshal(s.nodes)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Restore loads estimates saved by Save; a missing file is not an error.
func (s *Stats) Restore(path string) error {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return json.Unmarshal(raw, &s.nodes)
}

type outcome uint8

const (
	success outcome = iota
	failure
	rejected
	neutral
)

// breaker opens after 3 consecutive node faults, for 30 s doubling to 10 min.
// A definitive rejection opens it immediately. While open, all outcomes are
// ignored: concurrent requests and probes cannot shorten or extend cooldown.
// After expiry, a fault reopens it; a success resets it.
type breaker struct {
	fails   int
	backoff time.Duration
	until   time.Time
}

func (b *breaker) record(result outcome, now time.Time) (tripped bool) {
	if result == neutral || now.Before(b.until) {
		return false
	}
	if result == success {
		*b = breaker{}
		return false
	}
	if b.fails++; result != rejected && b.fails < 3 {
		return false
	}
	b.backoff = min(max(2*b.backoff, 30*time.Second), 10*time.Minute)
	b.until = now.Add(b.backoff)
	b.fails = 2
	return true
}
