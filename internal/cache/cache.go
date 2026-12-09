// Package cache is the coordinator's read cache (Bonus 3, ADR-0049, ADR-0050, ADR-0051):
// answers to item reads, kept in memory with LRU eviction by bytes and a TTL, plus the
// bookkeeping that keeps them correct when writes race reads.
//
// The cache knows nothing of HTTP or membership. The coordinator tells it, for each key:
// a read's answer (Fill), the set and epoch the key belongs to now (Get, Fill), and every
// write's start and end (BeginWrite, EndWrite). Time is passed in, so tests use a fake clock.
//
// Correctness in one paragraph (ADR-0050 decision 2, ADR-0051 decision 2): every write
// ends by raising a global sequence and recording it on the key's marker (lastWrite). A
// read records the sequence before it asks the replicas (Seq) and may fill only if no
// write to the key is in flight and none ended after that point. A marker is never lost
// silently: every removal goes through drop, which first raises a floor that stands in
// for the lastWrite of every key without a marker. On top of that, a fill never stores an
// answer older (by HLC stamp, ADR-0028) than the key's last acknowledged write or than the
// value already cached.
package cache

import (
	"container/list"
	"sync"
	"sync/atomic"
	"time"
)

// Result is what a lookup found.
type Result int

const (
	Miss   Result = iota // ask the replicas, then offer the answer with Fill
	Hit                  // the cached answer is current
	Bypass               // ask the replicas and don't fill: an uncertain write's window
)

func (r Result) String() string {
	switch r {
	case Hit:
		return "hit"
	case Bypass:
		return "bypass"
	}
	return "miss"
}

// Outcome is what the coordinator knows about a finished write (ADR-0051 decision 3).
type Outcome int

const (
	Certain   Outcome = iota // applied or refused, and the client was told which
	Uncertain                // may or may not land: keep the key out for one TTL
)

// Answer is a read's answer as the client sees it.
type Answer struct {
	Found bool
	Stamp uint64 // the record's HLC stamp; 0 when none (never written)
	Body  []byte // GET body; nil when not found
}

// Skip reasons a fill can be refused for, as counted in kv_cache_fills_skipped_total.
const (
	SkipNone            = ""
	SkipInFlight        = "write_in_flight"
	SkipWrittenSince    = "written_since"
	SkipUncertain       = "uncertain"
	SkipOlderThanWrite  = "older_than_write"
	SkipOlderThanCached = "older_than_cached"
	SkipTooLarge        = "too_large"
	SkipHeadPositive    = "head_positive"
)

// Eviction reasons, as counted in kv_cache_evictions_total.
const (
	EvictSize  = "size"
	EvictTTL   = "ttl"
	EvictEpoch = "epoch"
)

// overhead is the accounted size of an element beyond its key and body: the list element,
// the map slot, the struct and allocation rounding. The design's first estimate was 96;
// TestOverheadEstimate measured the heap 17% above the accounting with it (100k entries of
// 1 KB), so it is 256, which brings the two within a few percent.
const overhead = 256

// Config sets the cache's bounds. Evicted, if set, is called for every cached value
// removed by size, TTL or an owner/epoch change (not for invalidation by a write).
type Config struct {
	MaxBytes int64
	TTL      time.Duration
	MaxItem  int
	Evicted  func(reason string)
}

// element is one key: maybe a cached value, and its write marker.
type element struct {
	key string

	has      bool // a value is cached
	ans      Answer
	owner    string
	epoch    uint64
	filledAt time.Time

	inFlight    int       // writes to the key not yet ended: the element is pinned
	lastWrite   uint64    // sequence of the last write that ended (or the floor at creation)
	writeStamp  uint64    // stamp of the newest acknowledged write seen
	noFillUntil time.Time // an uncertain write's window

	size int64
}

func (e *element) account() int64 {
	n := int64(len(e.key) + overhead)
	if e.has {
		n += int64(len(e.ans.Body) + len(e.owner))
	}
	return n
}

