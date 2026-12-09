package coordinator

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iravelmakina/capstone-kv/internal/auth"
	"github.com/iravelmakina/capstone-kv/internal/quota"
)

// quotaClock is the limiter's clock in these tests: it moves only when a test moves it,
// so a bucket's tokens don't depend on how fast the requests run.
type quotaClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *quotaClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *quotaClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// quotaSetup is a one-shard cluster with a table "users", item u1 = {"a":1}, and keys:
//
//	ops-key       ops       every scope  no quota
//	a-key         tenant-a  read, write  100/s, burst 50
//	b-key         tenant-b  read, write  400/s, burst 100
//	slow-key      slow      read         20/s, burst 3 (a token is 50 ms away: never waited for)
type quotaSetup struct {
	c      *cluster
	clock  *quotaClock
	mu     sync.Mutex
	slept  []time.Duration // the delays the coordinator would have slept, in order
	item   string          // URL of u1
	health string          // the coordinator's base URL
}

func newQuotaSetup(t *testing.T) *quotaSetup {
	t.Helper()
	c := newCluster(t, 1, true)
	path := filepath.Join(t.TempDir(), "keys.json")
	os.WriteFile(path, []byte(`[
		{"name":"ops","sha256":"`+auth.Hash("ops-key")+`","scopes":["read","write","delete","admin"]},
		{"name":"tenant-a","sha256":"`+auth.Hash("a-key")+`","scopes":["read","write"],"quota":{"rate":100,"burst":50}},
		{"name":"tenant-b","sha256":"`+auth.Hash("b-key")+`","scopes":["read","write"],"quota":{"rate":400,"burst":100}},
		{"name":"slow","sha256":"`+auth.Hash("slow-key")+`","scopes":["read"],"quota":{"rate":20,"burst":3}}]`), 0o600)
	keys, err := auth.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s := &quotaSetup{c: c, clock: &quotaClock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)},
		item: c.coord.URL + "/v1/tables/users/items/u1", health: c.coord.URL}
	c.obj.UseKeys(keys)
	c.obj.limiter = quota.NewLimiter(s.clock.now)
	c.obj.sleep = func(d time.Duration) {
		s.mu.Lock()
		s.slept = append(s.slept, d)
		s.mu.Unlock()
	}
	if code, _ := s.do(t, "POST", c.coord.URL+"/v1/tables", `{"name":"users","partitionKey":"userId"}`, "ops-key", ""); code.StatusCode != 201 {
		t.Fatalf("create table: %d", code.StatusCode)
	}
	if resp, _ := s.do(t, "PUT", s.item, `{"a":1}`, "ops-key", ""); resp.StatusCode != 200 {
		t.Fatalf("put u1: %d", resp.StatusCode)
	}
	return s
}

// do sends one request with a key and, if instance isn't empty, a KV-Client-Instance.
func (s *quotaSetup) do(t *testing.T, method, url, body, key, instance string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if instance != "" {
		req.Header.Set(HeaderClientInstance, instance)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// times sends n GETs of u1 with key and fails unless each is answered want.
func (s *quotaSetup) times(t *testing.T, n int, key string, want int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		if resp, body := s.do(t, "GET", s.item, "", key, ""); resp.StatusCode != want {
			t.Fatalf("GET %d of %d with %s = %d %s, want %d", i, n, key, resp.StatusCode, body, want)
		}
	}
}

func (s *quotaSetup) delays() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.slept...)
}

// Spec "A refusal for scope costs a token", and ADR-0052 decision 2: a 401 has no key and
// takes no token; a 403 takes one.
func TestQuota401TakesNoToken403TakesOne(t *testing.T) {
	s := newQuotaSetup(t)
	for i := 0; i < 10; i++ {
		if resp, _ := s.do(t, "GET", s.item, "", "not-a-key", ""); resp.StatusCode != 401 {
			t.Fatalf("unknown key = %d, want 401", resp.StatusCode)
		} else if resp.Header.Get("KV-Quota-Limit") != "" {
			t.Fatal("a 401 carries quota headers")
		}
	}
	// slow has 3 tokens and no write scope: the PUT is refused with 403 and spends one.
	resp, _ := s.do(t, "PUT", s.item, `{"a":2}`, "slow-key", "")
	if resp.StatusCode != 403 {
		t.Fatalf("PUT without the write scope = %d, want 403", resp.StatusCode)
	}
	if resp.Header.Get("KV-Quota-Limit") != "20" {
		t.Fatalf("the 403 to a limited key has KV-Quota-Limit %q, want 20", resp.Header.Get("KV-Quota-Limit"))
	}
	s.times(t, 2, "slow-key", 200)
	s.times(t, 1, "slow-key", 429) // without the 403's token this one would be the third 200
}

