package capstonekv

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

// server answers item reads with answer(n, r), n counting requests from 1.
func server(t *testing.T, answer func(n int64, w http.ResponseWriter, r *http.Request)) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer(n.Add(1), w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func quota(w http.ResponseWriter, limit, burst, instances string) {
	w.Header().Set("KV-Quota-Limit", limit)
	w.Header().Set("KV-Quota-Burst", burst)
	w.Header().Set("KV-Quota-Instances", instances)
}

func refuse(w http.ResponseWriter, ms string) {
	w.Header().Set("Retry-After", "1")
	w.WriteHeader(http.StatusTooManyRequests)
	io.WriteString(w, `{"error":"quota exceeded","retryAfterMs":`+ms+`}`)
}

// newDB is a binding on srv with kv.ratelimit = mode; its sleeps before retries are
// recorded, not slept.
func newDB(t *testing.T, srv *httptest.Server, mode string) (*kvDB, *[]time.Duration, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	p, err := newPacer(mode, &out)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	slept := &[]time.Duration{}
	p.sleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		*slept = append(*slept, d)
		mu.Unlock()
		return nil
	}
	return &kvDB{base: srv.URL, client: srv.Client(), pace: p}, slept, &out
}

func read(t *testing.T, db *kvDB) error {
	t.Helper()
	_, err := db.Read(context.Background(), "usertable", "user1", nil)
	return err
}

// Spec "Auto with four instances" and "Small server burst": the pace and the burst come
// from the latest answer's quota headers.
func TestAutoPacesFromTheQuotaHeaders(t *testing.T) {
	headers := [][3]string{{"400", "100", "4"}, {"1000", "10", "1"}}
	srv, _ := server(t, func(n int64, w http.ResponseWriter, _ *http.Request) {
		h := headers[min(n, 2)-1]
		quota(w, h[0], h[1], h[2])
		io.WriteString(w, `{}`)
	})
	db, _, _ := newDB(t, srv, "auto")
	read(t, db)
	if l, b := db.pace.lim.Limit(), db.pace.lim.Burst(); l != 90 || b != 9 {
		t.Fatalf("limit 400, burst 100, 4 instances: paced at %v with burst %d, want 90 and 9", l, b)
	}
	read(t, db)
	if l, b := db.pace.lim.Limit(), db.pace.lim.Burst(); l != 900 || b != 9 {
		t.Fatalf("limit 1000, burst 10, 1 instance: paced at %v with burst %d, want 900 and 9", l, b)
	}
}

// Spec "Key without a quota": in auto, answers without quota headers mean no pacing, also
// when the key had a quota before (it was removed from the keys file while running).
func TestAutoWithoutAQuotaDoesNotPace(t *testing.T) {
	srv, _ := server(t, func(n int64, w http.ResponseWriter, _ *http.Request) {
		if n == 2 {
			quota(w, "400", "100", "1")
		}
		io.WriteString(w, `{}`)
	})
	db, _, _ := newDB(t, srv, "auto")
	read(t, db)
	if l := db.pace.lim.Limit(); l != rate.Inf {
		t.Fatalf("paced at %v after an answer without a quota", l)
	}
	read(t, db)
	if l := db.pace.lim.Limit(); l != 360 {
		t.Fatalf("paced at %v with a quota of 400, want 360", l)
	}
	read(t, db)
	if l := db.pace.lim.Limit(); l != rate.Inf {
		t.Fatalf("still paced at %v after the quota went away", l)
	}
}

// Static modes: n/s with burst max(1, n/10); off has no limiter; anything else is refused.
func TestStaticAndOffModes(t *testing.T) {
	for mode, want := range map[string][2]float64{"100": {100, 10}, "5": {5, 1}, "0.5": {0.5, 1}} {
		p, err := newPacer(mode, io.Discard)
		if err != nil || float64(p.lim.Limit()) != want[0] || float64(p.lim.Burst()) != want[1] {
			t.Errorf("%s: %v, limit %v burst %d; want %v and %v", mode, err, p.lim.Limit(), p.lim.Burst(), want[0], want[1])
		}
	}
	for _, mode := range []string{"", "off"} {
		if p, err := newPacer(mode, io.Discard); err != nil || p.lim != nil || p.instance != "" {
			t.Errorf("%q: %v, want no limiter and no instance ID", mode, err)
		}
	}
	for _, mode := range []string{"0", "-1", "fast", "Inf"} {
		if _, err := newPacer(mode, io.Discard); err == nil {
			t.Errorf("%q accepted", mode)
		}
	}
}

// Spec "Static rate", retries included: at 20/s with a burst of 2, a read refused twice
// takes three tokens, so the third attempt waits about 50 ms for its token.
func TestRetriesWaitForTheLimiter(t *testing.T) {
	srv, _ := server(t, func(n int64, w http.ResponseWriter, _ *http.Request) {
		if n <= 2 {
			refuse(w, "1")
			return
		}
		io.WriteString(w, `{}`)
	})
	db, _, _ := newDB(t, srv, "20")
	start := time.Now()
	if err := read(t, db); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < 40*time.Millisecond {
		t.Fatalf("took %v: the retries didn't wait for the limiter", took)
	}
}

