package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iravelmakina/capstone-kv/internal/cache"
	"github.com/iravelmakina/capstone-kv/internal/shard"
)

// The coordinator's read cache (Bonus 3): specs in openspec/changes/bonus-cache, decisions
// in ADR-0049, ADR-0050 and ADR-0051.

func cachedCluster(t *testing.T, shards int, ttl time.Duration) *cluster {
	t.Helper()
	c := newCluster(t, shards, true)
	c.obj.UseCache(cache.Config{MaxBytes: 64 << 20, TTL: ttl, MaxItem: 64 << 10})
	call(t, "POST", c.coord.URL+"/v1/tables", `{"name":"users","partitionKey":"userId"}`)
	return c
}

// read sends a read and returns its status, body and X-KV-Cache and ETag headers.
func read(t *testing.T, method, url string, hdr ...string) (int, string, string, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header.Get(HeaderCache), resp.Header.Get("ETag")
}

func wantCache(t *testing.T, method, url, want string) (int, string) {
	t.Helper()
	code, body, got, _ := read(t, method, url)
	if got != want {
		t.Fatalf("%s: X-KV-Cache = %q, want %q (status %d, body %q)", method, got, want, code, body)
	}
	return code, body
}

func (c *cluster) replicaReads() uint64 {
	var n uint64
	for _, nd := range c.nodes {
		n += nd.r.Status().Reads
	}
	return n
}

// Spec "Cache off".
func TestCacheOffIsBypass(t *testing.T) {
	if os.Getenv("KV_TEST_CACHE") != "" {
		t.Skip("KV_TEST_CACHE turns the cache on everywhere")
	}
	c := newCluster(t, 1, true)
	call(t, "POST", c.coord.URL+"/v1/tables", `{"name":"users","partitionKey":"userId"}`)
	url := c.coord.URL + "/v1/tables/users/items/u1"
	call(t, "PUT", url, `{"v":1}`)
	before := c.replicaReads()
	wantCache(t, "GET", url, "bypass")
	wantCache(t, "GET", url, "bypass")
	if n := c.replicaReads() - before; n != 4 {
		t.Fatalf("replica reads = %d, want 2R = 4", n)
	}
}

// Spec "Second read is a hit".
func TestCacheSecondReadIsAHit(t *testing.T) {
	c := cachedCluster(t, 1, time.Minute)
	url := c.coord.URL + "/v1/tables/users/items/u1"
	call(t, "PUT", url, `{"v":1}`)
	before := c.replicaReads()
	_, b1, r1, e1 := read(t, "GET", url)
	_, b2, r2, e2 := read(t, "GET", url)
	if r1 != "miss" || r2 != "hit" || b1 != b2 || b1 != `{"v":1}` || e1 == "" || e1 != e2 {
		t.Fatalf("reads: %s %q %s / %s %q %s", r1, b1, e1, r2, b2, e2)
	}
	if n := c.replicaReads() - before; n != 2 {
		t.Fatalf("replica reads = %d, want R = 2", n)
	}
}

// Spec "HEAD then GET" (the review's W1).
func TestCacheHeadThenGet(t *testing.T) {
	c := cachedCluster(t, 1, time.Minute)
	url := c.coord.URL + "/v1/tables/users/items/u1"
	call(t, "PUT", url, `{"v":1}`)
	if code, _ := wantCache(t, "HEAD", url, "miss"); code != 200 {
		t.Fatalf("HEAD = %d", code)
	}
	if _, body := wantCache(t, "GET", url, "miss"); body != `{"v":1}` {
		t.Fatalf("GET after HEAD = %q", body)
	}
	if _, body := wantCache(t, "GET", url, "hit"); body != `{"v":1}` {
		t.Fatalf("second GET = %q", body)
	}
	if code, body := wantCache(t, "HEAD", url, "hit"); code != 200 || body != "" {
		t.Fatalf("HEAD from a GET-filled entry = %d %q", code, body)
	}
}

