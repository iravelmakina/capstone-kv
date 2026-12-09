package capstonekv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	mrand "math/rand/v2"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// Pacing and 429 retries (Bonus 1, ADR-0047, ADR-0052 decision 7). One limiter per
// process, shared by its threads, set by kv.ratelimit:
//
//	off  (default) no pacing; 429s are still retried
//	<n>  n requests per second, burst max(1, n/10)
//	auto from the coordinator's answers: 0.9 × KV-Quota-Limit / KV-Quota-Instances, burst
//	     max(1, min(rate/10, 0.9 × KV-Quota-Burst / KV-Quota-Instances)); the process names
//	     itself in KV-Client-Instance and sends its first request alone
const propRateLimit = "kv.ratelimit"

// maxRetries is how many times a request refused with 429 is sent again.
const maxRetries = 3

type pacer struct {
	auto     bool
	lim      *rate.Limiter // nil: off
	instance string        // auto: this process's KV-Client-Instance

	// auto: the first request goes alone; the others wait until its answer is in.
	firstTaken atomic.Bool
	firstDone  chan struct{}
	firstOnce  sync.Once

	mu        sync.Mutex
	limit     float64 // the latest KV-Quota-Limit seen; 0: none
	instances int     // the latest KV-Quota-Instances seen
	rnd       *mrand.Rand

	refused, retries, failed atomic.Int64
	waited                   atomic.Int64 // ns waited for tokens and before retries

	sleep func(ctx context.Context, d time.Duration) error // tests replace it
	out   io.Writer                                        // the summary line; os.Stdout
}

// newPacer parses kv.ratelimit.
func newPacer(mode string, out io.Writer) (*pacer, error) {
	p := &pacer{firstDone: make(chan struct{}), rnd: mrand.New(mrand.NewPCG(seed(), seed())), sleep: sleepCtx, out: out}
	switch mode {
	case "", "off":
	case "auto":
		p.auto = true
		p.lim = rate.NewLimiter(rate.Inf, 1) // no pacing until an answer carries a quota
		b := make([]byte, 8)
		rand.Read(b)
		p.instance = "kvbench-" + hex.EncodeToString(b)
	default:
		n, err := strconv.ParseFloat(mode, 64)
		if err != nil || !(n > 0) || math.IsInf(n, 0) {
			return nil, fmt.Errorf("%s=%q: want off, auto or a rate above 0", propRateLimit, mode)
		}
		p.lim = rate.NewLimiter(rate.Limit(n), max(1, int(n/10)))
	}
	return p, nil
}

func seed() uint64 {
	b := make([]byte, 8)
	rand.Read(b)
	return uint64(b[0]) | uint64(b[1])<<8 | uint64(b[2])<<16 | uint64(b[3])<<24 |
		uint64(b[4])<<32 | uint64(b[5])<<40 | uint64(b[6])<<48 | uint64(b[7])<<56
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// send sends the request newReq makes, pacing it and retrying a 429 up to 3 times: retry
// k sleeps the advertised wait plus a random time up to J × 2^(k−1), with
// J = max(wait, 10 × instances / limit) (the wait alone without quota headers). Every
// attempt waits for the limiter. The answer is returned as it is; a 429 still refused
// after the retries is returned too, and counted as failed.
func (p *pacer) send(ctx context.Context, c *http.Client, newReq func() (*http.Request, error)) (*http.Response, error) {
	for k := 0; ; k++ {
		if err := p.take(ctx); err != nil {
			p.release()
			return nil, err
		}
		req, err := newReq()
		if err != nil {
			p.release()
			return nil, err
		}
		if p.instance != "" {
			req.Header.Set("KV-Client-Instance", p.instance)
		}
		resp, err := c.Do(req)
		if err == nil {
			p.observe(resp.Header)
		}
		p.release() // answered, or failed: the others may go
		if err != nil || resp.StatusCode != http.StatusTooManyRequests {
			return resp, err
		}
		p.refused.Add(1)
		if k == maxRetries {
			p.failed.Add(1)
			return resp, nil
		}
		wait := retryAfter(resp)
		d := wait + p.jitter(wait, k)
		p.retries.Add(1)
		p.waited.Add(int64(d))
		if err := p.sleep(ctx, d); err != nil {
			return nil, err
		}
	}
}

// release lets the other threads go after the first request (auto). Called once that
// request has its answer, and on any early return, so no thread waits forever.
func (p *pacer) release() { p.firstOnce.Do(func() { close(p.firstDone) }) }

// take waits for the process's limiter; in auto, every request but the first also waits
// for the first one's answer.
func (p *pacer) take(ctx context.Context) error {
	if p.lim == nil {
		return nil
	}
	if p.auto && !p.firstTaken.CompareAndSwap(false, true) {
		select {
		case <-p.firstDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	start := time.Now()
	err := p.lim.Wait(ctx)
	p.waited.Add(int64(time.Since(start)))
	return err
}

// observe sets an auto limiter from an answer's quota headers; without them (a key with no
// quota) it stops pacing.
func (p *pacer) observe(h http.Header) {
	limit, err1 := strconv.ParseFloat(h.Get("KV-Quota-Limit"), 64)
	burst, err2 := strconv.Atoi(h.Get("KV-Quota-Burst"))
	instances, err3 := strconv.Atoi(h.Get("KV-Quota-Instances"))
	ok := err1 == nil && err2 == nil && err3 == nil && limit > 0 && instances > 0
	p.mu.Lock()
	if ok {
		p.limit, p.instances = limit, instances
	} else {
		p.limit, p.instances = 0, 0
	}
	p.mu.Unlock()
	if !p.auto {
		return
	}
	if !ok {
		if p.lim.Limit() != rate.Inf {
			p.lim.SetLimit(rate.Inf)
		}
		return
	}
	r := 0.9 * limit / float64(instances)
	b := max(1, int(math.Min(r/10, 0.9*float64(burst)/float64(instances))))
	if p.lim.Limit() != rate.Limit(r) {
		p.lim.SetLimit(rate.Limit(r))
	}
	if p.lim.Burst() != b {
		p.lim.SetBurst(b)
	}
}

// jitter is a random time up to J × 2^k for retry k+1.
func (p *pacer) jitter(wait time.Duration, k int) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	j := wait
	if p.limit > 0 && p.instances > 0 {
		j = max(wait, time.Duration(10*float64(p.instances)/p.limit*float64(time.Second)))
	}
	window := j << k
	if window <= 0 {
		return 0
	}
	return time.Duration(p.rnd.Int64N(int64(window)))
}

// retryAfter reads a 429's wait: retryAfterMs from its body, else Retry-After seconds, else
// one second. The body is read and closed; the caller gets the response with an empty body.
func retryAfter(resp *http.Response) time.Duration {
	var body struct {
		RetryAfterMs int64 `json:"retryAfterMs"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body)
	drain(resp)
	if body.RetryAfterMs > 0 {
		return time.Duration(body.RetryAfterMs) * time.Millisecond
	}
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	return time.Second
}

// summary is the throttling line printed when the run ends, also when nothing was refused.
func (p *pacer) summary() string {
	paced := "off"
	if p.lim != nil {
		if l := p.lim.Limit(); l == rate.Inf {
			paced = "unpaced"
		} else {
			paced = fmt.Sprintf("%.1f/s burst %d", float64(l), p.lim.Burst())
		}
	}
	return fmt.Sprintf("throttling: 429s %d, retries %d, failed after %d retries %d, waited %s, last pace %s",
		p.refused.Load(), p.retries.Load(), maxRetries, p.failed.Load(),
		time.Duration(p.waited.Load()).Round(time.Millisecond), paced)
}
