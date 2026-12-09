package quota

// L1s (task 2.3, ADR-0052 decision 9): the brief's algorithms run on the same fake-clock
// traces, so ADR-0045's comparison is shown in code rather than argued. Every limiter is
// set to 100 requests per second: the token bucket and the leaky bucket with a burst (or
// queue) of 50, as tenant-a's quota; the window algorithms with a limit of 100 per 1 s
// window, their natural form. Run with -v to print the tables for docs/bonus1/throttling.md.

import (
	"container/heap"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	simRate   = 100              // requests per second, every algorithm
	simBurst  = 50               // token bucket burst, leaky bucket size
	simWindow = time.Second      // window algorithms: simRate per window
	simTries  = 4                // the first attempt and 3 retries (ADR-0047)
	tick      = time.Millisecond // the sliding counter's wait is searched in these steps
)

// simLimiter answers a request arriving at offset at (from t0): ok and the time it goes on
// (later than at when it waits), or refused and the wait it advertises.
type simLimiter interface {
	offer(at time.Duration) (ok bool, served time.Duration, wait time.Duration)
}

// tokenSim is our Bucket; maxDelay 0 is the plain token bucket, 25 ms what the coordinator
// runs (ADR-0052).
type tokenSim struct {
	b        *Bucket
	maxDelay time.Duration
}

func (s *tokenSim) offer(at time.Duration) (bool, time.Duration, time.Duration) {
	delay, wait, ok := s.b.Reserve(t0.Add(at), s.maxDelay)
	if !ok {
		return false, 0, wait
	}
	return true, at + delay, 0
}

// meterSim is the leaky bucket as a meter (GCRA), written from its own definition: a level
// that drains at rate r; a request passes if one more unit fits under the size.
type meterSim struct {
	level float64
	last  time.Duration
}

func (s *meterSim) offer(at time.Duration) (bool, time.Duration, time.Duration) {
	if at > s.last {
		s.level = math.Max(0, s.level-simRate*(at-s.last).Seconds())
		s.last = at
	}
	if s.level+1 <= simBurst+epsilon {
		s.level++
		return true, at, 0
	}
	return false, 0, seconds((s.level + 1 - simBurst) / simRate)
}

// queueSim is the leaky bucket as a queue: requests leave one every 1/r, at most simBurst
// wait; a request that finds the queue full is refused and told when the next one leaves.
type queueSim struct {
	waiting []time.Duration // departure times still ahead, in order
	last    time.Duration   // the last departure; -1/r at the start
}

func newQueueSim() *queueSim { return &queueSim{last: -time.Second / simRate} }

func (s *queueSim) offer(at time.Duration) (bool, time.Duration, time.Duration) {
	for len(s.waiting) > 0 && s.waiting[0] <= at {
		s.waiting = s.waiting[1:]
	}
	if len(s.waiting) >= simBurst {
		return false, 0, s.waiting[0] - at
	}
	leave := max(at, s.last+time.Second/simRate)
	s.last = leave
	if leave > at {
		s.waiting = append(s.waiting, leave)
	}
	return true, leave, 0
}

// fixedSim counts per window [k·W, (k+1)·W); the refused wait until the window ends.
type fixedSim struct {
	window int64
	count  int
}

func (s *fixedSim) offer(at time.Duration) (bool, time.Duration, time.Duration) {
	if w := int64(at / simWindow); w != s.window {
		s.window, s.count = w, 0
	}
	if s.count < simRate {
		s.count++
		return true, at, 0
	}
	return false, 0, time.Duration(s.window+1)*simWindow - at
}

// logSim keeps the time of every accepted request in the last window.
type logSim struct{ log []time.Duration }

func (s *logSim) offer(at time.Duration) (bool, time.Duration, time.Duration) {
	for len(s.log) > 0 && s.log[0] <= at-simWindow {
		s.log = s.log[1:]
	}
	if len(s.log) < simRate {
		s.log = append(s.log, at)
		return true, at, 0
	}
	return false, 0, s.log[0] + simWindow - at
}

// counterSim weights the previous window's count by how much of it the sliding window
// still covers: prev × (1 − elapsed/W) + current.
type counterSim struct {
	window      int64
	prev, count float64
}

// estimate is the weighted count at at, with the windows moved on to at's.
func (s counterSim) estimate(at time.Duration) (counterSim, float64) {
	w := int64(at / simWindow)
	switch {
	case w == s.window+1:
		s.prev, s.count = s.count, 0
	case w > s.window+1:
		s.prev, s.count = 0, 0
	}
	s.window = w
	elapsed := (at - time.Duration(w)*simWindow).Seconds() / simWindow.Seconds()
	return s, s.prev*(1-elapsed) + s.count
}

