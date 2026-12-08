package coordinator

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Item listing (ADR-0042, spec kv-api "Item listing", "Listing pages", "One owner per
// listed key", "Pages built under one routing", "Committed, leader-fenced listing").

func listOnce(t *testing.T, base, table, query string) (int, ListPage) {
	t.Helper()
	code, body := call(t, "GET", base+"/v1/tables/"+table+"/items"+query, "")
	var p ListPage
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatalf("page %s: %v", body, err)
		}
	}
	return code, p
}

// listAll follows the cursors to the end; a 503 page (the routing changed too often) is
// asked again, as a client would.
func listAll(t *testing.T, base, table, partition string, limit int) []ListedItem {
	t.Helper()
	var all []ListedItem
	next := ""
	for pages := 0; ; pages++ {
		q := url.Values{"limit": {fmt.Sprint(limit)}}
		if partition != "" {
			q.Set("partitionKey", partition)
		}
		if next != "" {
			q.Set("after", next)
		}
		code, p := listOnce(t, base, table, "?"+q.Encode())
		for retry := 0; code == http.StatusServiceUnavailable && retry < 20; retry++ {
			time.Sleep(20 * time.Millisecond)
			code, p = listOnce(t, base, table, "?"+q.Encode())
		}
		if code != http.StatusOK {
			t.Fatalf("page %d: %d", pages, code)
		}
		all = append(all, p.Items...)
		if p.Next == "" {
			return all
		}
		next = p.Next
	}
}

