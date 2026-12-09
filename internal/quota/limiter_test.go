package quota

import (
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is a clock the test moves by hand.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }

// take calls Allow for name until a request is refused and returns how many went on,
// with or without a delay.
func take(l *Limiter, name string, lim Limit) int {
	n := 0
	for l.Allow(name, &lim, "").OK {
		n++
	}
	return n
}

// A key without a quota is never refused and leaves no entry behind.
func TestNoQuota(t *testing.T) {
	l := NewLimiter(nil)
	for range 1000 {
		if d := l.Allow("ops", nil, ""); !d.OK || d.Limited {
			t.Fatalf("ops: %+v, want OK and not limited", d)
		}
	}
	if len(l.entries) != 0 {
		t.Fatalf("%d entries for a key without a quota", len(l.entries))
	}
}

// Spec "Two keys, one name": the bucket belongs to the name, so two keys of tenant-a
// together get one quota (rate 100, burst 5: 5 at once and 2 waiting), and another name
// has its own.
func TestTwoKeysOneNameShareABucket(t *testing.T) {
	c := &fakeClock{t: t0}
	l := NewLimiter(c.now)
	lim := Limit{Rate: 100, Burst: 5}
	ok := 0
	for i := range 20 { // the old and the new key of a rotation, taking turns
		if l.Allow("tenant-a", &lim, []string{"old-key", "new-key"}[i%2]).OK {
			ok++
		}
	}
	if ok != 7 {
		t.Fatalf("tenant-a's two keys: %d went on, want 7 (burst 5 + 2 waiting)", ok)
	}
	if n := take(l, "tenant-b", lim); n != 7 {
		t.Fatalf("tenant-b: %d went on, want its own 7", n)
	}
}

// A rate change in the keys file applies on the next request; the time before it counts
// at the old rate (ADR-0045).
func TestRateChangeAppliesOnNextRequest(t *testing.T) {
	c := &fakeClock{t: t0}
	l := NewLimiter(c.now)
	if n := take(l, "tenant-a", Limit{Rate: 100, Burst: 200}); n != 202 {
		t.Fatalf("%d went on, want 202 (burst 200 + 2 waiting)", n)
	}
	// 100 ms at 100/s brings the bucket from −2 to 8 tokens. At the new rate of 1,000/s,
	// 8 go at once and 25 more wait up to 25 ms: 33. Had the old rate stayed it would be
	// 10; had the new rate counted the past 100 ms, 123.
	c.set(t0.Add(100 * ms))
	raised := Limit{Rate: 1000, Burst: 200}
	if d := l.Allow("tenant-a", &raised, ""); d.Limit.Rate != 1000 {
		t.Fatalf("decision says rate %v, want 1000", d.Limit.Rate)
	}
	if n := 1 + take(l, "tenant-a", raised); n != 33 {
		t.Fatalf("after the change: %d went on, want 33", n)
	}
}

// The 257th instance ID is not kept, so it doesn't raise the count.
func TestInstanceCap(t *testing.T) {
	c := &fakeClock{t: t0}
	l := NewLimiter(c.now)
	lim := Limit{Rate: 100000, Burst: 100000}
	for i := range maxInstances + 1 {
		l.Allow("tenant-b", &lim, "client-"+strconv.Itoa(i))
	}
	c.set(t0.Add(time.Second)) // the next request recounts
	if d := l.Allow("tenant-b", &lim, "client-0"); d.Instances != maxInstances {
		t.Fatalf("instances %d, want %d", d.Instances, maxInstances)
	}
}

// Spec "An instance stops": an instance silent for 10 s is no longer counted within 11 s.
func TestInstanceSilentDropsOut(t *testing.T) {
	c := &fakeClock{t: t0}
	l := NewLimiter(c.now)
	lim := Limit{Rate: 1000, Burst: 1000}
	l.Allow("tenant-b", &lim, "a")
	l.Allow("tenant-b", &lim, "b") // b's last request
	// The first count, at t0, came before b's request; from +1 s on the count includes b.
	for at := time.Second; at <= 12*time.Second; at += 500 * ms {
		c.set(t0.Add(at))
		d := l.Allow("tenant-b", &lim, "a")
		switch {
		case at <= 10*time.Second && d.Instances != 2:
			t.Fatalf("at +%v: instances %d, want 2 while b's last request is within 10 s", at, d.Instances)
		case d.Instances == 1:
			if at > 11*time.Second {
				t.Fatalf("b dropped out at +%v, want within 11 s", at)
			}
			return
		}
	}
	t.Fatal("b never dropped out")
}

// Requests without a valid KV-Client-Instance count together as one instance.
func TestInvalidIDsCountAsOne(t *testing.T) {
	c := &fakeClock{t: t0}
	l := NewLimiter(c.now)
	lim := Limit{Rate: 1000, Burst: 1000}
	for _, id := range []string{"", "with space", strings.Repeat("x", 65), "é", "a_b", "-"} {
		l.Allow("tenant-b", &lim, id)
	}
	l.Allow("tenant-b", &lim, "client-1")
	c.set(t0.Add(time.Second))
	if d := l.Allow("tenant-b", &lim, ""); d.Instances != 2 {
		t.Fatalf("instances %d, want 2 (\"-\" and client-1)", d.Instances)
	}
}

