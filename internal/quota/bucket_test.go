package quota

import (
	"math"
	"testing"
	"time"
)

// t0 is the fake clock's start; every test adds offsets to it.
var t0 = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

const ms = time.Millisecond

// drain takes every whole token at now, with no delay allowed, and returns how many it got.
func drain(b *Bucket, now time.Time) int {
	n := 0
	for {
		if _, _, ok := b.Reserve(now, 0); !ok {
			return n
		}
		n++
	}
}

// Spec "Token bucket at the coordinator", scenario "Burst, then the rate", without the delay:
// a new bucket is full, gives burst tokens at once, then refuses with the time to the next.
func TestBurstThenRefusal(t *testing.T) {
	b := NewBucket(100, 50, t0)
	if n := drain(b, t0); n != 50 {
		t.Fatalf("accepted %d at once, want 50", n)
	}
	_, wait, ok := b.Reserve(t0, 0)
	if ok || wait != 10*ms {
		t.Fatalf("51st: ok=%v wait=%v, want refused with 10ms", ok, wait)
	}
}

// One token comes back after exactly 1/rate, not a nanosecond earlier.
func TestOneTokenAfterOneOverRate(t *testing.T) {
	b := NewBucket(100, 1, t0)
	drain(b, t0)
	if _, _, ok := b.Reserve(t0.Add(10*ms-1), 0); ok {
		t.Fatal("token back 1ns before 1/rate")
	}
	if _, _, ok := b.Reserve(t0.Add(10*ms), 0); !ok {
		t.Fatal("no token after exactly 1/rate")
	}
}

// Spec "Burst, then the rate" with the 25 ms delay: 50 at once, 2 more wait (10 and 20 ms),
// the next would wait 30 ms and is refused.
func TestBurstThenDelayThenRefusal(t *testing.T) {
	b := NewBucket(100, 50, t0)
	drain(b, t0)
	for i, want := range []time.Duration{10 * ms, 20 * ms} {
		delay, _, ok := b.Reserve(t0, 25*ms)
		if !ok || delay != want {
			t.Fatalf("waiting request %d: ok=%v delay=%v, want %v", i+1, ok, delay, want)
		}
	}
	if _, wait, ok := b.Reserve(t0, 25*ms); ok || wait != 30*ms {
		t.Fatalf("third: ok=%v wait=%v, want refused with 30ms", ok, wait)
	}
}

// Spec "Bounded delay before refusing", scenario "Just over the rate": rate 400, empty
// bucket, a request 1 ms later waits 1.5 ms.
func TestJustOverTheRate(t *testing.T) {
	b := NewBucket(400, 100, t0)
	drain(b, t0)
	delay, _, ok := b.Reserve(t0.Add(ms), 25*ms)
	if !ok || delay != 1500*time.Microsecond {
		t.Fatalf("ok=%v delay=%v, want 1.5ms", ok, delay)
	}
}

// Spec scenarios "Far over the rate" and "The wait counts the requests already waiting":
// at 400/s at most 10 requests wait (the 10th exactly 25 ms); the 11th is refused, told
// 27.5 ms, and a refused request takes nothing, so the 12th is told the same.
func TestWaitCountsReservations(t *testing.T) {
	b := NewBucket(400, 100, t0)
	drain(b, t0)
	for i := 1; i <= 10; i++ {
		delay, _, ok := b.Reserve(t0, 25*ms)
		if want := time.Duration(i) * 2500 * time.Microsecond; !ok || delay != want {
			t.Fatalf("waiting request %d: ok=%v delay=%v, want %v", i, ok, delay, want)
		}
	}
	for i := 11; i <= 12; i++ {
		if _, wait, ok := b.Reserve(t0, 25*ms); ok || wait != 27500*time.Microsecond {
			t.Fatalf("request %d: ok=%v wait=%v, want refused with 27.5ms", i, ok, wait)
		}
	}
}

