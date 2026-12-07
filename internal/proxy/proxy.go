// Package proxy looks exactly like the Emby server. It sorts each request
// into the control or media lane and streams media through a read-ahead
// buffer that survives a node failing.
package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zhousiru/embolt/internal/cache"
	"github.com/zhousiru/embolt/internal/config"
	"github.com/zhousiru/embolt/internal/control"
	"github.com/zhousiru/embolt/internal/measure"
	"github.com/zhousiru/embolt/internal/nodes"
	"github.com/zhousiru/embolt/internal/profile"
)

// remotePrefix routes to a separate stream host learned from PlaybackInfo:
// /_embolt/{scheme}/{host}/{path}.
const remotePrefix = "/_embolt/"

type Server struct {
	cfg      *config.Store
	base     *url.URL
	origins  []string // spellings of the upstream origin, for stripping
	ctrl     *control.Controller
	stats    *measure.Stats
	cache    *cache.Cache
	profile  *profile.Store // used with profile: local
	catalog  *catalog
	ra       *readAhead
	links    links
	answered struct{ held, upstream atomic.Int64 } // ranged media requests, for the pane
	rp       *httputil.ReverseProxy
}

func New(cfg *config.Store, ctrl *control.Controller, stats *measure.Stats, c *cache.Cache, p *profile.Store) *Server {
	base := cfg.Load().Upstream.Base()
	s := &Server{
		cfg:     cfg,
		base:    base,
		origins: origins(base),
		ctrl:    ctrl,
		stats:   stats,
		cache:   c,
		profile: p,
		catalog: newCatalog(),
		links:   links{m: map[string]link{}},
	}
	first := cfg.Load()
	s.ra = newReadAhead(mediaDir(first), first.Media.CacheMB<<20)
	cfg.OnChange(func(c *config.Config) {
		if mediaDir(c) == "" {
			s.ra.setBudget(0)
		} else {
			s.ra.setBudget(c.Media.CacheMB << 20)
		}
	})
	s.rp = &httputil.ReverseProxy{
		Rewrite:        s.rewrite,
		Transport:      routeTransport{s},
		ModifyResponse: s.modifyResponse,
		ErrorHandler:   s.proxyError,
		FlushInterval:  100 * time.Millisecond,
	}
	return s
}

// route travels in the request context from ServeHTTP to the transport.
type route struct {
	lane     lane
	target   *url.URL // upstream base, or a stream host
	node     *nodes.Node
	play     *control.Stream // set for HLS segments, which retry once on another node
	cacheKey string
}

type routeKey struct{}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.ctrl.Touch()
	if s.local() && s.serveProfile(w, r) {
		return
	}
	r = s.resumePosterRequest(r)
	rt := &route{lane: s.classify(r), target: s.base}
	if rest, ok := strings.CutPrefix(r.URL.Path, remotePrefix); ok {
		scheme, rest, _ := strings.Cut(rest, "/")
		host, path, _ := strings.Cut(rest, "/")
		if scheme != "http" && scheme != "https" || !s.catalog.allowsHost(host) {
			http.NotFound(w, r)
			return
		}
		rt.target = &url.URL{Scheme: scheme, Host: host}
		r = r.Clone(r.Context())
		r.URL.Path, r.URL.RawPath = "/"+path, ""
		if rt.lane == laneControl && r.Method == http.MethodGet {
			rt.lane = laneStatic
		}
	}

	if rt.lane == laneStatic {
		s.serveStatic(w, r, rt.target)
		return
	}
	if rt.lane == laneControl {
		n, err := s.ctrl.Primary()
		if err != nil {
			http.Error(w, "embolt: "+err.Error(), http.StatusBadGateway)
			return
		}
		rt.node = n
		if r, err = keepBody(r); err != nil {
			http.Error(w, "embolt: "+err.Error(), http.StatusBadRequest)
			return
		}
		if cacheable(r) {
			rt.cacheKey = cache.Key(r)
			if s.cache.Serve(w, r, rt.cacheKey) {
				return
			}
		}
	} else {
		key, mbps := s.catalog.session(r)
		slog.Debug("media request", "path", r.URL.Path, "lane", rt.lane, "session", key, "bitrate_mbps", mbps)
		play, err := s.ctrl.Play(key, mbps)
		if err != nil {
			http.Error(w, "embolt: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer play.Release()
		rt.node = play.Node()
		if rt.lane == laneHLS && !strings.HasSuffix(strings.ToLower(r.URL.Path), ".m3u8") {
			rt.play = play
		}
	}
	s.rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), routeKey{}, rt)))
}

func routeOf(r *http.Request) *route { return r.Context().Value(routeKey{}).(*route) }

func (s *Server) rewrite(pr *httputil.ProxyRequest) {
	rt := routeOf(pr.In)
	pr.SetURL(rt.target)
	s.fixHeaders(pr.Out.Header, rt.target)
	if s.overlays(rt) {
		askPlain(pr.Out.Header)
	} else if reInfo.MatchString(pr.In.URL.Path) || reDetails.MatchString(pr.In.URL.Path) || rt.lane == laneHLS {
		pr.Out.Header.Del("Accept-Encoding") // bodies we rewrite must arrive plain
	}
}