// Spec "Missing item cached as not found".
func TestCacheNegativeEntries(t *testing.T) {
	c := cachedCluster(t, 1, time.Minute)
	url := c.coord.URL + "/v1/tables/users/items/never"
	if code, _ := wantCache(t, "HEAD", url, "miss"); code != 404 {
		t.Fatal("want 404")
	}
	if code, _ := wantCache(t, "HEAD", url, "hit"); code != 404 {
		t.Fatal("want 404")
	}
	call(t, "PUT", url, `{"v":1}`) // creating the key invalidates its negative entry
	if code, body := wantCache(t, "GET", url, "miss"); code != 200 || body != `{"v":1}` {
		t.Fatalf("after create: %d %q", code, body)
	}
}

// Specs "Read after write", "Read after delete".
func TestCacheWritesInvalidate(t *testing.T) {
	c := cachedCluster(t, 1, time.Minute)
	url := c.coord.URL + "/v1/tables/users/items/u1"
	call(t, "PUT", url, `{"v":1}`)
	read(t, "GET", url)
	wantCache(t, "GET", url, "hit")
	call(t, "PUT", url, `{"v":2}`)
	if _, body := wantCache(t, "GET", url, "miss"); body != `{"v":2}` {
		t.Fatalf("after update: %q", body)
	}
	code, _ := call(t, "DELETE", url, "")
	expect(t, code, "", 204)
	if code, _ := wantCache(t, "GET", url, "miss"); code != 404 {
		t.Fatalf("after delete: %d", code)
	}
}

// Spec "No-cache read".
func TestCacheNoCacheRequest(t *testing.T) {
	c := cachedCluster(t, 1, time.Minute)
	url := c.coord.URL + "/v1/tables/users/items/u1"
	call(t, "PUT", url, `{"v":1}`)
	read(t, "GET", url)
	before := c.replicaReads()
	if _, _, got, _ := read(t, "GET", url, "Cache-Control", "no-cache"); got != "bypass" {
		t.Fatalf("no-cache read: %q", got)
	}
	if n := c.replicaReads() - before; n != 2 {
		t.Fatalf("no-cache read asked %d replicas, want 2", n)
	}
}

// Spec "Hit still needs a key".
func TestCacheHitStillNeedsAKey(t *testing.T) {
	c := cachedCluster(t, 1, time.Minute)
	do := keyed(t, c)
	url := c.coord.URL + "/v1/tables/users/items/u1"
	do("PUT", url, `{"secret":1}`, "mcp-key")
	do("GET", url, "", "mcp-key")
	if code, body := do("GET", url, "", ""); code != 401 || strings.Contains(body, "secret") {
		t.Fatalf("cached item without a key: %d %q", code, body)
	}
}

// Spec "504 write": an uncertain write keeps the key out of the cache.
func TestCacheUncertainWriteBypasses(t *testing.T) {
	c := cachedCluster(t, 1, time.Minute)
	url := c.coord.URL + "/v1/tables/users/items/u1"
	call(t, "PUT", url, `{"v":1}`)
	read(t, "GET", url)
	wantCache(t, "GET", url, "hit")
	leader := c.leaderOf(t, "shard-1")
	for _, id := range c.others(leader.id) {
		c.nodes[id].stop()
	}
	code, body := call(t, "PUT", url, `{"v":2}`)
	expect(t, code, body, 504)
	// The key is out of the cache: not served (the old value), not filled.
	if code, _ := wantCache(t, "GET", url, "bypass"); code != 503 {
		t.Fatalf("read after the 504: %d, want 503 (one replica left)", code)
	}
}

func TestWriteOutcomeAllowList(t *testing.T) {
	for code, want := range map[int]cache.Outcome{
		200: cache.Certain, 204: cache.Certain, 400: cache.Certain, 404: cache.Certain, 412: cache.Certain,
		409: cache.Uncertain, 500: cache.Uncertain, 503: cache.Uncertain, 504: cache.Uncertain, 502: cache.Uncertain,
	} {
		resp := &http.Response{StatusCode: code, Header: http.Header{}}
		resp.Header.Set(shard.HeaderStamp, "42")
		got, stamp := writeOutcome(resp)
		if got != want {
			t.Errorf("status %d: outcome %v, want %v", code, got, want)
		}
		if (code < 300) != (stamp == 42) {
			t.Errorf("status %d: stamp %d", code, stamp)
		}
	}
}

