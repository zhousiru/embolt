package control

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhousiru/embolt/internal/measure"
)

// A node whose latest attempt failed is not chosen as primary over one that
// answered, however quick its old estimates make it look; a node not tried
// yet comes between them.
func TestPrimaryPrefersNodesThatAnswer(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {100}, "b": {20}})
	c.stats.Record(n["a"], measure.Sample{Kind: measure.KindPassive, Err: "TLS handshake timeout"})
	if p, _ := c.Primary(); p != n["b"] {
		t.Fatalf("primary %v, want b: a just failed", p)
	}
	c.stats.Record(n["b"], measure.Sample{Kind: measure.KindPassive, Err: "EOF"})
	if alt := c.PrimaryFailed(n["b"]); alt != n["c"] {
		t.Fatalf("after b failed: %v, want c, not tried yet, over a, which failed", alt)
	}
}

// A primary that failed its latest attempt gives way at the next ping round
// to a node that answered, even while something plays.
func TestReconsiderLeavesAFailedPrimary(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {100}, "b": {20}})
	if p, _ := c.Primary(); p != n["a"] {
		t.Fatalf("primary %v, want a", p)
	}
	c.Play("tv/1", 10)
	c.stats.Record(n["a"], measure.Sample{Kind: measure.KindPing, Err: "i/o timeout"})
	c.reconsiderPrimary()
	if c.primary != n["b"] {
		t.Fatalf("primary %v, want b", c.primary)
	}
}

// Media follows the same rule: play start and failover skip a node whose
// latest attempt failed, however fast it once was.
func TestMediaPrefersNodesThatAnswer(t *testing.T) {
	c, n := testController(t, map[string][]float64{"a": {100}, "b": {20}, "c": {50}})
	c.stats.Record(n["a"], measure.Sample{Kind: measure.KindPassive, Err: "stall"})
	p, err := c.Play("tv/1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if p.Node() != n["c"] {
		t.Fatalf("media node %v, want c: a just stalled", p.Node())
	}
	c.stats.Record(n["b"], measure.Sample{Kind: measure.KindPassive, Err: "stall"})
	if alt := p.Failover(n["c"]); alt != n["a"] {
		// a and b both failed last; a is faster.
		t.Fatalf("failover %v, want a", alt)
	}
	c.stats.Healthy(n["b"])
	if alt := p.Failover(n["c"]); alt != n["b"] {
		t.Fatalf("failover %v, want b: it answered since, a did not", alt)
	}
}

// TestPingDenialNeedsAnotherAnswer blames a node for a 403 to its ping only
// when another node's ping in the round was answered.
func TestPingDenialNeedsAnotherAnswer(t *testing.T) {
	for _, c := range []struct {
		name     string
		allowed  bool // after the first request
		wantOpen int
	}{{"refused for every node", false, 0}, {"refused for one node", true, 1}} {
		t.Run(c.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) > 1 && c.allowed {
					return
				}
				w.WriteHeader(http.StatusForbidden)
			}))
			defer upstream.Close()
			ctrl, n := testController(t, nil)
			ctrl.base, _ = url.Parse(upstream.URL)
			ctrl.pingAll(t.Context())
			open := 0
			for _, node := range n {
				if ctrl.stats.Open(node, time.Now()) {
					open++
				}
			}
			if open != c.wantOpen {
				t.Errorf("open breakers %d, want %d", open, c.wantOpen)
			}
		})
	}
}