func (s *counterSim) offer(at time.Duration) (bool, time.Duration, time.Duration) {
	next, est := s.estimate(at)
	if est+1 <= simRate+epsilon {
		next.count++
		*s = next
		return true, at, 0
	}
	*s = next
	// The wait has no closed form across a window edge: search it in 1 ms steps.
	for wait := tick; ; wait += tick {
		if _, e := s.estimate(at + wait); e+1 <= simRate+epsilon {
			return false, 0, wait
		}
	}
}

// algorithms in the order of the tables; new returns a fresh limiter (an idle key).
var algorithms = []struct {
	name string
	new  func() simLimiter
}{
	{"leaky bucket (queue)", func() simLimiter { return newQueueSim() }},
	{"leaky bucket (meter)", func() simLimiter { return &meterSim{} }},
	{"token bucket", func() simLimiter { return &tokenSim{b: NewBucket(simRate, simBurst, t0)} }},
	{"token bucket + 25 ms delay", func() simLimiter {
		return &tokenSim{b: NewBucket(simRate, simBurst, t0), maxDelay: MaxDelay}
	}},
	{"fixed window", func() simLimiter { return &fixedSim{} }},
	{"sliding log", func() simLimiter { return &logSim{} }},
	{"sliding counter", func() simLimiter { return &counterSim{} }},
}

// trace is a list of first attempts; retries says whether a refused client tries again
// after the advertised wait (up to 3 times, no jitter: the worst case).
type trace struct {
	name     string
	arrivals []time.Duration
	retries  bool
}

func every(from, to time.Duration, perSecond int) []time.Duration {
	var out []time.Duration
	for i := 0; ; i++ {
		at := from + time.Duration(i)*time.Second/time.Duration(perSecond)
		if at >= to {
			return out
		}
		out = append(out, at)
	}
}

func repeat(at time.Duration, n int) []time.Duration {
	out := make([]time.Duration, n)
	for i := range out {
		out[i] = at
	}
	return out
}

var traces = []trace{
	// 150/s against 100/s for 10 s.
	{name: "steady excess: 150/s for 10 s", arrivals: every(0, 10*time.Second, 150)},
	// ADR-0045's example: 100 at 0.99 s and 100 at 1.01 s.
	{name: "burst at a window edge: 100 at 0.99 s, 100 at 1.01 s",
		arrivals: append(repeat(990*ms, 100), repeat(1010*ms, 100)...)},
	// 100/s (the quota) for 2 s, idle 5 s, then 300 at once.
	{name: "idle then burst: 100/s for 2 s, idle 5 s, 300 at 7 s",
		arrivals: append(every(0, 2*time.Second, 100), repeat(7*time.Second, 300)...)},
	// 200 clients at once, each retrying a refusal after the advertised wait.
	{name: "synchronised retries: 200 clients at 1 s, up to 3 retries after the advertised wait",
		arrivals: repeat(time.Second, 200), retries: true},
}

// attempt is one request in the event queue.
type attempt struct {
	at     time.Duration
	client int
	try    int // 1 = first attempt
	seq    int // order among attempts at the same time
}

type attempts []attempt

func (q attempts) Len() int { return len(q) }
func (q attempts) Less(i, j int) bool {
	return q[i].at < q[j].at || q[i].at == q[j].at && q[i].seq < q[j].seq
}
func (q attempts) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *attempts) Push(x any)   { *q = append(*q, x.(attempt)) }
func (q *attempts) Pop() any {
	old := *q
	a := old[len(old)-1]
	*q = old[:len(old)-1]
	return a
}

// outcome is one attempt's answer, in the order the limiter saw them.
type outcome struct {
	at, served, wait time.Duration
	ok               bool
}

func run(l simLimiter, tr trace) []outcome {
	q := &attempts{}
	seq := 0
	for i, at := range tr.arrivals {
		heap.Push(q, attempt{at: at, client: i, try: 1, seq: seq})
		seq++
	}
	var out []outcome
	for q.Len() > 0 {
		a := heap.Pop(q).(attempt)
		ok, served, wait := l.offer(a.at)
		out = append(out, outcome{at: a.at, served: served, wait: wait, ok: ok})
		if !ok && tr.retries && a.try < simTries {
			heap.Push(q, attempt{at: a.at + wait, client: a.client, try: a.try + 1, seq: seq})
			seq++
		}
	}
	return out
}