// Spec "Planned leader transfer": the new epoch makes the entry a miss once.
func TestCacheLeaderTransferIsAMiss(t *testing.T) {
	c := cachedCluster(t, 1, time.Minute)
	url := c.coord.URL + "/v1/tables/users/items/u1"
	call(t, "PUT", url, `{"v":1}`)
	read(t, "GET", url)
	wantCache(t, "GET", url, "hit")
	leader := c.members.Status()[0].Leader
	code, body := call(t, "POST", c.coord.URL+"/v1/admin/shards/shard-1/leader", `{"to":"`+c.others(leader)[0]+`"}`)
	expect(t, code, body, 200)
	wantCache(t, "GET", url, "miss")
	wantCache(t, "GET", url, "hit")
}

// Spec "Write during a read": a write that ends between the replicas' answer and the fill
// keeps the old answer out of the cache (ADR-0050).
func TestCacheWriteDuringARead(t *testing.T) {
	c := cachedCluster(t, 1, time.Minute)
	url := c.coord.URL + "/v1/tables/users/items/u1"
	call(t, "PUT", url, `{"v":1}`)
	var once sync.Once
	c.obj.afterAsk = func() {
		once.Do(func() {
			code, body := call(t, "PUT", url, `{"v":2}`)
			expect(t, code, body, 200)
		})
	}
	if _, body := wantCache(t, "GET", url, "miss"); body != `{"v":1}` {
		t.Fatalf("the racing read: %q (it read before the write)", body)
	}
	c.obj.afterAsk = nil
	if _, body := wantCache(t, "GET", url, "miss"); body != `{"v":2}` {
		t.Fatalf("after the race: %q, want the acknowledged value", body)
	}
}

// Task 3.4a, ADR-0051: the premise of the fill guard. A follower applies a record when it
// receives it, before its ack (ADR-0023 point 2), so the follower that acknowledged a
// write serves it as soon as the leader answers 200.
func TestAckingFollowerServesTheWrite(t *testing.T) {
	c := cachedCluster(t, 1, time.Minute)
	leader := c.leaderOf(t, "shard-1")
	others := c.others(leader.id)
	c.nodes[others[1]].stop() // so the other follower is the one that acknowledges
	code, body := call(t, "PUT", c.coord.URL+"/v1/tables/users/items/u1", `{"v":7}`)
	expect(t, code, body, 200)
	got, err := http.Get(c.nodes[others[0]].srv.URL + shard.KeyPath(shard.StorageKey("users", "u1", "")))
	if err != nil {
		t.Fatal(err)
	}
	defer got.Body.Close()
	b, _ := io.ReadAll(got.Body)
	if got.StatusCode != 200 || string(b) != `{"v":7}` {
		t.Fatalf("acking follower = %d %q, want 200 with the acknowledged value", got.StatusCode, b)
	}
}

// TestCacheNeverReadsBeforeAnAck: one writer per key writes 1, 2, 3, ... and records each
// acknowledged value; readers, before each read, note the highest value acknowledged so
// far, and the read must not return less. Run with -race (task 3.4).
func TestCacheNeverReadsBeforeAnAck(t *testing.T) {
	if testing.Short() {
		t.Skip("a few seconds of load")
	}
	c := cachedCluster(t, 2, time.Minute)
	keys := []string{"a", "b", "c", "d"}
	acked := make([]atomic.Int64, len(keys))
	var stop atomic.Bool
	var wg sync.WaitGroup
	var bad atomic.Int64
	var hits, reads atomic.Int64
	for i, k := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for v := int64(1); !stop.Load(); v++ {
				code, _ := call(t, "PUT", c.coord.URL+"/v1/tables/users/items/"+k, fmt.Sprintf(`{"v":%d}`, v))
				if code == 200 {
					acked[i].Store(v)
				}
				time.Sleep(time.Duration(rand.IntN(20)) * time.Millisecond) // quiet spells: hits
			}
		}()
	}
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				i := rand.IntN(len(keys))
				floor := acked[i].Load()
				code, body, src, _ := read(t, "GET", c.coord.URL+"/v1/tables/users/items/"+keys[i])
				reads.Add(1)
				if src == "hit" {
					hits.Add(1)
				}
				if code != 200 {
					continue
				}
				var got struct{ V int64 }
				json.Unmarshal([]byte(body), &got)
				if got.V < floor {
					bad.Add(1)
					t.Errorf("key %s: read %d after %d was acknowledged (%s)", keys[i], got.V, floor, src)
				}
			}
		}()
	}
	time.Sleep(3 * time.Second)
	stop.Store(true)
	wg.Wait()
	t.Logf("%d reads, %d hits, %d stale", reads.Load(), hits.Load(), bad.Load())
	if hits.Load() == 0 {
		t.Fatal("no hits: the test didn't exercise the cache")
	}
}

