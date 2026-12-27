package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
)

// A final 403 says the server refuses a request. It may refuse the node's
// exit IP, or the request itself: an expired stream ticket, a revoked
// session, an account limit, an endpoint the user may not call. Only
// another node tells them apart, so every lane follows one rule: a 403
// counts against a node only once another node is allowed the same
// request. Refused on denyNodes distinct nodes, the request itself is
// refused: no node is blamed, and for refusedTTL the same request tries only
// one node. A media request is then sent again with a new stream ticket if
// Embolt can get one (ticket.go); else the player gets the 403. A file's
// request that a node was allowed and is now refused needs no other node's
// word when its ticket can be renewed: the server revoked the ticket.

const (
	denyNodes  = 2
	refusedTTL = 2 * time.Minute
)

// errRefused ends a media read the server refuses on every node tried.
var errRefused = errors.New("upstream refused the request on every node tried")

// errDenied ends one refused on a node, with no other node able to answer:
// whose fault it is stays open.
var errDenied = errors.New("upstream answered 403 Forbidden, and no other node could confirm it")

// denials are the nodes that one request was refused on, not yet judged.
type denials struct{ nodes []*nodes.Node }

// add records a refusal on n and reports whether the request itself is
// refused: denied on denyNodes distinct nodes.
func (d *denials) add(n *nodes.Node) bool {
	if !slices.Contains(d.nodes, n) {
		d.nodes = append(d.nodes, n)
	}
	return len(d.nodes) >= denyNodes
}

// allowed judges the refusals once ok, another node, was allowed the request:
// each refusing node is denied, and trips its breaker.
func (s *Server) allowed(d *denials, ok *nodes.Node) {
	for _, n := range d.nodes {
		if n != ok {
			s.deny(n)
		}
	}
	d.nodes = nil
}

// deny counts a confirmed denial against n.
func (s *Server) deny(n *nodes.Node) {
	s.stats.Record(n, measure.Sample{Kind: measure.KindPassive, HTTPStatus: http.StatusForbidden, Err: "upstream answered 403 Forbidden"})
}

// refusedOn logs a request the server refused whatever the node, and
// remembers it.
// A request refused again within refusedTTL logs at debug: players retry.
func (s *Server) refusedOn(d *denials, key, session, phase string) {
	names := make([]string, len(d.nodes))
	for i, n := range d.nodes {
		names[i] = n.Name
	}
	level := slog.LevelWarn
	if s.refused.has(key) {
		level = slog.LevelDebug
	}
	attrs := []any{"phase", phase, "nodes", strings.Join(names, ", ")}
	if session != "" {
		attrs = append([]any{"session", session}, attrs...)
	}
	slog.Log(context.Background(), level, "request refused by the server", attrs...)
	s.refused.add(key)
	d.nodes = nil
}

// refusals remembers requests the server refused on every node tried.
type refusals struct {
	mu sync.Mutex
	m  map[string]time.Time
}

func (r *refusals) add(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil || len(r.m) > catalogCap {
		r.m = map[string]time.Time{}
	}
	r.m[key] = time.Now().Add(refusedTTL)
}

// has reports whether key was refused within refusedTTL.
func (r *refusals) has(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	until, ok := r.m[key]
	if ok && time.Now().After(until) {
		delete(r.m, key)
		return false
	}
	return ok
}

func (r *refusals) forget(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.m, key)
}

// requestKey names a request for refusals: its method and URL, which
// carry the stream ticket or the API call; the Range does not matter.
func requestKey(r *http.Request) string { return r.Method + " " + r.URL.String() }

// confirmDenial judges a 403 to a replayable control or HLS request by
// sending it once more on another node. Allowed there, the first node is
// denied and the other's answer goes to the player; refused there too, the
// request itself is refused and the first answer goes to the player.
func (s *Server) confirmDenial(req *http.Request, rt *route, resp *http.Response) (*http.Response, error) {
	key := requestKey(req)
	if s.refused.has(key) || !replayable(req) {
		return resp, nil
	}
	var alt *nodes.Node
	if rt.play != nil {
		alt = rt.play.Failover(rt.node)
	} else {
		alt = s.ctrl.Spare(rt.node)
	}
	if alt == nil {
		return resp, nil
	}
	retry, err := rewind(req)
	if err != nil {
		return resp, nil
	}
	got, err := s.send(alt, rt.reaching(alt, retry), rt.lane == laneControl)
	switch {
	case err != nil:
		return resp, nil
	case got.StatusCode == http.StatusForbidden:
		got.Body.Close()
		phase := "control"
		if rt.play != nil {
			phase = "hls"
		}
		d := denials{nodes: []*nodes.Node{rt.node, alt}}
		s.refusedOn(&d, key, "", phase)
		return resp, nil
	case got.StatusCode < 400:
		resp.Body.Close()
		s.deny(rt.node)
		if rt.play == nil {
			s.ctrl.PrimaryFailed(rt.node)
		}
		return got, nil
	default: // another answer: neither node is at fault
		got.Body.Close()
		return resp, nil
	}
}
