package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeStore is a coordinator stand-in with the rules the tools rely on: keys and scopes,
// stamps as ETags, If-Match, If-None-Match, and a superseding header.
type fakeStore struct {
	mu    sync.Mutex
	items map[string]string // path -> JSON
	stamp map[string]uint64
	next  uint64
	page  string     // the answer to a listing (GET /v1/tables/{t}/items)
	query url.Values // the last listing's query
	ids   []string   // X-Request-ID of every request, in order

	refuse int             // answer this many of the next requests 429 (Bonus 1), after the key check
	slept  []time.Duration // the waits before retries, recorded instead of slept
}

var fakeKeys = map[string][]string{"rw": {"read", "write"}, "rwd": {"read", "write", "delete"}}

func (f *fakeStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ids = append(f.ids, r.Header.Get("X-Request-ID"))
	scopes, ok := fakeKeys[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	if !ok {
		http.Error(w, `{"error":"a valid API key is required"}`, 401)
		return
	}
	if f.refuse > 0 { // the coordinator checks the quota before the scope
		f.refuse--
		w.Header().Set("KV-Quota-Limit", "20")
		w.Header().Set("KV-Quota-Burst", "20")
		w.Header().Set("KV-Quota-Instances", "1")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(429)
		w.Write([]byte(`{"error":"quota exceeded for key mcp: 20 requests/s, burst 20","retryAfterMs":20}`))
		return
	}
	need := map[string]string{"GET": "read", "HEAD": "read", "PUT": "write", "DELETE": "delete"}[r.Method]
	if !contains(scopes, need) {
		http.Error(w, `{"error":"this key may not `+need+`"}`, 403)
		return
	}
	if r.URL.Path == "/v1/tables" {
		w.Write([]byte(`[{"name":"users","partitionKey":"userId"}]`))
		return
	}
	if strings.HasSuffix(r.URL.Path, "/items") && r.Method == "GET" {
		f.query = r.URL.Query()
		w.Write([]byte(f.page))
		return
	}
	p := r.URL.Path
	val, exists := f.items[p]
	tag := `"` + strconv.FormatUint(f.stamp[p], 10) + `"`
	switch r.Method {
	case "GET", "HEAD":
		if !exists {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("ETag", tag)
		w.WriteHeader(200)
		if r.Method == "GET" {
			w.Write([]byte(val))
		}
	case "PUT":
		if r.Header.Get("If-None-Match") == "*" && exists {
			http.Error(w, `{"error":"the item exists"}`, 412)
			return
		}
		if m := r.Header.Get("If-Match"); m != "" && (!exists || m != tag) {
			http.Error(w, `{"error":"the item changed"}`, 412)
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.next++
		f.items[p], f.stamp[p] = string(b), f.next
		w.Header().Set("ETag", `"`+strconv.FormatUint(f.next, 10)+`"`)
		w.WriteHeader(200)
	case "DELETE":
		if !exists {
			w.WriteHeader(404)
			return
		}
		delete(f.items, p)
		w.WriteHeader(204)
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// session starts the MCP server against a fake store with the given key and connects an
// in-memory client to it.
func session(t *testing.T, key string) (*mcp.ClientSession, *fakeStore) {
	t.Helper()
	return sessionMode(t, key, false)
}

// sessionMode is session with the server in read-only mode or not.
func sessionMode(t *testing.T, key string, readOnly bool) (*mcp.ClientSession, *fakeStore) {
	t.Helper()
	f := &fakeStore{items: map[string]string{}, stamp: map[string]uint64{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	store := &storeClient{base: srv.URL, key: key, http: srv.Client()}
	store.sleep = func(_ context.Context, d time.Duration) error {
		f.mu.Lock()
		f.slept = append(f.slept, d)
		f.mu.Unlock()
		return nil
	}
	server := newServer(store, readOnly)
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs, f
}

// callTool calls a tool and decodes its structured result.
func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (Result, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var r Result
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("%s: structured result %s: %v", name, raw, err)
	}
	return r, res.IsError
}

func key(pk string) map[string]any { return map[string]any{"table": "users", "partitionKey": pk} }

func with(m map[string]any, k string, v any) map[string]any {
	out := map[string]any{}
	for a, b := range m {
		out[a] = b
	}
	out[k] = v
	return out
}

// tools lists the server's tools with their hints.
func tools(t *testing.T, cs *mcp.ClientSession) map[string]*mcp.ToolAnnotations {
	t.Helper()
	got := map[string]*mcp.ToolAnnotations{}
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		got[tool.Name] = tool.Annotations
	}
	return got
}

// The tool list: the six M4 tools and list_items (ADR-0042), with the hints ADR-0027 names.
func TestToolsAndHints(t *testing.T) {
	cs, _ := session(t, "rw")
	got := tools(t, cs)
	want := []string{"list_tables", "read_item", "item_exists", "list_items", "create_item", "update_item", "delete_item"}
	if len(got) != len(want) {
		t.Fatalf("tools %v, want exactly %v", got, want)
	}
	for _, name := range want {
		if got[name] == nil {
			t.Fatalf("missing tool %s", name)
		}
	}
	if !got["read_item"].ReadOnlyHint || !got["item_exists"].ReadOnlyHint || !got["list_tables"].ReadOnlyHint || !got["list_items"].ReadOnlyHint {
		t.Error("read tools must be read-only")
	}
	if d := got["delete_item"].DestructiveHint; d == nil || !*d {
		t.Error("delete_item must be destructive")
	}
	if d := got["create_item"].DestructiveHint; d == nil || *d {
		t.Error("create_item must not be destructive")
	}
}

// list_tables returns typed tables (its output passes the SDK's schema validation).
func TestListTables(t *testing.T) {
	cs, _ := session(t, "rw")
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_tables", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var tr TablesResult
	json.Unmarshal(raw, &tr)
	if tr.Outcome != "found" || len(tr.Tables) != 1 || tr.Tables[0].Name != "users" || tr.Tables[0].PartitionKey != "userId" {
		t.Fatalf("list_tables = %s", raw)
	}
}

// Specs "Read through MCP", "Create doesn't overwrite", "Update needs the current version".
func TestCreateReadUpdate(t *testing.T) {
	cs, f := session(t, "rw")
	if r, _ := callTool(t, cs, "create_item", with(key("u1"), "value", map[string]any{"name": "Ira"})); r.Outcome != "created" {
		t.Fatalf("create: %+v", r)
	}
	if r, isErr := callTool(t, cs, "create_item", with(key("u1"), "value", map[string]any{"name": "X"})); r.Outcome != "conflict" || isErr {
		t.Fatalf("create over an existing item: %+v (error %v), want conflict", r, isErr)
	}
	r, _ := callTool(t, cs, "read_item", key("u1"))
	if r.Outcome != "found" || r.Value != `{"name":"Ira"}` || !r.StoredData || r.Version == "" {
		t.Fatalf("read: %+v", r)
	}
	v1 := r.Version
	if r, _ := callTool(t, cs, "update_item", with(with(key("u1"), "value", map[string]any{"name": "Iryna"}), "version", v1)); r.Outcome != "updated" {
		t.Fatalf("update with the read version: %+v", r)
	}
	if r, _ := callTool(t, cs, "update_item", with(with(key("u1"), "value", map[string]any{"name": "Old"}), "version", v1)); r.Outcome != "conflict" {
		t.Fatalf("update with a stale version: %+v, want conflict", r)
	}
	if f.items["/v1/tables/users/items/u1"] != `{"name":"Iryna"}` {
		t.Fatalf("stored %s", f.items["/v1/tables/users/items/u1"])
	}
	// version is a required argument: the SDK refuses the call before the store is asked.
	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "update_item",
		Arguments: with(key("u1"), "value", map[string]any{"a": 1})}); err == nil {
		t.Fatal("update without a version was accepted")
	}
}

// Specs "Unknown key" and "Delete without the scope".
func TestNotFoundAndNotPermitted(t *testing.T) {
	cs, f := session(t, "rw")
	if r, isErr := callTool(t, cs, "read_item", key("missing")); r.Outcome != "not_found" || isErr {
		t.Fatalf("missing item: %+v (error %v), want not_found, not an error", r, isErr)
	}
	if r, _ := callTool(t, cs, "item_exists", key("missing")); r.Outcome != "not_found" {
		t.Fatalf("exists on a missing item: %+v", r)
	}
	callTool(t, cs, "create_item", with(key("u1"), "value", map[string]any{"a": 1}))
	r, isErr := callTool(t, cs, "delete_item", key("u1"))
	if r.Outcome != "not_permitted" || !isErr {
		t.Fatalf("delete with the default key: %+v (error %v), want not_permitted", r, isErr)
	}
	if _, ok := f.items["/v1/tables/users/items/u1"]; !ok {
		t.Fatal("item gone after a refused delete")
	}
}

func TestDeleteWithTheDeleteKey(t *testing.T) {
	cs, f := session(t, "rwd")
	callTool(t, cs, "create_item", with(key("u1"), "value", map[string]any{"a": 1}))
	if r, _ := callTool(t, cs, "delete_item", key("u1")); r.Outcome != "deleted" {
		t.Fatalf("delete: %+v", r)
	}
	if len(f.items) != 0 {
		t.Fatal("item still stored")
	}
}

// Spec "Large value": the first 16 KB, flagged.
func TestLargeValueTruncated(t *testing.T) {
	cs, f := session(t, "rw")
	big := `{"blob":"` + strings.Repeat("x", 40<<10) + `"}`
	f.items["/v1/tables/users/items/big"], f.stamp["/v1/tables/users/items/big"] = big, 1
	r, _ := callTool(t, cs, "read_item", key("big"))
	if !r.Truncated || len(r.Value) != maxValue {
		t.Fatalf("truncated=%v len=%d, want true and %d", r.Truncated, len(r.Value), maxValue)
	}
}

func TestWrongKey(t *testing.T) {
	cs, _ := session(t, "nope")
	if r, isErr := callTool(t, cs, "read_item", key("u1")); r.Outcome != "not_permitted" || !isErr {
		t.Fatalf("unknown key: %+v", r)
	}
}

func TestOutcomeNames(t *testing.T) {
	superseded := http.Header{}
	superseded.Set("X-KV-Superseded", "true")
	for status, want := range map[int]string{200: "success", 204: "success", 404: "not_found", 401: "not_permitted",
		403: "not_permitted", 412: "conflict", 400: "invalid", 503: "unavailable", 504: "outcome_unknown", 429: "throttled", 500: "error"} {
		if got := outcome(status, http.Header{}); got != want {
			t.Errorf("outcome(%d) = %s, want %s", status, got, want)
		}
	}
	if got := outcome(200, superseded); got != "superseded" {
		t.Errorf("superseded write = %s", got)
	}
}

// Spec mcp-server "Write tools absent": read-only mode offers exactly the four read tools.
func TestReadOnlyMode(t *testing.T) {
	cs, _ := sessionMode(t, "rwd", true)
	got := tools(t, cs)
	want := []string{"list_tables", "read_item", "item_exists", "list_items"}
	if len(got) != len(want) {
		t.Fatalf("read-only tools %v, want exactly %v", got, want)
	}
	for _, name := range want {
		if got[name] == nil || !got[name].ReadOnlyHint {
			t.Errorf("%s missing or without the read-only hint", name)
		}
	}
}

// Spec mcp-server "List a partition through MCP": the page's items with versions, values
// as stored data, the cursor; arguments passed as the query; a long value truncated.
func TestListItems(t *testing.T) {
	cs, f := session(t, "rw")
	long := strings.Repeat("y", 20<<10)
	f.page = `{"items":[{"partitionKey":"c-02","sortKey":"o-1","version":"7","value":{"amount":310}},` +
		`{"partitionKey":"c-02","sortKey":"o-2","version":"8","valueText":"` + long + `","truncated":true}],"next":"abc"}`
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_items",
		Arguments: map[string]any{"table": "orders", "partitionKey": "c-02", "after": "xyz", "limit": 2}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var lr ListResult
	json.Unmarshal(raw, &lr)
	if lr.Outcome != "found" || !lr.StoredData || lr.Next != "abc" || len(lr.Items) != 2 {
		t.Fatalf("list_items = %s", raw)
	}
	if it := lr.Items[0]; it.SortKey != "o-1" || it.Version != "7" || it.Value != `{"amount":310}` || it.Truncated {
		t.Errorf("first item %+v", it)
	}
	if it := lr.Items[1]; !it.Truncated || len(it.Value) != maxValue {
		t.Errorf("second item truncated=%v len=%d, want true and %d", it.Truncated, len(it.Value), maxValue)
	}
	if q := f.query; q.Get("partitionKey") != "c-02" || q.Get("after") != "xyz" || q.Get("limit") != "2" {
		t.Errorf("query sent %v", q)
	}
	f.page = `{"items":[]}`
	if r, _ := callList(t, cs, map[string]any{"table": "orders"}); r.Outcome != "found" || len(r.Items) != 0 || r.StoredData || r.Next != "" {
		t.Errorf("empty listing = %+v, want found with no items and no cursor", r)
	}
	if _, ok := f.query["partitionKey"]; ok {
		t.Errorf("a scan sent partitionKey: %v", f.query)
	}
}

func callList(t *testing.T, cs *mcp.ClientSession, args map[string]any) (ListResult, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_items", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var lr ListResult
	json.Unmarshal(raw, &lr)
	return lr, res.IsError
}

// Spec mcp-server "Trace a read": every store request carries a fresh X-Request-ID, and
// the tool's result names it.
func TestRequestIDs(t *testing.T) {
	cs, f := session(t, "rw")
	callTool(t, cs, "create_item", with(key("u1"), "value", map[string]any{"a": 1}))
	r, _ := callTool(t, cs, "read_item", key("u1"))
	f.page = `{"items":[]}`
	l, _ := callList(t, cs, map[string]any{"table": "users"})
	if len(f.ids) != 3 || len(r.RequestIDs) != 1 || r.RequestIDs[0] != f.ids[1] || len(l.RequestIDs) != 1 || l.RequestIDs[0] != f.ids[2] {
		t.Fatalf("store saw %v; read_item said %v, list_items %v", f.ids, r.RequestIDs, l.RequestIDs)
	}
	if f.ids[0] == f.ids[1] || !strings.HasPrefix(f.ids[1], "kvmcp-") {
		t.Fatalf("request IDs %v: want fresh kvmcp-... IDs", f.ids)
	}
}

// A store that refuses the key, or doesn't list: named outcomes, as for the other tools.
func TestListItemsOutcomes(t *testing.T) {
	cs, _ := session(t, "nope")
	if r, isErr := callList(t, cs, map[string]any{"table": "users"}); r.Outcome != "not_permitted" || !isErr {
		t.Fatalf("unknown key: %+v", r)
	}
	cs, f := session(t, "rw")
	f.page = `not json`
	if r, isErr := callList(t, cs, map[string]any{"table": "users"}); r.Outcome != "error" || !isErr {
		t.Fatalf("bad page: %+v", r)
	}
}

// Spec client-rate-limiting "The agent is over its quota": read_item answered 429 four
// times is outcome throttled with retry_after_ms, a tool error, and not "not found". The
// four attempts each have their request ID; three waits came before the retries, each the
// 20 ms wait plus up to J × 2^(k−1), J = max(20 ms, 10 × 1 / 20 s) = 500 ms.
func TestThrottledAfterRetries(t *testing.T) {
	cs, f := session(t, "rw")
	callTool(t, cs, "create_item", with(key("u1"), "value", map[string]any{"a": 1}))
	f.mu.Lock()
	f.refuse, f.ids = 4, nil
	f.mu.Unlock()
	r, isErr := callTool(t, cs, "read_item", key("u1"))
	if r.Outcome != "throttled" || r.RetryAfterMs != 20 || !isErr || r.Value != "" {
		t.Fatalf("result %+v (tool error %v), want throttled with retry_after_ms 20", r, isErr)
	}
	if len(r.RequestIDs) != 4 || len(f.ids) != 4 {
		t.Fatalf("%d request IDs, %d requests; want 4 and 4 (no fifth)", len(r.RequestIDs), len(f.ids))
	}
	for k, d := range f.slept {
		if hi := 20*time.Millisecond + 500*time.Millisecond<<k; d < 20*time.Millisecond || d >= hi {
			t.Errorf("wait before retry %d: %v, want [20ms, %v)", k+1, d, hi)
		}
	}
	if len(f.slept) != 3 {
		t.Fatalf("%d waits, want 3", len(f.slept))
	}
}

// One 429, then the answer: the tool returns the item as if nothing happened, with both
// request IDs.
func TestOneRefusalRetried(t *testing.T) {
	cs, f := session(t, "rw")
	callTool(t, cs, "create_item", with(key("u1"), "value", map[string]any{"a": 1}))
	f.mu.Lock()
	f.refuse = 1
	f.mu.Unlock()
	r, isErr := callTool(t, cs, "read_item", key("u1"))
	if r.Outcome != "found" || isErr || r.RetryAfterMs != 0 || len(r.RequestIDs) != 2 {
		t.Fatalf("result %+v (tool error %v), want found after one retry", r, isErr)
	}
}

// The other tools report throttled the same way.
func TestListToolsThrottled(t *testing.T) {
	cs, f := session(t, "rw")
	f.mu.Lock()
	f.refuse = 8
	f.mu.Unlock()
	for _, c := range []struct {
		tool string
		args map[string]any
	}{{"list_tables", map[string]any{}}, {"list_items", map[string]any{"table": "users"}}} {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: c.tool, Arguments: c.args})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(res.StructuredContent)
		var r struct {
			Outcome      string `json:"outcome"`
			RetryAfterMs int64  `json:"retry_after_ms"`
		}
		json.Unmarshal(raw, &r)
		if r.Outcome != "throttled" || r.RetryAfterMs != 20 || !res.IsError {
			t.Errorf("%s: %s (tool error %v), want throttled with retry_after_ms 20", c.tool, raw, res.IsError)
		}
	}
}

// The jitter window is J × 2^k: J is the wait alone without quota headers, and
// max(wait, 10 × instances / limit) with them (20/s, one instance: 500 ms).
func TestJitterWindow(t *testing.T) {
	h := http.Header{}
	h.Set("KV-Quota-Limit", "20")
	h.Set("KV-Quota-Instances", "1")
	for _, c := range []struct {
		h      http.Header
		k      int
		window time.Duration
	}{{http.Header{}, 0, 20 * time.Millisecond}, {http.Header{}, 2, 80 * time.Millisecond}, {h, 0, 500 * time.Millisecond}} {
		most := time.Duration(0)
		for i := 0; i < 200; i++ {
			most = max(most, jitter(20*time.Millisecond, c.h, c.k))
		}
		if most >= c.window || most < c.window/2 {
			t.Errorf("headers %v, retry %d: largest of 200 jitters %v, want within [%v/2, %v)", c.h, c.k+1, most, c.window, c.window)
		}
	}
}