// Spec "The first request goes alone": 96 threads in auto; one request reaches the server
// before it answers; all carry the same instance ID.
func TestFirstRequestGoesAlone(t *testing.T) {
	release := make(chan struct{})
	var ids sync.Map
	srv, n := server(t, func(k int64, w http.ResponseWriter, r *http.Request) {
		ids.Store(r.Header.Get("KV-Client-Instance"), true)
		if k == 1 {
			<-release
		}
		quota(w, "400000", "100000", "1") // fast enough not to slow the test down
		io.WriteString(w, `{}`)
	})
	db, _, _ := newDB(t, srv, "auto")
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) }) // before srv.Close, if the test fails
	var wg sync.WaitGroup
	for i := 0; i < 96; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); read(t, db) }()
	}
	time.Sleep(200 * time.Millisecond)
	if got := n.Load(); got != 1 {
		t.Fatalf("%d requests sent before the first answer, want 1", got)
	}
	once.Do(func() { close(release) })
	wg.Wait()
	if got := n.Load(); got != 96 {
		t.Fatalf("%d requests in all, want 96", got)
	}
	count := 0
	ids.Range(func(k, _ any) bool {
		count++
		if !strings.HasPrefix(k.(string), "kvbench-") {
			t.Errorf("instance ID %q", k)
		}
		return true
	})
	if count != 1 {
		t.Fatalf("%d instance IDs, want 1", count)
	}
}

// Spec "One refusal": tenant-b (limit 400, 4 instances) answers 429 with retryAfterMs 20,
// then 200. One success, after 20 ms + up to J = max(20 ms, 10 × 4 / 400 s) = 100 ms.
func TestOneRefusalThenSuccess(t *testing.T) {
	srv, _ := server(t, func(n int64, w http.ResponseWriter, _ *http.Request) {
		quota(w, "400", "100", "4")
		if n == 1 {
			refuse(w, "20")
			return
		}
		io.WriteString(w, `{}`)
	})
	db, slept, _ := newDB(t, srv, "off")
	if err := read(t, db); err != nil {
		t.Fatalf("read after one 429: %v", err)
	}
	if len(*slept) != 1 || (*slept)[0] < 20*time.Millisecond || (*slept)[0] >= 120*time.Millisecond {
		t.Fatalf("slept %v, want one sleep in [20ms, 120ms)", *slept)
	}
	if s := db.pace.summary(); !strings.Contains(s, "429s 1, retries 1, failed after 3 retries 0") {
		t.Fatalf("summary %q", s)
	}
	// The window is J = 100 ms, not the 20 ms wait: some of 200 draws pass 50 ms.
	most := time.Duration(0)
	for i := 0; i < 200; i++ {
		most = max(most, db.pace.jitter(20*time.Millisecond, 0))
	}
	if most < 50*time.Millisecond || most >= 100*time.Millisecond {
		t.Fatalf("largest of 200 jitters %v, want within J = 100ms and above 50ms", most)
	}
}

// Spec "Refused every time": four 429s are one failure, and no fifth request. Without
// quota headers J is the wait (20 ms): retry k sleeps 20 ms + up to 20 ms × 2^(k−1).
func TestFourRefusalsFail(t *testing.T) {
	srv, n := server(t, func(_ int64, w http.ResponseWriter, _ *http.Request) { refuse(w, "20") })
	db, slept, _ := newDB(t, srv, "off")
	err := read(t, db)
	if err == nil || !strings.Contains(err.Error(), "status 429") {
		t.Fatalf("error %v, want the 429", err)
	}
	if got := n.Load(); got != 4 {
		t.Fatalf("%d requests, want 4", got)
	}
	for k, d := range *slept {
		if hi := 20*time.Millisecond + 20*time.Millisecond<<k; d < 20*time.Millisecond || d >= hi {
			t.Errorf("retry %d slept %v, want [20ms, %v)", k+1, d, hi)
		}
	}
	if len(*slept) != 3 || db.pace.failed.Load() != 1 {
		t.Fatalf("%d sleeps, %d failed; want 3 and 1", len(*slept), db.pace.failed.Load())
	}
}

// Spec "Retries spread out": 100 requests refused together with the same retryAfterMs
// retry spread over the 20 ms jitter window, not in the same millisecond. Each item is
// refused once, on its first request.
func TestRetriesSpreadOut(t *testing.T) {
	var seen sync.Map
	srv, _ := server(t, func(_ int64, w http.ResponseWriter, r *http.Request) {
		if _, again := seen.LoadOrStore(r.URL.Path, true); !again {
			refuse(w, "20")
			return
		}
		io.WriteString(w, `{}`)
	})
	db, slept, _ := newDB(t, srv, "off")
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db.Read(context.Background(), "usertable", "user"+strconv.Itoa(i), nil)
		}()
	}
	wg.Wait()
	perMs := map[time.Duration]int{}
	most := 0
	for _, d := range *slept {
		ms := (d - 20*time.Millisecond) / time.Millisecond
		perMs[ms]++
		most = max(most, perMs[ms])
	}
	if len(*slept) != 100 || len(perMs) < 15 || most > 20 {
		t.Fatalf("%d first retries over %d distinct ms, at most %d in one ms; want 100 spread over the 20 ms window",
			len(*slept), len(perMs), most)
	}
}

// Spec "Summary line": printed at Close, also when nothing was refused.
func TestSummaryLine(t *testing.T) {
	srv, _ := server(t, func(_ int64, w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{}`) })
	db, _, out := newDB(t, srv, "off")
	read(t, db)
	db.Close()
	if got := out.String(); got != "throttling: 429s 0, retries 0, failed after 3 retries 0, waited 0s, last pace off\n" {
		t.Fatalf("summary %q", got)
	}
}
