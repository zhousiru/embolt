package proxy

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// The store keeps the bytes of every media file read lately, apart from the
// connections that read them: a player that seeks back, or returns to a
// file, finds what was fetched before, and a fetch skips what is held.
//
// A file's bytes sit in blocks of 1 MiB at fixed offsets. A block holds at
// most two runs: one from its start, and one from where a fetch began
// inside it, as a seek does; the first grows into the second and they
// merge. A fetch starts where a run ends, or anywhere in a block that holds
// nothing, so a block never holds more than two runs. A full block is copied to a disk cache,
// when there is one; memory holds what is read ahead of players and the
// latest played, and gives way to newer bytes first where a copy is on
// disk, then behind every player.
//
// Bytes held are served to a request only when the request's credential
// was served this version of the file by upstream: the cache never answers
// a request upstream would refuse.

const (
	blockSize = 1 << 20
	segBlocks = 64        // blocks per disk segment file
	maxHeld   = 512 << 20 // bytes held in memory by every file together
	authTTL   = 12 * time.Hour
	indexName = "index.json"
)

var (
	diskBytes = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "embolt_media_cache_bytes",
		Help: "Bytes of media held in the disk cache.",
	})
	blocks = sync.Pool{New: func() any { return new([blockSize]byte) }}
)

// content is one version of one media file: its answer and the bytes held.
// Everything in it is guarded by ra.mu.
type content struct {
	ra        *readAhead
	key       string
	id        string // the disk directory: a hash of key
	total     int64  // -1 until an answer
	validator string
	header    http.Header          // end-to-end headers of an answer
	auth      map[string]time.Time // credential hashes upstream served, and when
	blocks    map[int64]*block
	segs      map[int64]*segment
	files     int       // session files reading it
	used      time.Time // last read or written
	gen       int       // bumps when its bytes are dropped for another version
	opening   int       // requests asking upstream for a first answer
	dirty     bool      // its index needs saving
	wake      chan struct{}
}

// block holds [0, p) and [lo, n) of itself, p <= lo <= n. When the runs
// meet, or the block holds one run from its start, p == lo == n.
type block struct {
	mem   *[blockSize]byte // nil while only on disk
	p     int64
	lo, n int64
	disk  bool // a full copy is on disk
	dirty bool // full, waiting for its copy to disk
	used  time.Time
}

// segment is one disk file of segBlocks blocks.
type segment struct {
	path   string
	f      *os.File
	busy   int  // reads and writes in flight
	doomed bool // evicted: removed once no longer busy
}

func contentID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:12])
}

func (ra *readAhead) content(key string) *content {
	c := ra.contents[key]
	if c == nil {
		c = newContent(ra, key)
		ra.contents[key] = c
	}
	return c
}

func newContent(ra *readAhead, key string) *content {
	return &content{ra: ra, key: key, id: contentID(key), total: -1, auth: map[string]time.Time{},
		blocks: map[int64]*block{}, segs: map[int64]*segment{}, used: time.Now(), wake: make(chan struct{})}
}

func (c *content) notify() {
	close(c.wake)
	c.wake = make(chan struct{})
}

func (c *content) known() bool { return c.total >= 0 }

// blockLen is the length of block i: blockSize, or less for the file's last.
func (c *content) blockLen(i int64) int64 {
	if c.total < 0 {
		return blockSize
	}
	return min(blockSize, c.total-i*blockSize)
}

func (c *content) full(i int64, b *block) bool { return b.p >= c.blockLen(i) }

// empty reports whether b holds nothing.
func (b *block) empty() bool { return b.p == 0 && b.lo == b.n }

// heldTo returns the end of the run of b that holds off, or -1.
func (b *block) heldTo(off int64) int64 {
	switch {
	case off < b.p:
		return b.p
	case b.lo <= off && off < b.n:
		return b.n
	}
	return -1
}

// present reports whether the byte at pos is held.
func (c *content) present(pos int64) bool {
	b := c.blocks[pos/blockSize]
	return b != nil && b.heldTo(pos%blockSize) >= 0
}

// run returns the end of the bytes held from pos onward, looking no further
// than limit: pos itself if it is not held.
func (c *content) run(pos, limit int64) int64 {
	for pos < limit {
		i := pos / blockSize
		b := c.blocks[i]
		if b == nil {
			return pos
		}
		end := b.heldTo(pos % blockSize)
		if end < 0 {
			return pos
		}
		pos = i*blockSize + end
		if end < c.blockLen(i) {
			return min(pos, limit)
		}
	}
	return min(pos, limit)
}

