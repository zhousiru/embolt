package measure

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zhousiru/embolt/internal/nodes"
)

// Ping times a request to the server's /System/Ping on a warm connection:
// the first request opens it (and checks liveness), the second is the RTT.
// It never touches sessions or watch history.
func Ping(ctx context.Context, n *nodes.Node, base *url.URL) (Sample, error) {
	u := base.JoinPath("System/Ping").String()
	var ttfb time.Duration
	for range 2 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return Sample{}, err
		}
		start := time.Now()
		resp, err := n.Control().RoundTrip(req)
		if err != nil {
			return fault(ctx, KindPing, err)
		}
		ttfb = time.Since(start)
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			return Sample{Kind: KindPing, HTTPStatus: resp.StatusCode, Err: fmt.Sprintf("upstream answered %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))}, nil
		}
	}
	return Sample{Kind: KindPing, TTFB: ttfb}, nil
}

// traceURL answers with the address it is asked from, as "ip=".
const traceURL = "https://1.1.1.1/cdn-cgi/trace"

// Exit asks Cloudflare for n's exit IP.
func Exit(ctx context.Context, n *nodes.Node) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, traceURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := n.Control().RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if err != nil {
		return "", err
	}
	return parseTrace(string(raw))
}

func parseTrace(body string) (string, error) {
	for line := range strings.Lines(body) {
		if ip, ok := strings.CutPrefix(strings.TrimSpace(line), "ip="); ok && ip != "" {
			return ip, nil
		}
	}
	return "", errors.New("the trace names no IP")
}

// fault turns a transport error into a node-fault sample, unless the probe
// was cancelled from our side.
func fault(ctx context.Context, kind Kind, err error) (Sample, error) {
	if ctx.Err() != nil {
		return Sample{}, ctx.Err()
	}
	return Sample{Kind: kind, Err: Redact(err)}, nil
}

// Redact describes err without the request URL, which may carry a token.
func Redact(err error) string {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	return err.Error()
}