// result is one row of a table.
type result struct {
	attempts, accepted int
	maxIn1s            int           // most requests going on within any 1 s
	refusedRun         int           // most attempts refused in a row: how refusals cluster
	refusedSpan        time.Duration // the time that run covers
	maxDelay           time.Duration // longest a request waited before going on
	lastServed         time.Duration
}

func measure(out []outcome) result {
	r := result{attempts: len(out)}
	var served []time.Duration
	var runStart time.Duration
	runLen := 0
	for _, o := range out {
		if o.ok {
			r.accepted++
			served = append(served, o.served)
			r.maxDelay = max(r.maxDelay, o.served-o.at)
			r.lastServed = max(r.lastServed, o.served)
			runLen = 0
			continue
		}
		if runLen == 0 {
			runStart = o.at
		}
		runLen++
		if runLen > r.refusedRun {
			r.refusedRun, r.refusedSpan = runLen, o.at-runStart
		}
	}
	slices.Sort(served)
	for i, j := 0, 0; j < len(served); j++ {
		for served[j]-served[i] >= time.Second {
			i++
		}
		r.maxIn1s = max(r.maxIn1s, j-i+1)
	}
	return r
}

// TestSimulateAlgorithms prints one table per trace and checks ADR-0045's claims.
func TestSimulateAlgorithms(t *testing.T) {
	var doc strings.Builder
	for _, tr := range traces {
		fmt.Fprintf(&doc, "\n**%s** (%d clients)\n\n", tr.name, len(tr.arrivals))
		doc.WriteString("| Algorithm | Attempts | Accepted | Most in any 1 s | Most refused in a row (over) | Longest wait before going on | Last accepted at |\n")
		doc.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
		rows := map[string]result{}
		outs := map[string][]outcome{}
		for _, a := range algorithms {
			out := run(a.new(), tr)
			r := measure(out)
			rows[a.name], outs[a.name] = r, out
			fmt.Fprintf(&doc, "| %s | %d | %d | %d | %d (%v) | %v | %v |\n", a.name, r.attempts, r.accepted,
				r.maxIn1s, r.refusedRun, ms3(r.refusedSpan), ms3(r.maxDelay), ms3(r.lastServed))
		}

		// The meter and the token bucket give the same answer to every attempt (ADR-0045).
		if !slices.Equal(outs["leaky bucket (meter)"], outs["token bucket"]) {
			t.Errorf("%s: the meter and the token bucket differ", tr.name)
		}
		// The sliding log never lets more than the limit through in any window.
		if r := rows["sliding log"]; r.maxIn1s > simRate {
			t.Errorf("%s: sliding log let %d through in 1 s", tr.name, r.maxIn1s)
		}
		// The queue's output is smooth and its wait bounded by its size.
		if r := rows["leaky bucket (queue)"]; r.maxIn1s > simRate+1 || r.maxDelay > simBurst*time.Second/simRate {
			t.Errorf("%s: queue sent %d in 1 s, waited up to %v", tr.name, r.maxIn1s, r.maxDelay)
		}
		// The token buckets stay within burst + rate × (T + delay) over the whole trace.
		for name, d := range map[string]time.Duration{"token bucket": 0, "token bucket + 25 ms delay": MaxDelay} {
			r := rows[name]
			if bound := simBurst + simRate*(r.lastServed+d).Seconds(); float64(r.accepted) > bound {
				t.Errorf("%s: %s accepted %d, bound %.1f", tr.name, name, r.accepted, bound)
			}
		}
	}

	// ADR-0045's edge example: the fixed window lets 200 through within 20 ms.
	if r := measure(run(&fixedSim{}, traces[1])); r.maxIn1s != 2*simRate {
		t.Errorf("fixed window at the edge: %d in 1 s, want %d", r.maxIn1s, 2*simRate)
	}
	// Clients refused by the fixed window are all told the same wait and come back together.
	waits := map[time.Duration]int{}
	for _, o := range run(&fixedSim{}, traces[3]) {
		if !o.ok {
			waits[o.at+o.wait]++
		}
	}
	if len(waits) != 1 {
		t.Errorf("fixed window: refused clients return at %d different times, want 1", len(waits))
	}
	t.Log(doc.String())
}

// ms3 rounds a duration to the millisecond for the tables.
func ms3(d time.Duration) time.Duration { return d.Round(time.Millisecond) }