// Cache is safe for concurrent use.
type Cache struct {
	cfg Config
	seq atomic.Uint64 // raised by every EndWrite; read without the lock by Seq

	mu      sync.Mutex
	items   map[string]*list.Element // of *element
	lru     *list.List               // front: most recently used
	bytes   int64
	values  int                // elements holding a value
	floor   uint64             // the highest lastWrite of any dropped element
	flights map[string]*Flight // misses being read now, one per key
}

// New returns an empty cache.
func New(cfg Config) *Cache {
	return &Cache{cfg: cfg, items: map[string]*list.Element{}, lru: list.New(), flights: map[string]*Flight{}}
}

// Seq is the point a read starts from: record it before asking the replicas.
func (c *Cache) Seq() uint64 { return c.seq.Load() }

// Get looks key up for a read of a key now owned by owner at epoch.
func (c *Cache) Get(key, owner string, epoch uint64, now time.Time) (Answer, Result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	le := c.items[key]
	if le == nil {
		return Answer{}, Miss
	}
	e := le.Value.(*element)
	if now.Before(e.noFillUntil) {
		return Answer{}, Bypass
	}
	if !e.has {
		return Answer{}, Miss
	}
	switch {
	case e.owner != owner || e.epoch != epoch:
		c.clearLocked(le, EvictEpoch)
		return Answer{}, Miss
	case now.Sub(e.filledAt) >= c.cfg.TTL:
		c.clearLocked(le, EvictTTL)
		return Answer{}, Miss
	}
	c.lru.MoveToFront(le)
	return e.ans, Hit
}

