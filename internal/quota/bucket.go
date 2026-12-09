// Package quota limits how many requests an API key may send (Bonus 1, spec api-throttling;
// ADR-0045, ADR-0046, ADR-0052). A key with a quota has a token bucket: it holds up to
// burst tokens, gains rate tokens per second, and every request takes one.
//
// The time is always passed in, never read here, so the tests drive a fake clock.
package quota

import (
	"math"
	"time"
)

// Bucket is one key name's token bucket. It is not safe for concurrent use: the caller
// holds a lock around every call and reads the clock while holding it (ADR-0052,
// decision 4).
type Bucket struct {
	rate   float64   // tokens per second, > 0
	burst  float64   // most tokens the bucket holds, ≥ 1
	tokens float64   // below zero: tokens taken in advance by requests that are waiting
	last   time.Time // the time tokens were last added; never moves backwards
}

// NewBucket returns a full bucket. rate must be > 0 and burst ≥ 1 (the keys file's
// validation guarantees both).
func NewBucket(rate float64, burst int, now time.Time) *Bucket {
	return &Bucket{rate: rate, burst: float64(burst), tokens: float64(burst), last: now}
}

// Reserve takes one token for a request that arrives at now.
//   - ok and delay 0: a token was there.
//   - ok and delay > 0: the next token is due within maxDelay; it is taken in advance and
//     the caller sleeps delay before going on (ADR-0052, decision 1). maxDelay 0 turns
//     this off.
//   - not ok: refused. wait is how long until one token is free, counting the tokens
//     already taken in advance; a refused request takes nothing.
func (b *Bucket) Reserve(now time.Time, maxDelay time.Duration) (delay, wait time.Duration, ok bool) {
	b.refill(now)
	if b.tokens >= 1-epsilon {
		b.tokens--
		return 0, 0, true
	}
	need := seconds((1 - b.tokens) / b.rate)
	if need <= maxDelay {
		b.tokens--
		return need, 0, true
	}
	return 0, need, false
}

// Set changes a live bucket's rate and burst (a keys-file reload). The time up to now is
// counted at the old rate first; the tokens stay, capped at the new burst (ADR-0045).
func (b *Bucket) Set(now time.Time, rate float64, burst int) {
	b.refill(now)
	b.rate, b.burst = rate, float64(burst)
	b.tokens = math.Min(b.tokens, b.burst)
}

// refill adds the tokens earned since last. A time before last adds nothing and leaves
// last where it is, so no interval is counted twice.
func (b *Bucket) refill(now time.Time) {
	elapsed := now.Sub(b.last)
	if elapsed <= 0 {
		return
	}
	b.tokens = math.Min(b.burst, b.tokens+b.rate*elapsed.Seconds())
	b.last = now
}

// full reports whether the bucket would be full at now, without changing it.
func (b *Bucket) full(now time.Time) bool {
	tokens := b.tokens
	if elapsed := now.Sub(b.last); elapsed > 0 {
		tokens += b.rate * elapsed.Seconds()
	}
	return tokens >= b.burst-epsilon
}

// epsilon absorbs floating-point noise: ten refills of 100 tokens/s × 1 ms add up to
// 0.99999999999999989, not 1.
const epsilon = 1e-9

// seconds converts s to a Duration, rounded up to the nanosecond, so that sleeping for it
// is always long enough. The 1e-3 ns slack keeps float noise from adding a whole
// nanosecond: 41 tokens at 625/s is 65600000.000000007 ns.
//
// A wait too long for a Duration (about 292 years: a rate below about 1e-10/s, which the
// keys file allows) is capped at the largest one. Converting it as it is would give a
// result Go leaves undefined, negative on amd64, and so a wrong Retry-After.
func seconds(s float64) time.Duration {
	ns := math.Ceil(s*1e9 - 1e-3)
	if ns >= math.MaxInt64 { // float64(MaxInt64) is 2^63, one past the largest Duration
		return math.MaxInt64
	}
	return time.Duration(ns)
}