// gapAt returns where a fetch for the byte at pos, which is not held, must
// start: where the run before it in its block ends, or pos itself in a
// block that holds nothing.
func (c *content) gapAt(pos int64) int64 {
	i, off := pos/blockSize, pos%blockSize
	b := c.blocks[i]
	switch {
	case b == nil || b.empty():
		return pos
	case off < b.lo:
		return i*blockSize + b.p
	default:
		return i*blockSize + b.n
	}
}

// nextHeld returns the first byte held at or after pos, which a fetch from
// pos stops at, looking no further than limit.
func (c *content) nextHeld(pos, limit int64) int64 {
	if c.present(pos) {
		return pos
	}
	i, off := pos/blockSize, pos%blockSize
	if b := c.blocks[i]; b != nil && off < b.lo && b.lo < b.n {
		return min(limit, i*blockSize+b.lo)
	}
	for i++; i*blockSize < limit; i++ {
		if b := c.blocks[i]; b != nil && !b.empty() {
			if b.p > 0 {
				return i * blockSize
			}
			return min(limit, i*blockSize+b.lo)
		}
	}
	return limit
}

// write stores b, read from upstream at pos. Only bytes that extend a run,
// or begin one in an empty block, are kept: it returns how many of b's first
// bytes were, and stops at the first that is held already.
// store writes b at pos past the bytes already held, and returns how far
// from pos the file is now held: pos+len(b) unless a write was refused.
// Requires ra.mu.
func (c *content) store(pos int64, b []byte) int64 {
	start, end := pos, pos+int64(len(b))
	for pos < end {
		if pos = c.run(pos, end); pos >= end {
			break
		}
		k := c.write(pos, b[pos-start:])
		if k == 0 {
			break
		}
		pos += int64(k)
	}
	return pos
}

func (c *content) write(pos int64, b []byte) int {
	written := 0
	now := time.Now()
	for len(b) > 0 {
		i, off := pos/blockSize, pos%blockSize
		size := c.blockLen(i)
		if off >= size {
			break
		}
		blk := c.blocks[i]
		if blk == nil {
			blk = &block{}
			c.blocks[i] = blk
		}
		if blk.empty() && blk.mem == nil {
			blk.lo, blk.n = off, off
		}
		var limit int64
		switch {
		case off == blk.n:
			limit = size
		case off == blk.p && blk.p < blk.lo:
			limit = blk.lo
		default:
			limit = -1
		}
		if limit < 0 || blk.mem == nil && blk.disk {
			break
		}
		if blk.mem == nil {
			blk.mem = blocks.Get().(*[blockSize]byte)
			c.ra.hold(blockSize)
		}
		n := int64(copy(blk.mem[off:limit], b))
		if off == blk.n {
			blk.n += n
		} else {
			blk.p += n
		}
		if blk.p == blk.lo { // the runs met, or there is one from the start
			blk.p, blk.lo = blk.n, blk.n
		}
		blk.used = now
		b = b[n:]
		pos += n
		written += int(n)
		if c.full(i, blk) {
			c.ra.persist(c, i, blk)
		}
	}
	if written > 0 {
		c.used = now
		c.notify()
	}
	return written
}

// view returns the held bytes at pos, up to last and within one block: a
// slice of memory, or where they sit on disk. n is 0 when pos is not held.
func (c *content) view(pos, last int64) (mem []byte, seg *segment, at int64, n int64) {
	i, off := pos/blockSize, pos%blockSize
	b := c.blocks[i]
	if b == nil {
		return nil, nil, 0, 0
	}
	end := b.heldTo(off)
	if end < 0 {
		return nil, nil, 0, 0
	}
	n = end - off
	if last >= 0 {
		n = min(n, last-pos+1)
	}
	n = min(n, chunkSize)
	now := time.Now()
	b.used, c.used = now, now
	if b.mem != nil {
		return b.mem[off : off+n], nil, 0, n
	}
	if seg = c.segment(i / segBlocks); seg == nil {
		return nil, nil, 0, 0
	}
	return nil, seg, (i%segBlocks)*blockSize + off, n
}

// answered records an answer from upstream. An answer for another version
// drops what is held of the old, and reports so.
func (c *content) answered(header http.Header, total int64, validator string) (changed bool) {
	if c.known() && (c.total != total || c.validator != validator) {
		c.purge()
		changed = true
	}
	c.total, c.validator, c.header = total, validator, header
	c.dirty = true
	c.notify()
	return changed
}