// Spec "Hit counted" and the log line's field.
func TestCacheMetrics(t *testing.T) {
	c := cachedCluster(t, 1, time.Minute)
	url := c.coord.URL + "/v1/tables/users/items/u1"
	call(t, "PUT", url, `{"v":1}`)
	read(t, "GET", url)
	read(t, "GET", url)
	rec := &strings.Builder{}
	c.obj.metrics.reg.Write(rec)
	for _, want := range []string{
		`kv_cache_requests_total{result="hit"} 1`,
		`kv_cache_requests_total{result="miss"} 1`,
		`kv_cache_entries 1`,
	} {
		if !strings.Contains(rec.String(), want) {
			t.Errorf("metrics lack %s", want)
		}
	}
}

// Spec "Migration cutover", task 3.1: with the cache warm, shard-3 joins under write load.
// Keys that moved are a miss once (their owner changed) and every key, seeded or written
// during the migration, reads back its acknowledged value, through the cache.
func TestCacheAcrossAMigration(t *testing.T) {
	const n = 300
	c := withShard3(t, n)
	c.obj.UseCache(cache.Config{MaxBytes: 64 << 20, TTL: time.Minute, MaxItem: 64 << 10})
	owner := map[int]string{}
	for i := range n {
		url := fmt.Sprintf("%s/v1/tables/users/items/u%d", c.coord.URL, i)
		read(t, "GET", url)
		wantCache(t, "GET", url, "hit")
		owner[i], _, _ = c.members.ReadPlan(keyN(i))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.members.RunMigrations(ctx, fastRunner)
	w := startWriters(t, c, 4)
	time.Sleep(100 * time.Millisecond)
	if _, err := c.members.StartMigration(MigrationRequest{Add: "shard-3"}, "test"); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, c.members, PhaseDone, 2*time.Minute)
	w.halt()

	moved := 0
	for i := range n {
		url := fmt.Sprintf("%s/v1/tables/users/items/u%d", c.coord.URL, i)
		now, _, _ := c.members.ReadPlan(keyN(i))
		want := "hit"
		if now != owner[i] {
			want, moved = "miss", moved+1
		}
		if _, body := wantCache(t, "GET", url, want); body != fmt.Sprintf(`{"n":%d}`, i) {
			t.Fatalf("u%d = %q", i, body)
		}
	}
	if moved == 0 {
		t.Fatal("no key moved to shard-3")
	}
	t.Logf("%d of %d keys moved and missed once", moved, n)
	checkAll(t, c, n, w)
}

// Spec "Large item not cached".
func TestCacheLargeItemIsAMissEachTime(t *testing.T) {
	c := newCluster(t, 1, true)
	c.obj.UseCache(cache.Config{MaxBytes: 64 << 20, TTL: time.Minute, MaxItem: 100})
	call(t, "POST", c.coord.URL+"/v1/tables", `{"name":"users","partitionKey":"userId"}`)
	url := c.coord.URL + "/v1/tables/users/items/big"
	call(t, "PUT", url, `{"v":"`+strings.Repeat("x", 200)+`"}`)
	wantCache(t, "GET", url, "miss")
	wantCache(t, "GET", url, "miss")
	rec := &strings.Builder{}
	c.obj.metrics.reg.Write(rec)
	if !strings.Contains(rec.String(), `kv_cache_fills_skipped_total{reason="too_large"} 2`) {
		t.Fatal("too_large skips not counted")
	}
}

// Spec "Unavailable answer not cached".
func TestCacheUnavailableIsNotCached(t *testing.T) {
	c := cachedCluster(t, 1, time.Minute)
	url := c.coord.URL + "/v1/tables/users/items/u1"
	c.nodes["1b"].stop()
	c.nodes["1c"].stop()
	if code, _ := wantCache(t, "GET", url, "miss"); code != 503 {
		t.Fatalf("want 503, got %d", code)
	}
	if code, _ := wantCache(t, "GET", url, "miss"); code != 503 {
		t.Fatalf("a 503 was cached: %d", code)
	}
}
