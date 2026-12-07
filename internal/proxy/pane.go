package proxy

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/zhousiru/embolt/internal/view"
)

// What the pane shows of the media store. Nothing here names a host, a path
// or a token: only sizes, offsets and counts.

// Files shows the files the session key reads: the bytes held of each, where
// its players read, and how its main read fetches.
func (s *Server) Files(key string) []view.File {
	ra := s.ra
	ra.mu.Lock()
	defer ra.mu.Unlock()
	now := time.Now()
	out := []view.File{}
	for fk, f := range ra.files {
		if !strings.HasPrefix(fk, key+"\x00") {
			continue
		}
		c := f.c
		v := view.File{Size: c.total, Spans: c.spans(), Regions: []view.Region{}, Connections: len(f.workers)}
		for _, h := range f.heads {
			v.Regions = append(v.Regions, view.Region{At: h.reach, Ahead: c.run(h.reach, h.reach+maxWindowDisk), Playing: h.playing(now)})
		}
		slices.SortFunc(v.Regions, func(a, b view.Region) int { return cmp.Compare(a.At, b.At) })
		if t := f.probe; t != nil {
			v.Test = &view.Range{From: t.from, To: t.end + 1}
		}
		if f.play != nil && f.noStripe == f.play.Node() && now.Before(f.noStripeAt) {
			v.NoStripeUntil = f.noStripeAt
		}
		out = append(out, v)
	}
	return out
}

// spans merges the blocks held into runs, each in memory or on disk alone.
// It requires ra.mu.
func (c *content) spans() []view.Span {
	idx := make([]int64, 0, len(c.blocks))
	for i, b := range c.blocks {
		if !b.empty() {
			idx = append(idx, i)
		}
	}
	slices.Sort(idx)
	out := []view.Span{}
	add := func(from, to int64, disk bool) {
		if from >= to {
			return
		}
		if n := len(out); n > 0 && out[n-1].To == from && out[n-1].Disk == disk {
			out[n-1].To = to
			return
		}
		out = append(out, view.Span{From: from, To: to, Disk: disk})
	}
	for _, i := range idx {
		b := c.blocks[i]
		base, disk := i*blockSize, b.mem == nil
		add(base, base+b.p, disk)
		if b.lo < b.n && b.lo > b.p {
			add(base+b.lo, base+b.n, disk)
		}
	}
	return out
}

// Store shows the store's size and how ranged media requests were answered
// since start.
func (s *Server) Store() view.Store {
	ra := s.ra
	ra.mu.Lock()
	v := view.Store{MemoryBytes: ra.held, MemoryLimit: maxHeld, DiskBytes: ra.onDisk}
	if ra.dir != "" {
		v.DiskLimit = ra.budget
	}
	ra.mu.Unlock()
	v.Held, v.Upstream = s.answered.held.Load(), s.answered.upstream.Load()
	return v
}

// Links reports what the server's redirects showed: "none" seen yet,
// "shared" when a link resolved through one exit serves through others, or
// "bound" once the server is seen binding links to the exit that resolved
// them.
func (s *Server) Links() string {
	l := &s.links
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.bound >= boundAt:
		return "bound"
	case l.seen:
		return "shared"
	}
	return "none"
}