// fixHeaders makes a player's request look like it was sent to the upstream:
// Origin and Referer name the upstream, and nothing reveals the client.
func (s *Server) fixHeaders(h http.Header, target *url.URL) {
	origin := target.Scheme + "://" + target.Host
	if h.Get("Origin") != "" {
		h.Set("Origin", origin)
	}
	if ref, err := url.Parse(h.Get("Referer")); err == nil && ref.Host != "" {
		h.Set("Referer", origin+ref.RequestURI())
	}
	for _, k := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip"} {
		h.Del(k)
	}
}

func (s *Server) modifyResponse(resp *http.Response) error {
	if apply, ok := resp.Request.Context().Value(pendingProfileReport{}).(func()); ok && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		apply()
	}

	rt := routeOf(resp.Request)
	if loc := resp.Header.Get("Location"); loc != "" {
		if rel, ok := s.stripOrigin(loc); ok {
			resp.Header.Set("Location", rel)
		}
	}
	path := resp.Request.URL.Path
	if s.overlays(rt) {
		if err := s.overlayAnswer(resp); err != nil {
			return err
		}
	}
	switch {
	case rt.cacheKey != "":
		s.cache.Store(rt.cacheKey, resp, query(resp.Request.URL, "tag") != "")
	case resp.Request.Method == http.MethodPost && reInfo.MatchString(path):
		return s.playbackInfo(resp, reInfo.FindStringSubmatch(path)[1])
	case resp.Request.Method == http.MethodGet && reDetails.MatchString(path):
		return s.itemDetails(resp)
	case rt.lane == laneHLS && strings.HasSuffix(strings.ToLower(path), ".m3u8"):
		return s.rewriteBody(resp)
	}
	return nil
}

// rewriteBody makes absolute upstream URLs in a playlist relative, so
// segments come back through the proxy.
func (s *Server) rewriteBody(resp *http.Response) error {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	resp.Body.Close()
	if err != nil {
		return err
	}
	for _, o := range s.origins {
		raw = bytes.ReplaceAll(raw, []byte(o), nil)
	}
	setBody(resp, raw)
	return nil
}

// setBody replaces a response body that was read and rewritten.
func setBody(resp *http.Response, raw []byte) {
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	resp.ContentLength = int64(len(raw))
	resp.Header.Set("Content-Length", strconv.Itoa(len(raw)))
}

func (s *Server) stripOrigin(raw string) (string, bool) {
	for _, o := range s.origins {
		if rest, ok := strings.CutPrefix(raw, o); ok && (rest == "" || rest[0] == '/' || rest[0] == '?') {
			return "/" + strings.TrimPrefix(rest, "/"), true
		}
	}
	return "", false
}

// origins lists how the upstream may spell its own origin, longest first.
func origins(u *url.URL) []string {
	o := []string{u.Scheme + "://" + u.Host}
	if p := u.Port(); p == "443" && u.Scheme == "https" || p == "80" && u.Scheme == "http" {
		o = append(o, u.Scheme+"://"+u.Hostname())
	} else if p == "" {
		port := map[string]string{"https": "443", "http": "80"}[u.Scheme]
		o = append([]string{u.Scheme + "://" + u.Host + ":" + port}, o...)
	}
	return o
}

func (s *Server) proxyError(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() == nil {
		slog.Debug("upstream request failed", "path", r.URL.Path, "err", measure.Redact(err))
	}
	w.WriteHeader(http.StatusBadGateway)
}

// routeTransport sends each request through its route's node: the control
// transport for API traffic, the media transport for video.
type routeTransport struct{ s *Server }

func (t routeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt := routeOf(req)
	resp, err := t.s.send(rt.node, req, rt.lane == laneControl)
	switch {
	case err == nil || req.Context().Err() != nil:
	case rt.play != nil:
		if alt := rt.play.Failover(rt.node); alt != nil {
			return t.s.send(alt, req, false)
		}
	case rt.lane == laneControl:
		return t.s.failoverControl(req, rt.node, err)
	}
	return resp, err
}

// controlAttempts caps the distinct nodes one control request may try.
const controlAttempts = 3

// failoverControl moves the primary off a node whose control request failed
// in transport, and sends the request again on the next quickest node while
// it can be replayed, so one bad exit does not surface as 502 to the player.
func (s *Server) failoverControl(req *http.Request, failed *nodes.Node, err error) (*http.Response, error) {
	tried := []*nodes.Node{failed}
	for len(tried) < controlAttempts {
		alt := s.ctrl.PrimaryFailed(tried...)
		if alt == nil || !replayable(req) {
			break
		}
		slog.Info("control request failed over", "path", req.URL.Path, "from", tried[len(tried)-1].Name,
			"to", alt.Name, "err", measure.Redact(err))
		retry, rerr := rewind(req)
		if rerr != nil {
			break
		}
		var resp *http.Response
		if resp, err = s.send(alt, retry, true); err == nil || req.Context().Err() != nil {
			return resp, err
		}
		tried = append(tried, alt)
	}
	if len(tried) == controlAttempts {
		s.ctrl.PrimaryFailed(tried...)
	}
	return nil, err
}