// Spec "Query one partition" and "Version matches a read": the partition's items in
// sort-key byte order, each with the version a read returns, and no cursor.
func TestListQueryOnePartition(t *testing.T) {
	c := newCluster(t, 2, true)
	u := c.coord.URL
	call(t, "POST", u+"/v1/tables", `{"name":"orders","partitionKey":"customerId","sortKey":"orderId"}`)
	for _, k := range []string{"c-02/o-9", "c-02/o-10", "c-02/o-1", "c-02/o-2", "c-03/o-1"} {
		if code, body := call(t, "PUT", u+"/v1/tables/orders/items/"+k, `{"amount":1}`); code != 200 {
			t.Fatalf("put %s: %d %s", k, code, body)
		}
	}
	code, p := listOnce(t, u, "orders", "?partitionKey=c-02")
	var order []string
	for _, it := range p.Items {
		order = append(order, it.SortKey)
		if it.PartitionKey != "c-02" || string(it.Value) != `{"amount":1}` {
			t.Errorf("item %+v", it)
		}
		req, _ := http.NewRequest("GET", u+"/v1/tables/orders/items/c-02/"+it.SortKey, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if etag := strings.Trim(resp.Header.Get("ETag"), `"`); etag != it.Version {
			t.Errorf("%s: listed version %s, read ETag %s", it.SortKey, it.Version, etag)
		}
	}
	if code != 200 || fmt.Sprint(order) != "[o-1 o-10 o-2 o-9]" || p.Next != "" {
		t.Fatalf("query = %d %v next %q, want 200 [o-1 o-10 o-2 o-9] (byte order) and no cursor", code, order, p.Next)
	}
}

// Spec "Scan in pages": 120 items over two sets in pages of 50 come back once each, in
// key order, the first two pages with a cursor.
func TestListScanInPages(t *testing.T) {
	c := newCluster(t, 2, true)
	u := c.coord.URL
	call(t, "POST", u+"/v1/tables", `{"name":"users","partitionKey":"userId"}`)
	call(t, "POST", u+"/v1/tables", `{"name":"other","partitionKey":"id"}`)
	for i := 0; i < 120; i++ {
		if code, _ := call(t, "PUT", fmt.Sprintf("%s/v1/tables/users/items/u%03d", u, i), `{"n":1}`); code != 200 {
			t.Fatalf("put u%03d: %d", i, code)
		}
	}
	call(t, "PUT", u+"/v1/tables/other/items/x", `{"n":1}`) // another table: never listed
	if c.leaderKeys(t, "shard-1") == 0 || c.leaderKeys(t, "shard-2") == 0 {
		t.Fatal("want items on both sets")
	}
	var sizes []int
	var keys []string
	next := ""
	for {
		q := "?limit=50"
		if next != "" {
			q += "&after=" + next
		}
		code, p := listOnce(t, u, "users", q)
		if code != 200 {
			t.Fatalf("page: %d", code)
		}
		sizes = append(sizes, len(p.Items))
		for _, it := range p.Items {
			keys = append(keys, it.PartitionKey)
		}
		if p.Next == "" {
			break
		}
		next = p.Next
	}
	if fmt.Sprint(sizes) != "[50 50 20]" || !sort.StringsAreSorted(keys) || len(unique(keys)) != 120 {
		t.Fatalf("pages %v, %d keys (%d unique), sorted %v; want [50 50 20], 120 unique, sorted",
			sizes, len(keys), len(unique(keys)), sort.StringsAreSorted(keys))
	}
}

func unique(keys []string) map[string]bool {
	m := map[string]bool{}
	for _, k := range keys {
		m[k] = true
	}
	return m
}

func TestListBadRequests(t *testing.T) {
	c := newCluster(t, 2, true)
	u := c.coord.URL
	call(t, "POST", u+"/v1/tables", `{"name":"users","partitionKey":"userId"}`)
	otherTable := base64.RawURLEncoding.EncodeToString([]byte("other\x00x\x00"))      // a cursor of another table
	otherPartition := base64.RawURLEncoding.EncodeToString([]byte("users\x00u2\x00")) // of another partition
	for _, q := range []string{"?limit=0", "?limit=101", "?limit=x", "?partitionKey=", "?after=!!!",
		"?after=" + otherTable, "?partitionKey=u1&after=" + otherPartition} {
		if code, _ := listOnce(t, u, "users", q); code != http.StatusBadRequest {
			t.Errorf("users%s: %d, want 400", q, code)
		}
	}
	if code, _ := listOnce(t, u, "nope", ""); code != http.StatusNotFound {
		t.Errorf("unknown table: %d, want 404", code)
	}
}

// Spec "A set doesn't answer": a scan fails rather than leaving the set out; a query on a
// partition of a set that answers still works.
func TestListFailsWhenASetDoesNotAnswer(t *testing.T) {
	c := newCluster(t, 2, true)
	u := c.coord.URL
	call(t, "POST", u+"/v1/tables", `{"name":"users","partitionKey":"userId"}`)
	byShard := map[string]string{}
	for i := 0; len(byShard) < 2; i++ {
		k := fmt.Sprintf("u%d", i)
		call(t, "PUT", u+"/v1/tables/users/items/"+k, `{"n":1}`)
		id, _, _ := c.members.WriteTarget([]byte("users\x00" + k))
		byShard[id] = k
	}
	c.leaderOf(t, "shard-2").stop()
	if code, _ := listOnce(t, u, "users", ""); code != http.StatusServiceUnavailable {
		t.Fatalf("scan with shard-2's leader gone = %d, want 503", code)
	}
	if code, p := listOnce(t, u, "users", "?partitionKey="+byShard["shard-1"]); code != 200 || len(p.Items) != 1 {
		t.Fatalf("query on shard-1 = %d %d items, want 200 with 1", code, len(p.Items))
	}
}

// Spec "Key without read": the status-only key can't list; a read key can.
func TestListNeedsReadScope(t *testing.T) {
	c := newCluster(t, 2, true)
	send := keyed(t, c)
	u := c.coord.URL
	send("POST", u+"/v1/tables", `{"name":"users","partitionKey":"userId"}`, "ops-key")
	if code, _ := send("GET", u+"/v1/tables/users/items", "", "status-key"); code != http.StatusForbidden {
		t.Errorf("status key: %d, want 403", code)
	}
	if code, _ := send("GET", u+"/v1/tables/users/items", "", "mcp-key"); code != http.StatusOK {
		t.Errorf("read key: %d, want 200", code)
	}
}

// Spec "Cutover during a page": the routing changes between the fetch and the ownership
// check, so the page is built again, and after three changes in a row the answer is 503.
func TestListRebuildsAPageWhenTheRoutingChanges(t *testing.T) {
	c := withShard3(t, 200)
	u := c.coord.URL
	var calls atomic.Int32
	c.obj.onListFetched = func() {
		if calls.Add(1) == 1 { // a migration starts while the first attempt is in flight
			if _, err := c.members.StartMigration(MigrationRequest{Add: "shard-3"}, "test"); err != nil {
				t.Error(err)
			}
		}
	}
	items := listAll(t, u, "users", "", 100)
	if n := len(items); n != 200 || calls.Load() < 3 {
		t.Fatalf("%d items with %d fetch rounds, want 200 items and a rebuilt first page", n, calls.Load())
	}
	// Three changes in a row: 503.
	c.obj.onListFetched = func() {
		if mg := c.members.CurrentMigration(); mg.Running() {
			c.members.AbortMigration("test")
		} else {
			c.members.StartMigration(MigrationRequest{Add: "shard-3"}, "test")
		}
	}
	if code, _ := listOnce(t, u, "users", ""); code != http.StatusServiceUnavailable {
		t.Fatalf("a page under a routing that changes every time = %d, want 503", code)
	}
}

// Spec "Scan during a join": full scans run again and again while shard-3 joins and then
// leaves, through copy, tail, each cutover and the purge; every one returns each key once.
func TestListScanDuringMigrations(t *testing.T) {
	const n = 1500
	c := withShard3(t, n)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.members.RunMigrations(ctx, RunnerConfig{Rate: 20_000, Page: 100, Tick: 20 * time.Millisecond, Backoff: 100 * time.Millisecond})

	for _, req := range []MigrationRequest{{Add: "shard-3"}, {Remove: "shard-3"}} {
		if _, err := c.members.StartMigration(req, "test"); err != nil {
			t.Fatal(err)
		}
		phases := map[string]int{}
		for {
			mg := c.members.CurrentMigration()
			items := listAll(t, c.coord.URL, "users", "", 100)
			seen := map[string]bool{}
			for _, it := range items {
				if seen[it.PartitionKey] {
					t.Fatalf("%v during %s: %s listed twice", req, mg.Phase, it.PartitionKey)
				}
				seen[it.PartitionKey] = true
			}
			if len(seen) != n {
				t.Fatalf("%v during %s: %d keys listed, want %d", req, mg.Phase, len(seen), n)
			}
			phases[mg.Phase]++
			if mg.Phase == PhaseDone {
				break
			}
		}
		t.Logf("%v: full scans per phase %v", req, phases)
	}
}