// purge drops every byte held, in memory and on disk.
func (c *content) purge() {
	for i, b := range c.blocks {
		c.dropBlock(i, b)
	}
	for si := range c.segs {
		c.dropSegment(si)
	}
	c.total, c.validator, c.header = -1, "", nil
	clear(c.auth)
	c.gen++
	c.dirty = true
	c.notify()
}

// dropBlock releases a block's memory and its place on disk.
func (c *content) dropBlock(i int64, b *block) {
	if b.mem != nil {
		blocks.Put(b.mem)
		b.mem = nil
		c.ra.hold(-blockSize)
	}
	if b.disk {
		b.disk = false
		c.ra.onDisk -= c.blockLen(i)
	}
	b.p, b.lo, b.n, b.dirty = 0, 0, 0, false
	delete(c.blocks, i)
}

// freeMem releases a block's memory; a block with no copy on disk goes.
func (c *content) freeMem(i int64, b *block) {
	if !b.disk {
		c.dropBlock(i, b)
		return
	}
	blocks.Put(b.mem)
	b.mem = nil
	c.ra.hold(-blockSize)
}

// authorize records that upstream served this version to a credential.
func (c *content) authorize(cred string) { c.auth[cred] = time.Now(); c.dirty = true }

// deauthorize withdraws every credential's right to the held bytes: the
// server refused the request they were served on.
func (c *content) deauthorize() {
	if len(c.auth) > 0 {
		clear(c.auth)
		c.dirty = true
	}
}

// authorized reports whether held bytes may answer a request with cred.
func (c *content) authorized(cred string) bool {
	at, ok := c.auth[cred]
	return ok && time.Since(at) < authTTL
}

// holds reports whether the content is the version a request wants.
// If-Match names it by "*" or a list of strong ETags; If-Range by its strong
// ETag or its Last-Modified date (RFC 9110, 13.1).
func (c *content) holds(want versions) bool {
	etag := c.header.Get("ETag")
	strong := etag != "" && !strings.HasPrefix(etag, "W/")
	if want.ifMatch != "" && want.ifMatch != "*" &&
		!(strong && slices.ContainsFunc(strings.Split(want.ifMatch, ","), func(t string) bool { return strings.TrimSpace(t) == etag })) {
		return false
	}
	return want.ifRange == "" || strong && want.ifRange == etag || want.ifRange == c.header.Get("Last-Modified")
}

// credential is a hash of whatever authenticates a player's request: Emby
// takes a token in the query, in its own headers, or in Authorization.
func credential(r *http.Request) string {
	var tok string
	for k, v := range r.URL.Query() {
		if lk := strings.ToLower(k); (lk == "api_key" || lk == "x-emby-token" || lk == "x-mediabrowser-token") && len(v) > 0 {
			tok = v[0]
		}
	}
	for _, h := range []string{"X-Emby-Token", "X-MediaBrowser-Token"} {
		tok = cmp.Or(tok, r.Header.Get(h))
	}
	for _, h := range []string{"X-Emby-Authorization", "Authorization"} {
		if v := r.Header.Get(h); tok == "" && v != "" {
			if _, rest, ok := strings.Cut(v, `Token="`); ok {
				tok, _, _ = strings.Cut(rest, `"`)
			} else {
				tok = v
			}
		}
	}
	sum := sha256.Sum256([]byte("embolt\x00" + tok))
	return hex.EncodeToString(sum[:16])
}

func (ra *readAhead) hold(n int64) {
	ra.held += n
	heldBytes.Set(float64(ra.held))
}