// replayCap is the largest control request body kept for a replay.
const replayCap = 1 << 20

// keepBody buffers a small control request body so the request can be sent
// again through another node.
func keepBody(r *http.Request) (*http.Request, error) {
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength <= 0 || r.ContentLength > replayCap || r.Header.Get("Upgrade") != "" {
		return r, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, replayCap+1))
	r.Body.Close()
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(raw)), nil }
	return r, nil
}

// replayable reports whether req can be sent again: it has no body, or one
// keepBody kept, and is not a protocol upgrade.
func replayable(req *http.Request) bool {
	return req.Header.Get("Upgrade") == "" && (req.Body == nil || req.Body == http.NoBody || req.GetBody != nil)
}

// rewind is a copy of req with a fresh body.
func rewind(req *http.Request) (*http.Request, error) {
	out := req.Clone(req.Context())
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		out.Body = body
	}
	return out, nil
}

// send performs one request on n. A transport error counts against the node;
// an upstream 5xx does not, and a request without a body retries it.
func (s *Server) send(n *nodes.Node, req *http.Request, control bool) (*http.Response, error) {
	tr := n.Media()
	if control {
		tr = n.Control()
	}
	do := func() (*http.Response, error) { return tr.RoundTrip(req) }
	var resp *http.Response
	var err error
	if (req.Body == nil || req.Body == http.NoBody) && req.Header.Get("Upgrade") == "" {
		resp, err = retry5xx(req.Context(), do)
	} else {
		resp, err = do()
	}
	s.observe(req.Context(), n, resp, err)
	return resp, err
}

// retry5xx sends once more, 2 s later, when the server answers 5xx: the
// server's fault, not the node's.
func retry5xx(ctx context.Context, do func() (*http.Response, error)) (*http.Response, error) {
	resp, err := do()
	if err != nil || resp.StatusCode < 500 {
		return resp, err
	}
	resp.Body.Close()
	select {
	case <-time.After(2 * time.Second):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return do()
}

// observe records one complete attempt. Receiving an HTTP response is not
// success: denials trip the breaker, other HTTP errors leave it unchanged.
func (s *Server) observe(ctx context.Context, n *nodes.Node, resp *http.Response, err error) {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return
	}
	switch {
	case err != nil:
		s.stats.Record(n, measure.Sample{Kind: measure.KindPassive, Err: measure.Redact(err)})
	case resp != nil && resp.StatusCode == http.StatusForbidden:
		s.stats.Record(n, measure.Sample{Kind: measure.KindPassive, HTTPStatus: resp.StatusCode, Err: "upstream answered 403 Forbidden"})
	case resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 400:
		s.stats.Healthy(n)
	}
}

// links caches where a redirect-fronted server sent a request, so seeks and
// failovers skip the front hop. A link resolved through one node is tried
// through the others too: many servers sign links for anyone who holds
// them. When a link that fresh is refused through another exit twice, the
// server binds links to the exit that resolved them, and from then on each
// node resolves its own.
type links struct {
	mu    sync.Mutex
	m     map[string]link // by node ID and media URL, and by media URL alone
	bound int             // fresh links another exit was refused
	seen  bool            // a redirect link was ever cached
}

type link struct {
	u       *url.URL
	by      string // the node that resolved it
	at      time.Time
	expires time.Time
}

const (
	linkTTL   = 10 * time.Minute
	freshLink = time.Minute // a link refused this young was not expired
	boundAt   = 2           // refusals of fresh links that show links are bound
)

func (l *links) get(n *nodes.Node, raw string) (link, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	keys := []string{n.ID + " " + raw}
	if l.bound < boundAt {
		keys = append(keys, raw)
	}
	for _, k := range keys {
		if lk, ok := l.m[k]; ok {
			if now.Before(lk.expires) {
				return lk, true
			}
			delete(l.m, k)
		}
	}
	return link{}, false
}

func (l *links) put(n *nodes.Node, raw string, u *url.URL) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.m) > catalogCap {
		clear(l.m)
	}
	now := time.Now()
	l.seen = true
	lk := link{u, n.ID, now, now.Add(linkTTL)}
	l.m[n.ID+" "+raw] = lk
	l.m[raw] = lk
}

// refused forgets a link upstream refused through n.
func (l *links) refused(n *nodes.Node, raw string, lk link) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range []string{n.ID + " " + raw, raw} {
		if o, ok := l.m[k]; ok && o.u.String() == lk.u.String() {
			delete(l.m, k)
		}
	}
	if lk.by != n.ID && time.Since(lk.at) < freshLink && l.bound < boundAt {
		if l.bound++; l.bound == boundAt {
			slog.Info("redirect links are bound to the exit that resolved them; each node resolves its own")
		}
	}
}