// Spec "A slow quota left idle": rate 0.01, burst 30, used up, then idle 11 minutes with a
// sweep every minute. The bucket isn't dropped (it isn't full), so it holds 6.6 tokens,
// not 30.
func TestSlowQuotaIdle(t *testing.T) {
	c := &fakeClock{t: t0}
	l := NewLimiter(c.now)
	lim := Limit{Rate: 0.01, Burst: 30}
	if n := take(l, "slow", lim); n != 30 {
		t.Fatalf("%d went on at first, want 30", n)
	}
	for m := 1; m <= 11; m++ {
		c.set(t0.Add(time.Duration(m) * time.Minute))
		if n := l.Sweep(map[string]Limit{"slow": lim}); n != 0 {
			t.Fatalf("minute %d: the sweep dropped a bucket that isn't full", m)
		}
	}
	if n := take(l, "slow", lim); n != 6 {
		t.Fatalf("after 11 minutes: %d went on, want 6 (6.6 tokens)", n)
	}
	// The 0.6 left needs 0.4 more: 40 s at 0.01/s.
	if d := l.Allow("slow", &lim, ""); d.OK || d.Wait < 39900*ms || d.Wait > 40100*ms {
		t.Fatalf("next: %+v, want refused with a wait of about 40s", d)
	}
}

// The sweep drops a name that left the keys file at once, and an entry only when it has
// been idle 10 s and would be full anyway.
func TestSweep(t *testing.T) {
	c := &fakeClock{t: t0}
	l := NewLimiter(c.now)
	fast, slow := Limit{Rate: 100, Burst: 10}, Limit{Rate: 0.01, Burst: 30}
	l.Allow("fast", &fast, "")
	take(l, "slow", slow)
	l.Allow("gone", &fast, "")
	limits := map[string]Limit{"fast": fast, "slow": slow}

	c.set(t0.Add(time.Second)) // fast is full again but has been idle only 1 s
	if n := l.Sweep(limits); n != 1 || l.entries["gone"] != nil {
		t.Fatalf("first sweep dropped %d, want only the name that left the keys file", n)
	}
	c.set(t0.Add(11 * time.Second))
	if n := l.Sweep(limits); n != 1 || l.entries["fast"] != nil || l.entries["slow"] == nil {
		t.Fatalf("second sweep dropped %d, want fast (idle and full) and not slow (not full)", n)
	}
}

// Refusals are counted per name until taken, including those of a dropped entry.
func TestRefusalsCounted(t *testing.T) {
	c := &fakeClock{t: t0}
	l := NewLimiter(c.now)
	lim := Limit{Rate: 1, Burst: 1}
	for range 4 { // 1 goes on; the next token is 1 s away, beyond 25 ms
		l.Allow("tenant-a", &lim, "")
	}
	if got := l.TakeRefusals(); len(got) != 1 || got["tenant-a"] != 3 {
		t.Fatalf("refusals %v, want tenant-a: 3", got)
	}
	if got := l.TakeRefusals(); len(got) != 0 {
		t.Fatalf("refusals %v after taking them, want none", got)
	}
	l.Allow("tenant-a", &lim, "")
	l.Sweep(nil) // tenant-a left the keys file
	if got := l.TakeRefusals(); got["tenant-a"] != 1 {
		t.Fatalf("refusals %v, want tenant-a: 1 kept from the dropped entry", got)
	}
}

// Spec "Many concurrent requests", on the real clock: 64 goroutines on one key (400/s,
// burst 100) for 10 s get at most burst + rate × (T + 25 ms), 4,110 for T = 10 s. T is
// measured, so a slow scheduler can't fail the test. Run it with -race.
func TestConcurrentOneKey(t *testing.T) {
	if testing.Short() {
		t.Skip("10 s on the real clock")
	}
	l := NewLimiter(nil)
	lim := Limit{Rate: 400, Burst: 100}
	var accepted atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	stop := start.Add(10 * time.Second)
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(stop) {
				if l.Allow("tenant-b", &lim, "").OK {
					accepted.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	bound := 100 + 400*(elapsed+MaxDelay).Seconds()
	n := accepted.Load()
	t.Logf("%d accepted in %v, bound %.1f", n, elapsed, bound)
	if float64(n) > bound {
		t.Fatalf("%d accepted, bound %.1f", n, bound)
	}
	if n < 4000 {
		t.Fatalf("%d accepted, want about 4,110 (the quota is not being used)", n)
	}
}

// Instances recounts on its own: an instance that stops drops out of the gauge within
// 11 s even if the key sends nothing more. Paced is set only for a valid instance header.
func TestInstancesWithoutRequests(t *testing.T) {
	c := &fakeClock{t: t0}
	l := NewLimiter(c.now)
	lim := &Limit{Rate: 400, Burst: 100}
	if d := l.Allow("tenant-b", lim, "p1"); !d.Paced {
		t.Fatal("a valid instance ID is not Paced")
	}
	if d := l.Allow("tenant-b", lim, "not valid!"); d.Paced {
		t.Fatal("an invalid instance ID is Paced")
	}
	if d := l.Allow("tenant-b", lim, ""); d.Paced {
		t.Fatal("no instance ID is Paced")
	}
	c.set(t0.Add(time.Second))
	if n := l.Instances()["tenant-b"]; n != 2 { // p1 and "-"
		t.Fatalf("instances %d, want 2", n)
	}
	c.set(t0.Add(11*time.Second + time.Millisecond))
	if n := l.Instances()["tenant-b"]; n != 0 {
		t.Fatalf("instances %d after 11 s of silence, want 0", n)
	}
}
