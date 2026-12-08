package cache

import (
	"bytes"
	"fmt"
	"runtime"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func newTest(maxBytes int64) (*Cache, map[string]int) {
	ev := map[string]int{}
	return New(Config{MaxBytes: maxBytes, TTL: 30 * time.Second, MaxItem: 1024,
		Evicted: func(r string) { ev[r]++ }}), ev
}

func found(stamp uint64, body string) Answer {
	return Answer{Found: true, Stamp: stamp, Body: []byte(body)}
}

// fill is a read that starts now and fills at once.
func fill(c *Cache, key string, ans Answer, now time.Time) string {
	return c.Fill(key, c.Seq(), "shard-1", 1, ans, false, now)
}

func get(t *testing.T, c *Cache, key string, now time.Time, want Result) Answer {
	t.Helper()
	a, r := c.Get(key, "shard-1", 1, now)
	if r != want {
		t.Fatalf("Get(%s) = %v, want %v", key, r, want)
	}
	return a
}

func TestHitThenMissAfterTTL(t *testing.T) {
	c, ev := newTest(1 << 20)
	get(t, c, "k", t0, Miss)
	if s := fill(c, "k", found(5, `{"a":1}`), t0); s != SkipNone {
		t.Fatalf("fill skipped: %s", s)
	}
	if a := get(t, c, "k", t0.Add(29*time.Second), Hit); string(a.Body) != `{"a":1}` || a.Stamp != 5 {
		t.Fatalf("hit = %+v", a)
	}
	get(t, c, "k", t0.Add(30*time.Second), Miss)
	if ev[EvictTTL] != 1 {
		t.Fatalf("ttl evictions = %d", ev[EvictTTL])
	}
}

func TestNotFoundIsCached(t *testing.T) {
	c, _ := newTest(1 << 20)
	if s := c.Fill("k", c.Seq(), "shard-1", 1, Answer{}, true, t0); s != SkipNone {
		t.Fatalf("negative HEAD fill skipped: %s", s)
	}
	if a := get(t, c, "k", t0, Hit); a.Found {
		t.Fatal("want not found")
	}
}

func TestHeadNeverFillsAPositiveEntry(t *testing.T) {
	// The review's W1: a HEAD answer has no body, so a later GET hit would be empty.
	c, _ := newTest(1 << 20)
	if s := c.Fill("k", c.Seq(), "shard-1", 1, Answer{Found: true, Stamp: 5}, true, t0); s != SkipHeadPositive {
		t.Fatalf("skip = %q, want %q", s, SkipHeadPositive)
	}
	get(t, c, "k", t0, Miss)
}

func TestTooLargeIsNotCached(t *testing.T) {
	c, _ := newTest(1 << 20)
	if s := fill(c, "k", found(5, string(bytes.Repeat([]byte("x"), 1025))), t0); s != SkipTooLarge {
		t.Fatalf("skip = %q", s)
	}
}

func TestOwnerOrEpochChangeIsAMiss(t *testing.T) {
	c, ev := newTest(1 << 20)
	fill(c, "k", found(5, "v"), t0)
	if _, r := c.Get("k", "shard-1", 2, t0); r != Miss {
		t.Fatalf("new epoch: %v", r)
	}
	fill(c, "k", found(5, "v"), t0)
	if _, r := c.Get("k", "shard-3", 1, t0); r != Miss {
		t.Fatalf("new owner: %v", r)
	}
	if ev[EvictEpoch] != 2 {
		t.Fatalf("epoch evictions = %d", ev[EvictEpoch])
	}
}

func TestSizeBoundAndLRU(t *testing.T) {
	c, ev := newTest(10 * (overhead + 2 + 100 + 7)) // room for about ten 100-byte items
	for i := range 20 {
		fill(c, fmt.Sprintf("k%d", i), found(uint64(i+1), string(bytes.Repeat([]byte("x"), 100))), t0)
		get(t, c, "k0", t0, Hit) // k0 stays recently used
	}
	s := c.Stats()
	if s.Bytes > c.cfg.MaxBytes {
		t.Fatalf("bytes %d > max %d", s.Bytes, c.cfg.MaxBytes)
	}
	if s.Entries < 1 || s.Entries > 10 || s.Entries != s.Markers {
		t.Fatalf("stats %+v", s)
	}
	if ev[EvictSize] == 0 {
		t.Fatal("no size evictions counted")
	}
	get(t, c, "k1", t0, Miss)
	get(t, c, "k19", t0, Hit)
}

func TestInFlightMarkerIsNeverEvicted(t *testing.T) {
	c, _ := newTest(overhead + 10)
	c.BeginWrite("w")
	for i := range 10 {
		fill(c, fmt.Sprintf("k%d", i), found(1, "v"), t0)
	}
	c.mu.Lock()
	_, ok := c.items["w"]
	c.mu.Unlock()
	if !ok {
		t.Fatal("the in-flight marker was evicted")
	}
}

func TestWriteInvalidates(t *testing.T) {
	c, _ := newTest(1 << 20)
	fill(c, "k", found(5, "old"), t0)
	c.BeginWrite("k")
	get(t, c, "k", t0, Miss)
	c.EndWrite("k", Certain, 9, t0)
	get(t, c, "k", t0, Miss)
	if s := fill(c, "k", found(9, "new"), t0); s != SkipNone {
		t.Fatalf("fill after the write: %s", s)
	}
	if a := get(t, c, "k", t0, Hit); string(a.Body) != "new" {
		t.Fatalf("got %q", a.Body)
	}
}

func TestFillGuard(t *testing.T) {
	c, _ := newTest(1 << 20)

	// A write in flight when the answer arrives.
	start := c.Seq()
	c.BeginWrite("a")
	if s := c.Fill("a", start, "shard-1", 1, found(1, "old"), false, t0); s != SkipInFlight {
		t.Fatalf("in flight: %q", s)
	}
	c.EndWrite("a", Certain, 2, t0)

	// A write that ended after the read started.
	start = c.Seq()
	c.BeginWrite("b")
	c.EndWrite("b", Certain, 0, t0)
	if s := c.Fill("b", start, "shard-1", 1, found(1, "old"), false, t0); s != SkipWrittenSince {
		t.Fatalf("written since: %q", s)
	}

	// A write that ended before the read started: safe.
	c.BeginWrite("c")
	c.EndWrite("c", Certain, 3, t0)
	if s := fill(c, "c", found(3, "new"), t0); s != SkipNone {
		t.Fatalf("written before: %q", s)
	}
}

func TestStampChecks(t *testing.T) {
	c, _ := newTest(1 << 20)
	c.BeginWrite("k")
	c.EndWrite("k", Certain, 10, t0)
	// Even a read that started after the write can't store an answer older than it.
	if s := fill(c, "k", found(7, "old"), t0); s != SkipOlderThanWrite {
		t.Fatalf("older than write: %q", s)
	}
	// Two reads fill in reverse order: the newer value stays.
	a, b := c.Seq(), c.Seq()
	if s := c.Fill("k", b, "shard-1", 1, found(12, "newer"), false, t0); s != SkipNone {
		t.Fatalf("B: %q", s)
	}
	if s := c.Fill("k", a, "shard-1", 1, found(11, "new"), false, t0); s != SkipOlderThanCached {
		t.Fatalf("A: %q", s)
	}
	if got := get(t, c, "k", t0, Hit); string(got.Body) != "newer" {
		t.Fatalf("cached %q", got.Body)
	}
}

func TestUncertainWriteBypassesForTheTTL(t *testing.T) {
	c, _ := newTest(1 << 20)
	fill(c, "k", found(5, "old"), t0)
	c.BeginWrite("k")
	c.EndWrite("k", Uncertain, 0, t0)
	get(t, c, "k", t0.Add(29*time.Second), Bypass)
	if s := fill(c, "k", found(5, "old"), t0.Add(29*time.Second)); s != SkipUncertain {
		t.Fatalf("fill in the window: %q", s)
	}
	get(t, c, "k", t0.Add(30*time.Second), Miss)
	if s := fill(c, "k", found(6, "new"), t0.Add(30*time.Second)); s != SkipNone {
		t.Fatalf("fill after the window: %q", s)
	}
}

func TestDroppedMarkerRaisesTheFloor(t *testing.T) {
	c, _ := newTest(2 * (overhead + 2)) // room for two markers
	start := c.Seq()                    // a slow read of "k" begins
	c.BeginWrite("k")
	c.EndWrite("k", Certain, 0, t0) // its marker records the write
	c.BeginWrite("x")               // two more keys push the marker of "k" out
	c.EndWrite("x", Certain, 0, t0)
	c.BeginWrite("y")
	c.EndWrite("y", Certain, 0, t0)
	c.mu.Lock()
	_, kept := c.items["k"]
	c.mu.Unlock()
	if kept {
		t.Fatal("test setup: the marker of k should have been evicted")
	}
	if s := c.Fill("k", start, "shard-1", 1, found(1, "old"), false, t0); s != SkipWrittenSince {
		t.Fatalf("fill after the marker was dropped: %q, want %q", s, SkipWrittenSince)
	}
}

// TestReviewInterleavingI1 replays the AI review's interleaving I-1 (docs/bonus3/ai-review.md):
// an epoch change, a slow read, an acknowledged write, a second read, then the slow read's
// fill. With ADR-0051's rules the slow read's old value is never cached.
func TestReviewInterleavingI1(t *testing.T) {
	c, _ := newTest(1 << 20)
	fill(c, "k", found(5, "v0"), t0) // cached under (shard-1, epoch 1)

	// 1-2. The set's epoch rises; read R1 misses and starts, gets v0, and is delayed.
	if _, r := c.Get("k", "shard-1", 2, t0); r != Miss {
		t.Fatal("R1 should miss after the epoch change")
	}
	r1Start := c.Seq()

	// 3. Write W of v1 is acknowledged.
	c.BeginWrite("k")
	c.EndWrite("k", Certain, 9, t0)

	// 4. Read R2: the marker carries no value, so this is a plain miss (no "epoch eviction"
	// that could lose lastWrite); R2 fills v1.
	if _, r := c.Get("k", "shard-1", 2, t0); r != Miss {
		t.Fatal("R2 should miss")
	}
	if s := c.Fill("k", c.Seq(), "shard-1", 2, found(9, "v1"), false, t0); s != SkipNone {
		t.Fatalf("R2's fill: %q", s)
	}

	// 5. R1 finally fills v0: refused.
	if s := c.Fill("k", r1Start, "shard-1", 2, found(5, "v0"), false, t0); s == SkipNone {
		t.Fatal("R1's stale fill was kept")
	}
	if a, r := c.Get("k", "shard-1", 2, t0); r != Hit || string(a.Body) != "v1" {
		t.Fatalf("after R1: %v %q, want hit v1", r, a.Body)
	}
}

func TestEpochChangeBetweenEndWriteAndFill(t *testing.T) {
	c, _ := newTest(1 << 20)
	fill(c, "k", found(5, "v0"), t0)
	start := c.Seq() // a slow read
	c.BeginWrite("k")
	c.EndWrite("k", Certain, 9, t0)
	c.Get("k", "shard-1", 2, t0) // an epoch change seen by another read
	if s := c.Fill("k", start, "shard-1", 2, found(5, "v0"), false, t0); s == SkipNone {
		t.Fatal("stale fill kept across an epoch change")
	}
}

func TestTTLExpiryBetweenEndWriteAndFill(t *testing.T) {
	c, _ := newTest(1 << 20)
	fill(c, "k", found(5, "v0"), t0)
	start := c.Seq()
	c.BeginWrite("k")
	c.EndWrite("k", Certain, 9, t0)
	c.Get("k", "shard-1", 1, t0.Add(time.Minute)) // TTL passes
	if s := c.Fill("k", start, "shard-1", 1, found(5, "v0"), false, t0.Add(time.Minute)); s == SkipNone {
		t.Fatal("stale fill kept across a TTL expiry")
	}
}

func TestCoalescing(t *testing.T) {
	c, _ := newTest(1 << 20)
	f1, lead := c.Join("k")
	if !lead {
		t.Fatal("first miss should lead")
	}
	f2, lead2 := c.Join("k")
	if lead2 || f2 != f1 {
		t.Fatal("second miss should join the first")
	}
	// A write ends: a reader that starts after it must not join the older flight.
	c.BeginWrite("k")
	c.EndWrite("k", Certain, 9, t0)
	f3, lead3 := c.Join("k")
	if !lead3 || f3 == f1 {
		t.Fatal("a read after the write's end joined the older flight")
	}
	go c.Land("k", f1, found(5, "v0"), true)
	if a, ok := f2.Wait(); !ok || string(a.Body) != "v0" {
		t.Fatalf("waiter got %+v %v", a, ok)
	}
	// Landing the old flight doesn't remove the new one.
	c.mu.Lock()
	cur := c.flights["k"]
	c.mu.Unlock()
	if cur != f3 {
		t.Fatal("the old flight's Land removed the new flight")
	}
	c.Land("k", f3, Answer{}, false)
	if _, ok := f3.Wait(); ok {
		t.Fatal("a failed flight reported ok")
	}
}

func TestBodyCopiedExactSize(t *testing.T) {
	c, _ := newTest(1 << 20)
	big := make([]byte, 10, 4096)
	copy(big, "0123456789")
	fill(c, "k", Answer{Found: true, Stamp: 1, Body: big}, t0)
	big[0] = 'X' // the caller's buffer is reused
	a := get(t, c, "k", t0, Hit)
	if string(a.Body) != "0123456789" || cap(a.Body) != 10 {
		t.Fatalf("body %q cap %d", a.Body, cap(a.Body))
	}
}

// TestOverheadEstimate checks the accounted size against the heap (task 2.4): within ±25%
// for 100,000 entries of 1 KB.
func TestOverheadEstimate(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates ~120 MB")
	}
	c, _ := newTest(1 << 40)
	body := bytes.Repeat([]byte("x"), 1000)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range 100_000 {
		fill(c, fmt.Sprintf("users#user%08d", i), Answer{Found: true, Stamp: uint64(i + 1), Body: body}, t0)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	heap := float64(after.HeapAlloc) - float64(before.HeapAlloc)
	acc := float64(c.Stats().Bytes)
	ratio := heap / acc
	t.Logf("accounted %.1f MB, heap growth %.1f MB, ratio %.2f", acc/1e6, heap/1e6, ratio)
	if ratio < 0.75 || ratio > 1.25 {
		t.Fatalf("heap/accounted = %.2f, outside ±25%%: adjust the overhead constant", ratio)
	}
	runtime.KeepAlive(c)
}