// evict frees memory until the read-aheads hold at most maxHeld, and reports
// whether they do. It frees first what no file reads, least recently used;
// then what lies outside every player's read-ahead, the same way; then read-
// ahead with a copy on disk, farthest first. It never frees the bytes about
// to be played, read-ahead with no copy, nor a block a fetch is filling.
func (ra *readAhead) evict() bool {
	if ra.held < maxHeld {
		return true
	}
	type cand struct {
		c    *content
		i    int64
		b    *block
		rank int   // lower goes first
		key  int64 // then lower first
	}
	var cands []cand
	now := time.Now()
	for _, c := range ra.contents {
		var regions []region
		if c.files > 0 {
			regions = ra.regions(c, now)
		}
		for i, b := range c.blocks {
			if b.mem == nil || b.dirty || !c.full(i, b) && ra.filling(c, i) {
				continue
			}
			k := cand{c: c, i: i, b: b, key: b.used.UnixNano()}
			if len(regions) > 0 {
				k.rank = 1
			}
			start, end := i*blockSize, i*blockSize+blockSize
			for _, rg := range regions {
				if start >= rg.to || end <= rg.from {
					continue
				}
				if start < rg.near || !b.disk {
					k.rank = -1 // kept
					break
				}
				k.rank, k.key = 2, min(k.key, -(start-rg.from)) // read-ahead on disk: farthest first
			}
			if k.rank >= 0 {
				cands = append(cands, k)
			}
		}
	}
	slices.SortFunc(cands, func(a, b cand) int { return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(a.key, b.key)) })
	before := ra.held
	for _, k := range cands {
		if ra.held < maxHeld-maxHeld/16 {
			break
		}
		k.c.freeMem(k.i, k.b)
	}
	if ra.held >= maxHeld && ra.quiet.ok("memory full", time.Minute) {
		// What stays is read-ahead with no copy on disk, or bytes being written.
		slog.Warn("media cache: memory full; downloads wait", "memory_mb", ra.held>>20,
			"freed_mb", (before-ra.held)>>20, "disk_mb", ra.onDisk>>20)
	}
	return ra.held < maxHeld
}

// region is a stretch of a file being played: from a reader's position,
// the bytes up to near must stay, and up to to are its read-ahead.
type region struct{ from, near, to int64 }

// regions lists the stretches of c that players need: each reader's next
// bytes, and each head's read-ahead.
func (ra *readAhead) regions(c *content, now time.Time) []region {
	var out []region
	for _, f := range ra.files {
		if f.c != c {
			continue
		}
		for _, h := range f.heads {
			for rd := range h.readers {
				out = append(out, region{rd.pos, rd.pos + minAhead, rd.pos + minAhead})
			}
			if h.playing(now) {
				out = append(out, region{h.reach, h.reach + minAhead, h.reach + h.target()})
			}
		}
	}
	return out
}

// filling reports whether a fetch is writing block i of c.
func (ra *readAhead) filling(c *content, i int64) bool {
	for _, f := range ra.files {
		if f.c != c {
			continue
		}
		for w := range f.workers {
			if w.off/blockSize == i {
				return true
			}
		}
	}
	return false
}

// The disk cache.

// blockRef is a full block waiting for its copy to disk.
type blockRef struct {
	c   *content
	i   int64
	b   *block
	gen int
}

// persist queues a full block for the disk, when there is one.
func (ra *readAhead) persist(c *content, i int64, b *block) {
	if ra.dir == "" || ra.budget <= 0 || b.disk || b.dirty || c.validator == "" {
		return
	}
	select {
	case ra.writes <- blockRef{c, i, b, c.gen}:
		b.dirty = true
	default: // the disk is behind: the block stays in memory only
		if ra.quiet.ok("disk behind", time.Minute) {
			slog.Warn("media cache: disk behind; blocks kept in memory only", "queued", len(ra.writes),
				"memory_mb", ra.held>>20, "disk_mb", ra.onDisk>>20)
		}
	}
}

// throttle lets a repeating condition log once per interval.
type throttle struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (t *throttle) ok(key string, every time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if now.Sub(t.last[key]) < every {
		return false
	}
	if t.last == nil {
		t.last = map[string]time.Time{}
	}
	t.last[key] = now
	return true
}

// segment returns c's segment si, opening its file; nil without a disk.
func (c *content) segment(si int64) *segment {
	if s := c.segs[si]; s != nil {
		return s
	}
	ra := c.ra
	if ra.dir == "" {
		return nil
	}
	dir := filepath.Join(ra.dir, c.id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	path := filepath.Join(dir, strconv.FormatInt(si, 10)+".bin")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		slog.Warn("media cache: cannot open a segment", "err", err)
		return nil
	}
	s := &segment{path: path, f: f}
	c.segs[si] = s
	return s
}