// Fill offers a read's answer. start is the read's Seq; owner and epoch are what the read
// looked up before asking. isHead: the answer came from a HEAD (no body). It returns
// SkipNone if the answer is now cached, or why it isn't.
func (c *Cache) Fill(key string, start uint64, owner string, epoch uint64, ans Answer, isHead bool, now time.Time) string {
	if isHead && ans.Found {
		return SkipHeadPositive // a HEAD has no body to give a later GET (ADR-0051 decision 1)
	}
	if len(ans.Body) > c.cfg.MaxItem {
		return SkipTooLarge
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	le := c.items[key]
	lastWrite := c.floor
	if le != nil {
		e := le.Value.(*element)
		switch {
		case e.inFlight > 0:
			return SkipInFlight
		case now.Before(e.noFillUntil):
			return SkipUncertain
		}
		lastWrite = e.lastWrite
		if older(ans.Stamp, e.writeStamp) {
			return SkipOlderThanWrite
		}
		if e.has && older(ans.Stamp, e.ans.Stamp) {
			return SkipOlderThanCached
		}
	}
	if lastWrite > start {
		return SkipWrittenSince
	}

	if le == nil {
		le = c.lru.PushFront(&element{key: key, lastWrite: c.floor})
		c.items[key] = le
	} else {
		c.lru.MoveToFront(le)
	}
	e := le.Value.(*element)
	if !e.has {
		c.values++
	}
	body := ans.Body
	if body != nil {
		body = append(make([]byte, 0, len(body)), body...) // exact size: the accounting holds
	}
	e.has, e.ans, e.owner, e.epoch, e.filledAt = true, Answer{Found: ans.Found, Stamp: ans.Stamp, Body: body}, owner, epoch, now
	c.resizeLocked(e)
	c.evictLocked()
	return SkipNone
}

// older reports whether stamp a is known to be older than b. 0 means "no stamp" and is
// never compared: a never-written key has none, and the sequence check covers it.
func older(a, b uint64) bool { return a != 0 && b != 0 && a < b }

// BeginWrite is called before a write of key is sent. It drops the key's value and pins
// its marker until EndWrite.
func (c *Cache) BeginWrite(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	le := c.items[key]
	if le == nil {
		le = c.lru.PushFront(&element{key: key, lastWrite: c.floor})
		c.items[key] = le
	}
	e := le.Value.(*element)
	e.inFlight++
	if e.has {
		e.has, e.ans = false, Answer{}
		c.values--
	}
	c.resizeLocked(e)
	c.evictLocked()
}

// EndWrite is called once per BeginWrite, when the write's outcome is known and before the
// client is answered. stamp is the write's stamp from the leader's answer, 0 if none.
func (c *Cache) EndWrite(key string, outcome Outcome, stamp uint64, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	le := c.items[key]
	if le == nil {
		return // BeginWrite pinned it: unreachable unless the calls don't pair
	}
	e := le.Value.(*element)
	if e.inFlight > 0 {
		e.inFlight--
	}
	e.lastWrite = c.seq.Add(1)
	if outcome == Certain && stamp > e.writeStamp {
		e.writeStamp = stamp
	}
	if outcome == Uncertain {
		e.noFillUntil = now.Add(c.cfg.TTL)
	}
	if f := c.flights[key]; f != nil {
		delete(c.flights, key) // readers that start after this ack never join an older read
	}
	c.evictLocked()
}

// clearLocked drops an element's value for an eviction reason and keeps its marker.
func (c *Cache) clearLocked(le *list.Element, reason string) {
	e := le.Value.(*element)
	e.has, e.ans = false, Answer{}
	c.values--
	c.resizeLocked(e)
	if c.cfg.Evicted != nil {
		c.cfg.Evicted(reason)
	}
}

// dropLocked removes an element. Its lastWrite goes into the floor first, so a fill
// for the key can't be proved safe by the marker's absence (ADR-0051 decision 2).
func (c *Cache) dropLocked(le *list.Element) {
	e := le.Value.(*element)
	c.floor = max(c.floor, e.lastWrite)
	c.bytes -= e.size
	c.lru.Remove(le)
	delete(c.items, e.key)
	if e.has {
		c.values--
		if c.cfg.Evicted != nil {
			c.cfg.Evicted(EvictSize)
		}
	}
}

func (c *Cache) resizeLocked(e *element) {
	n := e.account()
	c.bytes += n - e.size
	e.size = n
}

// evictLocked removes least recently used elements until the cache fits, never one with
// a write in flight.
func (c *Cache) evictLocked() {
	for le := c.lru.Back(); le != nil && c.bytes > c.cfg.MaxBytes; {
		prev := le.Prev()
		if le.Value.(*element).inFlight == 0 {
			c.dropLocked(le)
		}
		le = prev
	}
}

// Stats is the cache's size, for the gauges.
type Stats struct {
	Bytes   int64
	Entries int // elements holding a value
	Markers int // elements, with or without a value
}

func (c *Cache) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Stats{Bytes: c.bytes, Entries: c.values, Markers: c.lru.Len()}
}

// --- coalescing misses (ADR-0051 decision 4) ----------------------------------------------

// Flight is one replica read that concurrent misses on a key share.
type Flight struct {
	done chan struct{}
	ans  Answer
	ok   bool // false: the read failed; each waiter reads on its own
}

// Join returns the key's current flight. lead is true when the caller started it and must
// call Land; otherwise it should Wait.
func (c *Cache) Join(key string) (f *Flight, lead bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f := c.flights[key]; f != nil {
		return f, false
	}
	f = &Flight{done: make(chan struct{})}
	c.flights[key] = f
	return f, true
}

// Land publishes the leader's answer to the flight's waiters and ends the flight.
func (c *Cache) Land(key string, f *Flight, ans Answer, ok bool) {
	c.mu.Lock()
	if c.flights[key] == f {
		delete(c.flights, key)
	}
	c.mu.Unlock()
	f.ans, f.ok = ans, ok
	close(f.done)
}

// Wait blocks until the flight lands and returns its answer; ok is false if the leader's
// read failed.
func (f *Flight) Wait() (Answer, bool) {
	<-f.done
	return f.ans, f.ok
}