// Spec "Bucket state under concurrency and idleness": a time earlier than the last one
// adds nothing and doesn't move last back, so the same interval is never counted twice.
func TestNonMonotonicTimes(t *testing.T) {
	b := NewBucket(100, 1, t0)
	drain(b, t0)
	if _, _, ok := b.Reserve(t0.Add(10*ms), 0); !ok { // the one token earned by +10 ms
		t.Fatal("no token at +10ms")
	}
	if _, _, ok := b.Reserve(t0.Add(5*ms), 0); ok { // an older time: nothing to add
		t.Fatal("token at +5ms after +10ms")
	}
	// If +5 ms had become last, +15 ms would count 10 ms again and find a token.
	if _, _, ok := b.Reserve(t0.Add(15*ms), 0); ok {
		t.Fatal("token at +15ms: the interval +5..+10ms was counted twice")
	}
	if _, _, ok := b.Reserve(t0.Add(20*ms), 0); !ok {
		t.Fatal("no token at +20ms")
	}
}

// Over any interval T a key gets at most burst + rate × (T + maxDelay): here a request
// every 0.5 ms for 10 s (2,000/s against 400/s) with the 25 ms delay.
func TestAcceptedNeverAboveTheBound(t *testing.T) {
	b := NewBucket(400, 100, t0)
	accepted := 0
	for now := t0; now.Before(t0.Add(10 * time.Second)); now = now.Add(500 * time.Microsecond) {
		if _, _, ok := b.Reserve(now, 25*ms); ok {
			accepted++
		}
	}
	if limit := 100 + 400*(10+0.025); float64(accepted) > limit {
		t.Fatalf("accepted %d in 10s, bound %.0f", accepted, limit)
	}
	if accepted < 4000 {
		t.Fatalf("accepted %d in 10s, want about 4,100 (the quota is not being used)", accepted)
	}
}

// ADR-0045: a reload keeps the tokens, capped at the new burst; a larger burst doesn't
// fill the bucket.
func TestSetKeepsTokensCapped(t *testing.T) {
	b := NewBucket(100, 50, t0)
	b.Set(t0, 100, 10)
	if n := drain(b, t0); n != 10 {
		t.Fatalf("after burst 50 → 10: accepted %d, want 10", n)
	}
	b.Set(t0, 100, 50)
	if n := drain(b, t0); n != 0 {
		t.Fatalf("after burst 10 → 50 on an empty bucket: accepted %d, want 0", n)
	}
}

// A reload counts the time before it at the old rate: 100 ms at 100/s is 10 tokens, even
// if the rate becomes 1,000/s at that moment.
func TestSetCountsThePastAtTheOldRate(t *testing.T) {
	b := NewBucket(100, 200, t0)
	drain(b, t0)
	b.Set(t0.Add(100*ms), 1000, 200)
	if n := drain(b, t0.Add(100*ms)); n != 10 {
		t.Fatalf("accepted %d, want 10", n)
	}
	if n := drain(b, t0.Add(110*ms)); n != 10 { // and the next 10 ms at the new rate
		t.Fatalf("accepted %d after 10ms at 1000/s, want 10", n)
	}
}

// A rate the keys file allows but whose wait is longer than a Duration holds (≈ 292
// years): the wait is capped at the largest Duration instead of overflowing. Uncapped, on
// amd64 the wait comes out negative, below maxDelay, and every request is accepted. (Not
// with drain: that loop would never end there.)
func TestWaitCappedForATinyRate(t *testing.T) {
	for _, rate := range []float64{1e-9, 1e-12, 1e-300} {
		b := NewBucket(rate, 1, t0)
		if _, _, ok := b.Reserve(t0, 0); !ok {
			t.Fatalf("rate %g: the one token refused", rate)
		}
		_, wait, ok := b.Reserve(t0, 25*ms)
		if ok || wait <= 0 {
			t.Fatalf("rate %g: ok=%v wait=%v, want refused with a positive wait", rate, ok, wait)
		}
		if rate < 1e-10 && wait != time.Duration(math.MaxInt64) {
			t.Fatalf("rate %g: wait %v, want the largest Duration", rate, wait)
		}
	}
}
