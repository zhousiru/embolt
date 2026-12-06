package proxy

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func testContent(total int64) *content {
	ra := newReadAhead("", 0)
	c := ra.content("k")
	c.total, c.validator = total, `"v1"`
	return c
}

// TestBlockRuns: a block holds a run from its start and one from where a
// seek began inside it; the first grows into the second, and they merge.
func TestBlockRuns(t *testing.T) {
	file := randomFile(3 * blockSize)
	c := testContent(int64(len(file)))
	put := func(pos, n int64) int {
		t.Helper()
		return c.write(pos, file[pos:pos+n])
	}

	if n := put(blockSize+500_000, 100_000); n != 100_000 {
		t.Fatalf("a seek into an empty block kept %d bytes, want all", n)
	}
	if c.present(blockSize+499_999) || !c.present(blockSize+500_000) || c.present(blockSize+600_000) {
		t.Fatal("the run from the seek holds the wrong bytes")
	}
	if g := c.gapAt(blockSize + 700_000); g != blockSize+600_000 {
		t.Errorf("gap after the seek's run at %d, want where it ends", g)
	}
	if g := c.gapAt(blockSize + 200_000); g != blockSize {
		t.Errorf("gap before the seek's run at %d, want the block's start", g)
	}
	if h := c.nextHeld(blockSize, 3*blockSize); h != blockSize+500_000 {
		t.Errorf("next held from the block's start: %d, want the seek's run", h)
	}
	if n := put(blockSize+100, 10); n != 0 {
		t.Errorf("a write that starts a third run kept %d bytes", n)
	}

	// The run from the start meets the other and they merge; the write
	// stops at the bytes held.
	if n := put(blockSize, 600_000); n != 500_000 {
		t.Errorf("the run from the start kept %d bytes, want up to the other run", n)
	}
	if end := c.run(blockSize, 3*blockSize); end != blockSize+600_000 {
		t.Errorf("after merging, the run ends at %d, want %d", end, blockSize+600_000)
	}
	put(blockSize+600_000, blockSize-600_000)
	b := c.blocks[1]
	if !c.full(1, b) {
		t.Errorf("block 1 holds [0,%d) [%d,%d), want it full", b.p, b.lo, b.n)
	}
	mem, _, _, n := c.view(blockSize+499_990, -1)
	if n != min(chunkSize, blockSize-499_990) || !bytes.Equal(mem, file[blockSize+499_990:blockSize+499_990+n]) {
		t.Error("the merged block reads back wrong")
	}

	// The file's last block is short.
	last := int64(len(file)) - 1000
	c.total = last
	if l := c.blockLen(2); l != last-2*blockSize {
		t.Fatalf("last block length %d", l)
	}
	if n := put(2*blockSize, blockSize); n != int(last-2*blockSize) {
		t.Errorf("the last block kept %d bytes, want %d", n, last-2*blockSize)
	}
	if c.run(blockSize, 1<<40) != last {
		t.Error("a run to the end of the file stops short")
	}
}

// TestDiskCacheRoundTrip: full blocks are copied to disk; another run over
// the same directory serves them, with the credential that was served.
func TestDiskCacheRoundTrip(t *testing.T) {
	dir := t.TempDir()
	file := randomFile(5 * blockSize / 2)
	ra := newReadAhead(dir, 1<<30)
	ra.mu.Lock()
	c := ra.content("host\x00/videos/1/stream\x00src")
	c.answered(http.Header{"Etag": {`"v1"`}}, int64(len(file)), `"v1"`)
	c.authorize("cred")
	c.write(0, file)
	ra.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ra.mu.Lock()
		on := ra.onDisk
		ra.mu.Unlock()
		if on == int64(len(file)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d bytes on disk, want %d", on, len(file))
		}
		time.Sleep(10 * time.Millisecond)
	}
	ra.mu.Lock()
	ra.saveIndexes()
	ra.mu.Unlock()
	ra.stop()

	again := newReadAhead(dir, 1<<30)
	defer again.stop()
	again.mu.Lock()
	defer again.mu.Unlock()
	c = again.contents["host\x00/videos/1/stream\x00src"]
	if c == nil || c.total != int64(len(file)) || !c.authorized("cred") || c.authorized("other") {
		t.Fatalf("restored %+v", c)
	}
	var got []byte
	for pos := int64(0); pos < c.total; {
		mem, seg, at, n := c.view(pos, -1)
		if n == 0 {
			t.Fatalf("byte %d not held after a restart", pos)
		}
		if mem == nil {
			mem = make([]byte, n)
			if _, err := seg.f.ReadAt(mem, at); err != nil {
				t.Fatal(err)
			}
		}
		got = append(got, mem...)
		pos += n
	}
	if !bytes.Equal(got, file) {
		t.Error("the disk cache read back wrong bytes")
	}
}

// TestCredential: Emby takes a token in the query, in its headers, or in
// Authorization; each names the same credential.
func TestCredential(t *testing.T) {
	ref := httptest.NewRequest(http.MethodGet, "/Videos/1/stream?api_key=abc", nil)
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/Videos/1/stream?X-Emby-Token=abc", nil),
		func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/Videos/1/stream", nil)
			r.Header.Set("X-Emby-Token", "abc")
			return r
		}(),
		func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/Videos/1/stream", nil)
			r.Header.Set("X-Emby-Authorization", `MediaBrowser Client="x", Token="abc"`)
			return r
		}(),
	} {
		if credential(r) != credential(ref) {
			t.Errorf("%v %v: another credential", r.URL, r.Header)
		}
	}
	if credential(httptest.NewRequest(http.MethodGet, "/Videos/1/stream?api_key=xyz", nil)) == credential(ref) {
		t.Error("two tokens, one credential")
	}
}

// TestSharedLinks: a link one node resolved serves the others, until fresh
// links are refused through other exits twice: then each node resolves its
// own.
func TestSharedLinks(t *testing.T) {
	s, pool := newTestServerNodes(t, "http://emby", fourDirectNodes)
	a, b := pool.All()[0], pool.All()[1]
	u := mustURL(t, "http://cdn/x?sig=1")
	s.links.put(a, "http://emby/v", u)
	if lk, ok := s.links.get(b, "http://emby/v"); !ok || lk.u != u {
		t.Fatal("a link resolved through a did not serve b")
	}
	for range boundAt {
		lk, _ := s.links.get(b, "http://emby/v")
		s.links.refused(b, "http://emby/v", lk)
		s.links.put(a, "http://emby/v", u)
	}
	if _, ok := s.links.get(b, "http://emby/v"); ok {
		t.Error("after two refusals of fresh links, b still uses a's link")
	}
	if _, ok := s.links.get(a, "http://emby/v"); !ok {
		t.Error("a lost its own link")
	}
}
