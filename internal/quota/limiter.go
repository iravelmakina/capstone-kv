package quota

import (
	"sync"
	"time"
)

// MaxDelay is how long a request may wait at the coordinator for a token that is not there
// yet (ADR-0052, decision 1). Further away, it is refused.
const MaxDelay = 25 * time.Millisecond

const (
	maxInstances   = 256              // instance IDs kept per key name
	instanceWindow = 10 * time.Second // an ID silent for longer is no longer counted
	recountEvery   = time.Second      // the instance count is at most this old
)

// Limit is a key name's quota as the keys file gives it. rate > 0 and burst ≥ 1 are checked
// when the file is loaded, not here.
type Limit struct {
	Rate  float64 `json:"rate"`
	Burst int     `json:"burst"`
}

// Decision is the answer for one request.
type Decision struct {
	Limited   bool          // the key has a quota; the other fields are set only then
	OK        bool          // go on (after Delay); false: answer 429
	Delay     time.Duration // sleep this before going on; > 0 only when OK
	Wait      time.Duration // until a token is free; > 0 only when refused
	Limit     Limit         // the quota applied, for the KV-Quota-* headers
	Instances int           // client instances seen in the last 10 s, for KV-Quota-Instances
	Paced     bool          // the request named its instance: a client that paces itself
}

// Limiter keeps one entry per limited key name: its bucket and the client instances seen
// with it. Keys with the same name share the entry (ADR-0046). Safe for concurrent use.
type Limiter struct {
	now func() time.Time

	mu      sync.RWMutex // write lock only to add or drop entries, or to take the counts
	entries map[string]*entry
	pending map[string]int64 // refusals of dropped entries, not taken yet
}

type entry struct {
	mu        sync.Mutex
	bucket    *Bucket
	seen      map[string]time.Time // instance ID → last request
	instances int                  // len(seen) after dropping silent IDs, as of counted
	counted   time.Time            // zero: never counted
	refused   int64                // refusals since the last TakeRefusals
	dropped   bool                 // removed by Sweep; a caller holding it looks again
}

// NewLimiter returns an empty limiter. now is the clock (nil: time.Now); it is always read
// while the entry's lock is held, so times seen by one bucket never go backwards.
func NewLimiter(now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{now: now, entries: map[string]*entry{}, pending: map[string]int64{}}
}

// Allow takes a token for one request of the key name with quota lim, sent by client
// instance (the KV-Client-Instance header, "" when absent). A nil lim means no quota: the
// answer is OK and Limited is false. A changed lim applies from this request on.
func (l *Limiter) Allow(name string, lim *Limit, instance string) Decision {
	if lim == nil {
		return Decision{OK: true}
	}
	id := instanceID(instance)
	paced := id == instance // a valid KV-Client-Instance; "" and invalid values become "-"
	for {
		e := l.entry(name, *lim)
		e.mu.Lock()
		if e.dropped {
			e.mu.Unlock()
			continue
		}
		now := l.now()
		if e.bucket.rate != lim.Rate || e.bucket.burst != float64(lim.Burst) {
			e.bucket.Set(now, lim.Rate, lim.Burst)
		}
		e.see(id, now)
		delay, wait, ok := e.bucket.Reserve(now, MaxDelay)
		if !ok {
			e.refused++
		}
		d := Decision{Limited: true, OK: ok, Delay: delay, Wait: wait, Limit: *lim, Instances: e.instances, Paced: paced}
		e.mu.Unlock()
		return d
	}
}

// entry returns name's entry, adding a full bucket if there is none.
func (l *Limiter) entry(name string, lim Limit) *entry {
	l.mu.RLock()
	e := l.entries[name]
	l.mu.RUnlock()
	if e != nil {
		return e
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if e = l.entries[name]; e == nil {
		e = &entry{bucket: NewBucket(lim.Rate, lim.Burst, l.now()), seen: map[string]time.Time{}}
		l.entries[name] = e
	}
	return e
}

// see records a request of instance id and recounts the instances when the count is a
// second old. A new ID is not kept when 256 are already there.
func (e *entry) see(id string, now time.Time) {
	if _, known := e.seen[id]; known || len(e.seen) < maxInstances {
		e.seen[id] = now
	}
	e.recount(now)
}

// recount drops the IDs silent for 10 s and counts the rest, if the count is a second old.
func (e *entry) recount(now time.Time) {
	if !e.counted.IsZero() && now.Sub(e.counted) < recountEvery {
		return
	}
	for other, last := range e.seen {
		if now.Sub(last) > instanceWindow {
			delete(e.seen, other)
		}
	}
	e.instances, e.counted = len(e.seen), now
}

// Sweep frees memory: it drops the entries of names that are not in limits (the names
// with a quota in the current keys file), and entries idle for 10 s whose bucket would be
// full anyway, so dropping them gives no token back early (ADR-0052, decision 4). It
// returns how many it dropped. The coordinator calls it every minute.
func (l *Limiter) Sweep(limits map[string]Limit) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for name, e := range l.entries {
		e.mu.Lock()
		now := l.now()
		_, known := limits[name]
		if !known || (now.Sub(e.bucket.last) >= instanceWindow && e.bucket.full(now)) {
			e.dropped = true
			if e.refused > 0 {
				l.pending[name] += e.refused
			}
			delete(l.entries, name)
			n++
		}
		e.mu.Unlock()
	}
	return n
}

// TakeRefusals returns the refusals per name since the last call and starts counting
// again from zero, for the coordinator's one throttled log line per name every 10 s.
func (l *Limiter) TakeRefusals() map[string]int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.pending
	l.pending = map[string]int64{}
	for name, e := range l.entries {
		e.mu.Lock()
		if e.refused > 0 {
			out[name] += e.refused
			e.refused = 0
		}
		e.mu.Unlock()
	}
	return out
}

// Instances returns each limited name's client instances seen in the last 10 s, for the
// kv_quota_client_instances gauge. It recounts a count a second old, so a client that
// stopped drops out of the gauge even if its key sends nothing more.
func (l *Limiter) Instances() map[string]int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make(map[string]int, len(l.entries))
	for name, e := range l.entries {
		e.mu.Lock()
		e.recount(l.now())
		out[name] = e.instances
		e.mu.Unlock()
	}
	return out
}

// instanceID returns h if it is a valid KV-Client-Instance value (1–64 letters, digits or
// '-'), and "-" otherwise: requests without a valid header count together as one instance.
func instanceID(h string) string {
	if len(h) == 0 || len(h) > 64 {
		return "-"
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-') {
			return "-"
		}
	}
	return h
}