// dropSegment forgets segment si's blocks on disk and removes its file
// once no read or write uses it.
func (c *content) dropSegment(si int64) {
	for i := si * segBlocks; i < (si+1)*segBlocks; i++ {
		if b := c.blocks[i]; b != nil && b.disk {
			b.disk = false
			c.ra.onDisk -= c.blockLen(i)
			if b.mem == nil {
				c.dropBlock(i, b)
			}
		}
	}
	if s := c.segs[si]; s != nil {
		delete(c.segs, si)
		s.doomed = true
		// Renamed at once, so a new segment at its place starts afresh.
		gone := s.path + ".del-" + strconv.FormatUint(rand.Uint64(), 36)
		if os.Rename(s.path, gone) == nil {
			s.path = gone
		}
		s.release()
	}
	c.dirty = true
	diskBytes.Set(float64(c.ra.onDisk))
}

// release closes and removes a doomed segment that nothing uses. Requires ra.mu.
func (s *segment) release() {
	if s.doomed && s.busy == 0 && s.f != nil {
		s.f.Close()
		os.Remove(s.path)
		s.f = nil
	}
}

// writer copies full blocks to disk, one at a time, outside the lock.
func (ra *readAhead) writer(ctx context.Context) {
	buf := new([blockSize]byte)
	for {
		var ref blockRef
		select {
		case <-ctx.Done():
			return
		case ref = <-ra.writes:
		}
		ra.mu.Lock()
		c, b := ref.c, ref.b
		if c.gen != ref.gen || c.blocks[ref.i] != b || !b.dirty || b.mem == nil {
			b.dirty = false
			ra.mu.Unlock()
			continue
		}
		seg := c.segment(ref.i / segBlocks)
		if seg == nil {
			b.dirty = false
			ra.mu.Unlock()
			continue
		}
		n := c.blockLen(ref.i)
		copy(buf[:n], b.mem[:n])
		seg.busy++
		ra.mu.Unlock()

		_, err := seg.f.WriteAt(buf[:n], (ref.i%segBlocks)*blockSize)

		ra.mu.Lock()
		seg.busy--
		seg.release()
		b.dirty = false
		switch {
		case err != nil:
			slog.Warn("media cache: write failed", "err", err)
		case c.gen == ref.gen && c.blocks[ref.i] == b && c.segs[ref.i/segBlocks] == seg:
			b.disk = true
			ra.onDisk += n
			c.dirty = true
			diskBytes.Set(float64(ra.onDisk))
			ra.trimDisk()
		}
		ra.mu.Unlock()
	}
}

// trimDisk keeps the disk cache within its budget: it drops whole files no
// session reads, least recently used first, then the segments of the files
// being read that lie farthest from every player.
func (ra *readAhead) trimDisk() {
	now := time.Now()
	for ra.onDisk > ra.budget {
		var idle *content
		for _, c := range ra.contents {
			if c.files == 0 && len(c.segs) > 0 && (idle == nil || c.used.Before(idle.used)) {
				idle = c
			}
		}
		if idle != nil {
			for si := range idle.segs {
				idle.dropSegment(si)
			}
			continue
		}
		var victim *content
		var vseg, vdist int64 = 0, -1
		for _, c := range ra.contents {
			regions := ra.regions(c, now)
			for si := range c.segs {
				if d := segDistance(si, regions); d > vdist {
					victim, vseg, vdist = c, si, d
				}
			}
		}
		if victim == nil {
			return
		}
		victim.dropSegment(vseg)
	}
}

// segDistance ranks a segment for eviction from the disk: -1 while a
// player's read-ahead needs it; else the higher, the sooner it goes. What
// lies behind every player goes before what lies ahead, and the farther
// the sooner.
func segDistance(si int64, regions []region) int64 {
	start, end := si*segBlocks*blockSize, (si+1)*segBlocks*blockSize
	d := int64(1) << 62
	for _, rg := range regions {
		switch {
		case start < rg.to && end > rg.from:
			return -1
		case end <= rg.from:
			d = min(d, rg.from-end+1<<50)
		default:
			d = min(d, start-rg.to)
		}
	}
	return d
}

// index is what the disk keeps of a content between runs.
type index struct {
	Key       string               `json:"key"`
	Total     int64                `json:"total"`
	Validator string               `json:"validator"`
	Header    http.Header          `json:"header"`
	Auth      map[string]time.Time `json:"auth"`
	Used      time.Time            `json:"used"`
	Blocks    [][2]int64           `json:"blocks"` // runs of blocks on disk: [first, end)
}