// Spec "Health is never limited": health and version have no key and never reach the
// limiter, even while a key is refused.
func TestHealthNeverLimited(t *testing.T) {
	s := newQuotaSetup(t)
	s.times(t, 3, "slow-key", 200)
	s.times(t, 1, "slow-key", 429)
	for _, path := range []string{"/health", "/health/live", "/health/ready", "/version"} {
		for i := 0; i < 250; i++ {
			if resp, _ := s.do(t, "GET", s.health+path, "", "", ""); resp.StatusCode == 429 {
				t.Fatalf("%s answered 429", path)
			}
		}
	}
}

// Spec "Quota headers on success" and "No headers without a quota". The instance count
// is recomputed when a second old, so the second instance shows on the next count.
func TestQuotaHeaders(t *testing.T) {
	s := newQuotaSetup(t)
	resp, _ := s.do(t, "GET", s.item, "", "ops-key", "")
	for name := range resp.Header {
		if strings.HasPrefix(name, "Kv-Quota-") {
			t.Fatalf("ops, which has no quota, got %s", name)
		}
	}
	s.do(t, "GET", s.item, "", "b-key", "proc-1")
	s.do(t, "GET", s.item, "", "b-key", "proc-2")
	s.clock.add(time.Second)
	resp, _ = s.do(t, "GET", s.item, "", "b-key", "proc-1")
	if resp.StatusCode != 200 {
		t.Fatalf("GET = %d", resp.StatusCode)
	}
	for name, want := range map[string]string{"KV-Quota-Limit": "400", "KV-Quota-Burst": "100", "KV-Quota-Instances": "2"} {
		if got := resp.Header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

// Spec "Just over the rate": tenant-b's bucket is empty and a request arrives 1 ms later.
// The token is 1.5 ms away, so the coordinator waits for it and the request succeeds.
func TestJustOverTheRateWaits(t *testing.T) {
	s := newQuotaSetup(t)
	s.times(t, 100, "b-key", 200)
	if d := s.delays(); len(d) != 0 {
		t.Fatalf("waited %v within the burst", d)
	}
	s.clock.add(time.Millisecond)
	s.times(t, 1, "b-key", 200)
	if d := s.delays(); len(d) != 1 || d[0] != 1500*time.Microsecond {
		t.Fatalf("waited %v, want one wait of 1.5ms", d)
	}
}

// Spec scenarios "Retry-After is rounded up", "Far over the rate" and "The wait counts
// the requests already waiting", and "Refusals counted per key".
func TestTooManyRequestsAnswer(t *testing.T) {
	s := newQuotaSetup(t)
	// tenant-a: 50 at once, then two wait (10 and 20 ms), then the next is 30 ms away.
	s.times(t, 52, "a-key", 200)
	resp, body := s.do(t, "GET", s.item, "", "a-key", "")
	if resp.StatusCode != 429 {
		t.Fatalf("53rd = %d, want 429", resp.StatusCode)
	}
	var got struct {
		Error        string `json:"error"`
		RetryAfterMs int64  `json:"retryAfterMs"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("body %q: %v", body, err)
	}
	if resp.Header.Get("Retry-After") != "1" || got.RetryAfterMs != 30 {
		t.Fatalf("Retry-After %q, retryAfterMs %d; want 1 and 30", resp.Header.Get("Retry-After"), got.RetryAfterMs)
	}
	if got.Error != "quota exceeded for key tenant-a: 100 requests/s, burst 50" {
		t.Fatalf("error %q", got.Error)
	}
	if resp.Header.Get("KV-Quota-Limit") != "100" || resp.Header.Get("KV-Quota-Burst") != "50" {
		t.Fatal("the 429 lacks the quota headers")
	}

	// tenant-b: 100 at once, 10 wait (2.5 ms apart, the 10th exactly 25 ms), the 11th is
	// refused at once, told 27.5 ms rounded up.
	s.times(t, 110, "b-key", 200)
	if d := s.delays(); len(d) != 12 || d[11] != 25*time.Millisecond {
		t.Fatalf("waits %v, want 2 for tenant-a and 10 for tenant-b, the last 25ms", d)
	}
	resp, body = s.do(t, "GET", s.item, "", "b-key", "")
	json.Unmarshal([]byte(body), &got)
	if resp.StatusCode != 429 || got.RetryAfterMs != 28 || resp.Header.Get("Retry-After") != "1" {
		t.Fatalf("tenant-b's 111th: %d, Retry-After %q, retryAfterMs %d; want 429, 1, 28",
			resp.StatusCode, resp.Header.Get("Retry-After"), got.RetryAfterMs)
	}

	m := scrapeCoordinator(s.c)
	for _, want := range []string{
		`kv_requests_total{op="read",code="429",shard="",principal="tenant-a"} 1`,
		`kv_requests_total{op="read",code="429",shard="",principal="tenant-b"} 1`,
		`kv_requests_total{op="read",code="200",shard="shard-1",principal="tenant-b"} 110`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics miss %q", want)
		}
	}
}

// Spec "Refused write is not applied": the 429 is answered before any replica is asked;
// after retryAfterMs the same PUT succeeds.
func TestRefusedPutNotApplied(t *testing.T) {
	s := newQuotaSetup(t)
	lsns := func() []uint64 {
		var out []uint64
		for _, id := range []string{"1a", "1b", "1c"} {
			out = append(out, s.c.nodes[id].r.Status().Last.LSN)
		}
		return out
	}
	deadline := time.Now().Add(2 * time.Second)
	for before := lsns(); before[0] != before[1] || before[1] != before[2]; before = lsns() {
		if time.Now().After(deadline) {
			t.Fatalf("replicas never caught up: %v", before)
		}
		time.Sleep(10 * time.Millisecond)
	}
	before := lsns()

	s.times(t, 52, "a-key", 200) // the bucket is now 30 ms from a token
	resp, body := s.do(t, "PUT", s.item, `{"a":2}`, "a-key", "")
	if resp.StatusCode != 429 {
		t.Fatalf("PUT = %d, want 429", resp.StatusCode)
	}
	time.Sleep(200 * time.Millisecond) // long enough for a write to reach every replica
	if after := lsns(); !equal(after, before) {
		t.Fatalf("replicas' last LSN %v → %v after a refused PUT", before, after)
	}
	if _, got := s.do(t, "GET", s.item, "", "ops-key", ""); !strings.Contains(got, `"a":1`) {
		t.Fatalf("item after a refused PUT: %s", got)
	}

	var r struct{ RetryAfterMs int64 }
	json.Unmarshal([]byte(body), &r)
	s.clock.add(time.Duration(r.RetryAfterMs) * time.Millisecond)
	if resp, _ := s.do(t, "PUT", s.item, `{"a":2}`, "a-key", ""); resp.StatusCode != 200 {
		t.Fatalf("PUT after retryAfterMs = %d, want 200", resp.StatusCode)
	}
	if _, got := s.do(t, "GET", s.item, "", "ops-key", ""); !strings.Contains(got, `"a":2`) {
		t.Fatalf("item after the retried PUT: %s", got)
	}
}

func equal(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ADR-0046 decision 7: a 429 writes no request line of its own; logThrottled writes one
// line per refused key, then starts counting again.
func TestThrottledLogging(t *testing.T) {
	s := newQuotaSetup(t)
	var buf syncBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(old)

	s.times(t, 3, "slow-key", 200)
	s.times(t, 4, "slow-key", 429)
	s.c.obj.logThrottled()
	s.c.obj.logThrottled() // nothing refused since: no line

	var requests, throttled []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil || m["principal"] != "slow" {
			continue
		}
		switch m["msg"] {
		case "request":
			requests = append(requests, m)
		case "throttled":
			throttled = append(throttled, m)
		}
	}
	if len(requests) != 3 {
		t.Fatalf("%d request lines for slow, want 3 (the 200s): %v", len(requests), requests)
	}
	if len(throttled) != 1 || throttled[0]["count"] != 4.0 || throttled[0]["window_s"] != 10.0 {
		t.Fatalf("throttled lines %v, want one with count 4, window_s 10", throttled)
	}
}

// syncBuffer is a bytes.Buffer safe for the server's goroutines to log into.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// Task 4.2, specs "Paced clients counted apart" and "Quota on the dashboard": the quota
// gauges for every limited name (none for ops), the instance gauge, and the paced counter,
// which counts only requests that name their instance.
func TestQuotaMetrics(t *testing.T) {
	s := newQuotaSetup(t)
	for i := 0; i < 3; i++ {
		s.do(t, "GET", s.item, "", "slow-key", "proc-1") // the 3 tokens
	}
	s.do(t, "GET", s.item, "", "slow-key", "proc-2") // refused
	s.do(t, "GET", s.item, "", "slow-key", "")       // refused, not paced
	s.do(t, "GET", s.item, "", "slow-key", "bad id") // refused, not paced: invalid header
	s.clock.add(time.Second)

	m := scrapeCoordinator(s.c)
	for _, want := range []string{
		`kv_quota_rate{principal="tenant-a"} 100`,
		`kv_quota_rate{principal="tenant-b"} 400`,
		`kv_quota_rate{principal="slow"} 20`,
		`kv_quota_burst{principal="tenant-a"} 50`,
		`kv_quota_burst{principal="slow"} 3`,
		`kv_quota_client_instances{principal="slow"} 3`, // proc-1, proc-2 and "-"
		`kv_quota_paced_requests_total{principal="slow",refused="false"} 3`,
		`kv_quota_paced_requests_total{principal="slow",refused="true"} 1`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics miss %q", want)
		}
	}
	if strings.Contains(m, `kv_quota_rate{principal="ops"}`) {
		t.Error("ops, which has no quota, has a kv_quota_rate")
	}
	s.clock.add(11 * time.Second)
	if m := scrapeCoordinator(s.c); !strings.Contains(m, `kv_quota_client_instances{principal="slow"} 0`) {
		t.Error("instances not 0 after 11 s of silence")
	}
}

// histSample returns a histogram's _sum or _count for the series whose labels are exactly
// labels (as printed, e.g. `op="read",shard="shard-1"`), or 0 if it isn't there.
func histSample(t *testing.T, metrics, name, suffix, labels string) float64 {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + name + `_` + suffix + `\{` + regexp.QuoteMeta(labels) + `\} (\S+)$`).FindStringSubmatch(metrics)
	if m == nil {
		return 0
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// Task 10.1, spec "The quota wait stays out of the latency SLI" (ADR-0054): a request that
// waits 20 ms for its token is timed without the wait in kv_request_duration_seconds, the
// wait goes to kv_quota_wait_seconds and quota_wait_ms, and duration_ms stays the whole
// time. A request that doesn't wait adds nothing to kv_quota_wait_seconds and its line has
// no quota_wait_ms.
func TestQuotaWaitOutOfLatency(t *testing.T) {
	s := newQuotaSetup(t)
	const wait = 20 * time.Millisecond
	s.c.obj.sleep = func(time.Duration) { time.Sleep(wait) } // a real 20 ms wait
	var buf syncBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(old)

	read := `op="read",shard="shard-1"`
	s.times(t, 1, "a-key", 200) // within tenant-a's burst: no wait
	s.times(t, 100, "b-key", 200)
	s.clock.add(time.Millisecond)
	before := scrapeCoordinator(s.c)
	s.times(t, 1, "b-key", 200) // tenant-b's bucket is empty: waits
	after := scrapeCoordinator(s.c)

	if n := histSample(t, after, "kv_request_duration_seconds", "count", read) - histSample(t, before, "kv_request_duration_seconds", "count", read); n != 1 {
		t.Fatalf("%v reads timed, want 1", n)
	}
	// One read of a one-replica local cluster takes a few ms at most, even under -race.
	if sum := histSample(t, after, "kv_request_duration_seconds", "sum", read) - histSample(t, before, "kv_request_duration_seconds", "sum", read); sum >= wait.Seconds() {
		t.Errorf("the waiting read was timed at %.4fs: its 20 ms wait is in kv_request_duration_seconds", sum)
	}
	if n := histSample(t, after, "kv_quota_wait_seconds", "count", `principal="tenant-b"`); n != 1 {
		t.Errorf("kv_quota_wait_seconds count for tenant-b = %v, want 1", n)
	}
	if sum := histSample(t, after, "kv_quota_wait_seconds", "sum", `principal="tenant-b"`); sum < wait.Seconds() {
		t.Errorf("kv_quota_wait_seconds sum for tenant-b = %.4fs, want at least 20 ms", sum)
	}
	if strings.Contains(after, `kv_quota_wait_seconds_count{principal="tenant-a"}`) {
		t.Error("tenant-a never waited but has a kv_quota_wait_seconds series")
	}

	var waited, plain []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil || m["msg"] != "request" {
			continue
		}
		if _, ok := m["quota_wait_ms"]; ok {
			waited = append(waited, m)
		} else if m["principal"] == "tenant-a" {
			plain = append(plain, m)
		}
	}
	if len(waited) != 1 || waited[0]["principal"] != "tenant-b" {
		t.Fatalf("lines with quota_wait_ms: %v, want one, tenant-b's", waited)
	}
	if w, d := waited[0]["quota_wait_ms"].(float64), waited[0]["duration_ms"].(float64); w < 20 || d < w {
		t.Errorf("quota_wait_ms %v, duration_ms %v: want a wait of at least 20 within the whole time", w, d)
	}
	if len(plain) != 1 {
		t.Errorf("tenant-a's lines without quota_wait_ms: %d, want 1", len(plain))
	}
}