// saveIndexes writes the index of every content that changed. Requires
// ra.mu; it writes the files after releasing it.
func (ra *readAhead) saveIndexes() {
	if ra.dir == "" {
		return
	}
	type job struct {
		dir string
		raw []byte // nil: remove the content's directory
	}
	var jobs []job
	for key, c := range ra.contents {
		if !c.dirty {
			continue
		}
		c.dirty = false
		dir := filepath.Join(ra.dir, c.id)
		var runs [][2]int64
		ids := slices.Sorted(func(yield func(int64) bool) {
			for i, b := range c.blocks {
				if b.disk && !yield(i) {
					return
				}
			}
		})
		for _, i := range ids {
			if n := len(runs); n > 0 && runs[n-1][1] == i {
				runs[n-1][1]++
			} else {
				runs = append(runs, [2]int64{i, i + 1})
			}
		}
		if len(runs) == 0 {
			if len(c.segs) == 0 {
				jobs = append(jobs, job{dir, nil})
			}
			if c.files == 0 && len(c.blocks) == 0 {
				delete(ra.contents, key)
			}
			continue
		}
		raw, _ := json.Marshal(index{Key: c.key, Total: c.total, Validator: c.validator, Header: c.header,
			Auth: c.auth, Used: c.used, Blocks: runs})
		jobs = append(jobs, job{dir, raw})
	}
	if len(jobs) == 0 {
		return
	}
	ra.mu.Unlock()
	defer ra.mu.Lock()
	for _, j := range jobs {
		if j.raw == nil {
			os.Remove(filepath.Join(j.dir, indexName))
			os.Remove(j.dir) // only if empty
			continue
		}
		tmp := filepath.Join(j.dir, indexName+".tmp")
		if os.WriteFile(tmp, j.raw, 0o600) == nil {
			os.Rename(tmp, filepath.Join(j.dir, indexName))
		}
	}
}

// load restores the disk cache of an earlier run.
func (ra *readAhead) load() {
	entries, err := os.ReadDir(ra.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(ra.dir, e.Name())
		if err := ra.loadOne(dir); err != nil {
			slog.Info("media cache: dropping an unreadable entry", "dir", e.Name(), "err", err)
			os.RemoveAll(dir)
		}
	}
	diskBytes.Set(float64(ra.onDisk))
	ra.trimDisk()
}

func (ra *readAhead) loadOne(dir string) error {
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		if strings.Contains(f.Name(), ".del-") || strings.HasSuffix(f.Name(), ".tmp") {
			os.Remove(filepath.Join(dir, f.Name()))
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, indexName))
	if err != nil {
		return err
	}
	var ix index
	if err := json.Unmarshal(raw, &ix); err != nil {
		return err
	}
	if ix.Key == "" || ix.Total <= 0 || ix.Validator == "" || contentID(ix.Key) != filepath.Base(dir) {
		return errors.New("incomplete index")
	}
	c := newContent(ra, ix.Key)
	c.total, c.validator, c.header, c.used = ix.Total, ix.Validator, ix.Header, ix.Used
	for k, at := range ix.Auth {
		c.auth[k] = at
	}
	sizes := map[int64]int64{}
	for _, run := range ix.Blocks {
		for i := run[0]; i < run[1] && i*blockSize < c.total; i++ {
			si := i / segBlocks
			size, ok := sizes[si]
			if !ok {
				st, err := os.Stat(filepath.Join(dir, strconv.FormatInt(si, 10)+".bin"))
				if err == nil {
					size = st.Size()
				}
				sizes[si] = size
			}
			n := c.blockLen(i)
			if (i%segBlocks)*blockSize+n > size {
				continue // the segment ends short of it
			}
			c.blocks[i] = &block{p: n, lo: n, n: n, disk: true, used: ix.Used}
			ra.onDisk += n
		}
	}
	if len(c.blocks) == 0 {
		return fmt.Errorf("no blocks on disk")
	}
	for si := range sizes {
		if sizes[si] > 0 {
			c.segment(si) // reopens it
		}
	}
	ra.contents[c.key] = c
	return nil
}

// keep saves indexes every 30 s and on shutdown.
func (ra *readAhead) keep(ctx context.Context) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			ra.mu.Lock()
			ra.saveIndexes()
			ra.mu.Unlock()
			return
		case <-tick.C:
		}
		ra.mu.Lock()
		ra.saveIndexes()
		ra.mu.Unlock()
	}
}

// setBudget applies a new disk budget in bytes; 0 empties the disk cache.
func (ra *readAhead) setBudget(b int64) {
	ra.mu.Lock()
	defer ra.mu.Unlock()
	ra.budget = b
	ra.trimDisk()
}
