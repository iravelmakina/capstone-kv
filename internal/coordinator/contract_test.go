package coordinator

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/iravelmakina/capstone-kv/internal/cache"
	"github.com/iravelmakina/capstone-kv/internal/shard"
)

// TestContract checks the coordinator against api/openapi.yaml (spec "Contract test"):
//   - every operation in the file is exercised by at least one request below,
//   - every response status the coordinator returns is documented for that operation,
//   - error responses are JSON {"error": "..."}, as the Error schema says.
//
// Adding an operation to openapi.yaml without a request here fails the test, so the file
// and the code can't drift apart silently.
func TestContract(t *testing.T) { contract(t, false) }

// TestContractWithCache: the same requests with the read cache on (Bonus 3, task 5.1).
func TestContractWithCache(t *testing.T) { contract(t, true) }

func contract(t *testing.T, withCache bool) {
	documented := loadOperations(t, "../../api/openapi.yaml")

	ready := newCluster(t, 2, true)
	notReady := newCluster(t, 2, false)
	if withCache {
		for _, c := range []*cluster{ready, notReady} {
			c.obj.UseCache(cache.Config{MaxBytes: 1 << 20, TTL: time.Minute, MaxItem: 64 << 10})
		}
	}
	for _, c := range []*cluster{ready, notReady} {
		call(t, "POST", c.coord.URL+"/v1/tables", `{"name":"users","partitionKey":"userId"}`)
		call(t, "POST", c.coord.URL+"/v1/tables", `{"name":"orders","partitionKey":"customerId","sortKey":"orderId"}`)
	}
	r, n := ready.coord.URL, notReady.coord.URL
	for _, id := range []string{"3a", "3b", "3c"} { // a pending set for the migration steps
		ready.startNode(t, "shard-3", id)
	}
	ready.beat(t, "3a", "3b", "3c")

	type step struct{ op, method, url, body string }
	steps := []step{
		{"health", "GET", r + "/health", ""},
		{"health", "GET", n + "/health", ""}, // 503 until the shards have registered
		{"healthLive", "GET", n + "/health/live", ""},
		{"healthReady", "GET", r + "/health/ready", ""},
		{"healthReady", "GET", n + "/health/ready", ""}, // 503 with a reason
		{"version", "GET", r + "/version", ""},
		{"transferLeader", "POST", r + "/v1/admin/shards/shard-1/leader", `{"to":"9z"}`}, // 404
		{"transferLeader", "POST", r + "/v1/admin/shards/shard-1/leader", `{"x":1}`},     // 400
		{"transferLeader", "POST", r + "/v1/admin/shards/shard-1/leader", `{"to":"1b"}`}, // 200 or 409
		{"clusterState", "GET", r + "/v1/admin/cluster", ""},
		{"currentMigration", "GET", r + "/v1/admin/migrations/current", ""},         // 404: none yet
		{"abortMigration", "DELETE", r + "/v1/admin/migrations/current", ""},        // 404: none running
		{"startMigration", "POST", r + "/v1/admin/migrations", `{"add":"shard-9"}`}, // 404
		{"startMigration", "POST", r + "/v1/admin/migrations", `{"add":"shard-1"}`}, // 409: active
		{"startMigration", "POST", r + "/v1/admin/migrations", `{}`},                // 400
		{"startMigration", "POST", r + "/v1/admin/migrations", `{"add":"shard-3"}`}, // 201 (shard-3 pending)
		{"currentMigration", "GET", r + "/v1/admin/migrations/current", ""},         // 200
		{"abortMigration", "DELETE", r + "/v1/admin/migrations/current", ""},        // 200
		{"forgetShard", "DELETE", r + "/v1/admin/shards/shard-9", ""},               // 404
		{"forgetShard", "DELETE", r + "/v1/admin/shards/shard-2", ""},               // 409: a base set
		{"createTable", "POST", r + "/v1/tables", `{"name":"logs","partitionKey":"day"}`},
		{"createTable", "POST", r + "/v1/tables", `{"name":"logs","partitionKey":"day"}`}, // 409
		{"createTable", "POST", r + "/v1/tables", `{"name":""}`},                          // 400
		{"listTables", "GET", r + "/v1/tables", ""},
		{"getTable", "GET", r + "/v1/tables/users", ""},
		{"getTable", "GET", r + "/v1/tables/nope", ""}, // 404

		// Partition-key-only table.
		{"putItem", "PUT", r + "/v1/tables/users/items/u1", `{"name":"Ira"}`},
		{"putItem", "PUT", r + "/v1/tables/users/items/u1", `not json`},  // 400
		{"putItem", "PUT", r + "/v1/tables/nope/items/u1", `{"a":1}`},    // 404
		{"putItem", "PUT", n + "/v1/tables/users/items/u1", `{"a":1}`},   // 503
		{"getItem", "GET", r + "/v1/tables/users/items/u1", ""},          // 200
		{"getItem", "GET", r + "/v1/tables/users/items/missing", ""},     // 404
		{"getItem", "GET", r + "/v1/tables/orders/items/c1", ""},         // 400: needs sort key
		{"getItem", "GET", n + "/v1/tables/users/items/u1", ""},          // 503
		{"itemExists", "HEAD", r + "/v1/tables/users/items/u1", ""},      // 200
		{"itemExists", "HEAD", r + "/v1/tables/users/items/missing", ""}, // 404
		{"itemExists", "HEAD", r + "/v1/tables/orders/items/c1", ""},     // 400
		{"itemExists", "HEAD", n + "/v1/tables/users/items/u1", ""},      // 503
		{"deleteItem", "DELETE", r + "/v1/tables/users/items/u1", ""},    // 204
		{"deleteItem", "DELETE", r + "/v1/tables/users/items/u1", ""},    // 404
		{"deleteItem", "DELETE", r + "/v1/tables/orders/items/c1", ""},   // 400
		{"deleteItem", "DELETE", n + "/v1/tables/users/items/u1", ""},    // 503

		// Table with a sort key.
		{"putItemWithSortKey", "PUT", r + "/v1/tables/orders/items/c1/o1", `{"total":10}`},
		{"putItemWithSortKey", "PUT", r + "/v1/tables/users/items/u1/x", `{"a":1}`}, // 400: no sort key
		{"putItemWithSortKey", "PUT", r + "/v1/tables/nope/items/a/b", `{"a":1}`},   // 404
		{"putItemWithSortKey", "PUT", n + "/v1/tables/orders/items/c1/o1", `{"a":1}`},
		{"getItemWithSortKey", "GET", r + "/v1/tables/orders/items/c1/o1", ""},
		{"getItemWithSortKey", "GET", r + "/v1/tables/orders/items/c1/o2", ""},
		{"getItemWithSortKey", "GET", r + "/v1/tables/users/items/u1/x", ""},
		{"getItemWithSortKey", "GET", n + "/v1/tables/orders/items/c1/o1", ""},
		{"itemExistsWithSortKey", "HEAD", r + "/v1/tables/orders/items/c1/o1", ""},
		{"itemExistsWithSortKey", "HEAD", r + "/v1/tables/orders/items/c1/o2", ""},
		{"itemExistsWithSortKey", "HEAD", r + "/v1/tables/users/items/u1/x", ""},
		{"itemExistsWithSortKey", "HEAD", n + "/v1/tables/orders/items/c1/o1", ""},
		{"deleteItemWithSortKey", "DELETE", r + "/v1/tables/orders/items/c1/o1", ""},
		{"deleteItemWithSortKey", "DELETE", r + "/v1/tables/orders/items/c1/o1", ""},
		{"deleteItemWithSortKey", "DELETE", r + "/v1/tables/users/items/u1/x", ""},
		{"deleteItemWithSortKey", "DELETE", n + "/v1/tables/orders/items/c1/o1", ""},

		// Listing (ADR-0042).
		{"listItems", "GET", r + "/v1/tables/users/items", ""},                  // 200
		{"listItems", "GET", r + "/v1/tables/orders/items?partitionKey=c1", ""}, // 200
		{"listItems", "GET", r + "/v1/tables/users/items?limit=0", ""},          // 400
		{"listItems", "GET", r + "/v1/tables/nope/items", ""},                   // 404
		{"listItems", "GET", n + "/v1/tables/users/items", ""},                  // 503
	}

	exercised := map[string]bool{}
	for _, s := range steps {
		codes, ok := documented[s.op]
		if !ok {
			t.Fatalf("step uses %q, which isn't in openapi.yaml", s.op)
		}
		exercised[s.op] = true
		code, body := call(t, s.method, s.url, s.body)
		if !codes[code] {
			t.Errorf("%s %s -> %d, not documented for %s (documented: %v)", s.method, s.url, code, s.op, keys(codes))
		}
		// Error bodies follow the Error schema; HEAD has no body, and a 503 from /health
		// or /health/ready is a Health or Readiness body (documented that way).
		if code >= 400 && s.method != "HEAD" && s.op != "health" && s.op != "healthReady" {
			var e struct {
				Error string `json:"error"`
			}
			if json.Unmarshal([]byte(body), &e) != nil || e.Error == "" {
				t.Errorf("%s %s -> %d with body %q, want {\"error\": ...}", s.method, s.url, code, body)
			}
		}
	}
	// With API keys and versions (ADR-0027, ADR-0028): 401, 403 and 412 are documented
	// where the coordinator returns them.
	keyedCluster := newCluster(t, 1, true)
	send := keyed(t, keyedCluster)
	k := keyedCluster.coord.URL
	send("POST", k+"/v1/tables", `{"name":"users","partitionKey":"userId"}`, "ops-key")
	send("PUT", k+"/v1/tables/users/items/u1", `{"a":1}`, "ops-key")
	for _, s := range []struct{ op, method, url, body, key string }{
		{"listTables", "GET", k + "/v1/tables", "", ""},                                             // 401
		{"createTable", "POST", k + "/v1/tables", `{"name":"x","partitionKey":"y"}`, "mcp-key"},     // 403
		{"getTable", "GET", k + "/v1/tables/users", "", "nope"},                                     // 401
		{"getItem", "GET", k + "/v1/tables/users/items/u1", "", ""},                                 // 401
		{"itemExists", "HEAD", k + "/v1/tables/users/items/u1", "", ""},                             // 401
		{"deleteItem", "DELETE", k + "/v1/tables/users/items/u1", "", "mcp-key"},                    // 403
		{"putItem", "PUT", k + "/v1/tables/users/items/u1", `{"a":2}`, ""},                          // 401
		{"listItems", "GET", k + "/v1/tables/users/items", "", ""},                                  // 401
		{"listItems", "GET", k + "/v1/tables/users/items", "", "status-key"},                        // 403
		{"transferLeader", "POST", k + "/v1/admin/shards/shard-1/leader", `{"to":"1b"}`, ""},        // 401
		{"transferLeader", "POST", k + "/v1/admin/shards/shard-1/leader", `{"to":"1b"}`, "mcp-key"}, // 403
		{"clusterState", "GET", k + "/v1/admin/cluster", "", ""},                                    // 401
		{"clusterState", "GET", k + "/v1/admin/cluster", "", "mcp-key"},                             // 403
		{"startMigration", "POST", k + "/v1/admin/migrations", `{"add":"shard-3"}`, ""},             // 401
		{"startMigration", "POST", k + "/v1/admin/migrations", `{"add":"shard-3"}`, "mcp-key"},      // 403
		{"currentMigration", "GET", k + "/v1/admin/migrations/current", "", ""},                     // 401
		{"currentMigration", "GET", k + "/v1/admin/migrations/current", "", "mcp-key"},              // 403
		{"abortMigration", "DELETE", k + "/v1/admin/migrations/current", "", ""},                    // 401
		{"abortMigration", "DELETE", k + "/v1/admin/migrations/current", "", "status-key"},          // 403
		{"forgetShard", "DELETE", k + "/v1/admin/shards/shard-3", "", ""},                           // 401
		{"forgetShard", "DELETE", k + "/v1/admin/shards/shard-3", "", "status-key"},                 // 403
	} {
		code, _ := send(s.method, s.url, s.body, s.key)
		if !documented[s.op][code] {
			t.Errorf("%s %s -> %d, not documented for %s", s.method, s.url, code, s.op)
		}
	}
	req, _ := http.NewRequest("PUT", k+"/v1/tables/users/items/u1", strings.NewReader(`{"a":3}`))
	req.Header.Set("Authorization", "Bearer ops-key")
	req.Header.Set("If-None-Match", "*")
	if resp, err := http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != 412 || !documented["putItem"][412] {
			t.Errorf("create-only put over an existing item -> %d (412 documented: %v)", resp.StatusCode, documented["putItem"][412])
		}
	}

	// Quotas (Bonus 1): every public operation documents the 429 a key over its quota gets,
	// whatever its scope or the item. "throttled" spends its one token, then every request
	// is refused (the next token is 100 s away).
	send("GET", k+"/v1/tables", "", "throttled-key")
	throttled := map[string]bool{}
	for _, s := range steps {
		if throttled[s.op] || !strings.HasPrefix(s.url, r+"/v1/") {
			continue // health and version have no key and are never limited
		}
		throttled[s.op] = true
		code, body := send(s.method, k+strings.TrimPrefix(s.url, r), s.body, "throttled-key")
		if code != 429 || !documented[s.op][429] {
			t.Errorf("%s %s with a key over its quota -> %d (429 documented: %v)", s.method, s.url, code, documented[s.op][429])
		}
		if s.method != "HEAD" && !strings.Contains(body, `"retryAfterMs":`) {
			t.Errorf("%s %s: 429 body %q has no retryAfterMs", s.method, s.url, body)
		}
	}
	for op := range documented {
		if op != "health" && op != "healthLive" && op != "healthReady" && op != "version" && !throttled[op] {
			t.Errorf("operation %s was not sent with a key over its quota", op)
		}
	}

	for op := range documented {
		if !exercised[op] {
			t.Errorf("operation %s is in openapi.yaml but not exercised by this test", op)
		}
	}
}

// loadOperations returns operationId -> set of documented status codes, following
// path-level $refs into components/pathItems.
func loadOperations(t *testing.T, path string) map[string]map[int]bool {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths      map[string]map[string]any `yaml:"paths"`
		Components struct {
			PathItems map[string]map[string]any `yaml:"pathItems"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	ops := map[string]map[int]bool{}
	for p, item := range doc.Paths {
		if ref, ok := item["$ref"].(string); ok {
			item = doc.Components.PathItems[strings.TrimPrefix(ref, "#/components/pathItems/")]
			if item == nil {
				t.Fatalf("%s: unresolved %s", p, ref)
			}
		}
		for _, method := range []string{"get", "put", "post", "delete", "head"} {
			op, ok := item[method].(map[string]any)
			if !ok {
				continue
			}
			id, _ := op["operationId"].(string)
			codes := map[int]bool{}
			for status := range op["responses"].(map[string]any) {
				var c int
				json.Unmarshal([]byte(status), &c)
				codes[c] = true
			}
			ops[id] = codes
		}
	}
	return ops
}

func keys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

// TestInternalContract does the same for api/internal-openapi.yaml: the coordinator's
// membership endpoints and a shard's key-value endpoints (spec task 10.6). Every operation
// must be exercised and every returned status documented.
func TestInternalContract(t *testing.T) {
	documented := loadOperations(t, "../../api/internal-openapi.yaml")
	c := newCluster(t, 2, true)
	leader := c.leaderOf(t, "shard-1")
	co, sh := c.inner.URL, leader.srv.URL // the coordinator's internal port (ADR-0040)
	// A follower of the same shard: others() lists every replica of the cluster in map
	// order, so its first entry was sometimes shard-2's leader, which answered 200.
	var follower string
	for _, id := range c.others(leader.id) {
		if c.nodes[id].shard == leader.shard {
			follower = c.nodes[id].srv.URL
			break
		}
	}
	key := sh + shard.KeyPath(shard.StorageKey("users", "u1", ""))
	missing := sh + shard.KeyPath(shard.StorageKey("users", "nope", ""))
	badKey := sh + "/internal/v1/kv/not*base64"
	big := `{"a":"` + strings.Repeat("x", 1<<20) + `"}`

	type step struct {
		op, method, url, body string
		errorBody             bool // the response must be {"error": ...}
	}
	list := shard.ListPath("users\x00", "", 10) // a scan page of table users
	steps := []step{
		{"replicaHeartbeat", "POST", co + "/internal/v1/replicas", `{"shard":"shard-1","replica":"` + leader.id + `","address":"` + sh + `","epoch":1,"last":{"epoch":0,"lsn":0}}`, false},
		{"replicaHeartbeat", "POST", co + "/internal/v1/replicas", `{"shard":"bad id"}`, true}, // 400
		{"listShards", "GET", co + "/internal/v1/shards", "", false},

		{"shardPut", "PUT", key, `{"name":"Ira"}`, false},
		{"shardPut", "PUT", badKey, `{"a":1}`, true}, // 400
		{"shardPut", "PUT", key, big, true},          // 413
		{"shardGet", "GET", key, "", false},
		{"shardGet", "GET", missing, "", false}, // 404, no body
		{"shardGet", "GET", badKey, "", true},   // 400
		{"shardExists", "HEAD", key, "", false},
		{"shardExists", "HEAD", missing, "", false},
		{"shardExists", "HEAD", badKey, "", false},
		{"shardDelete", "DELETE", key, "", false},
		{"shardDelete", "DELETE", key, "", false}, // 404, nothing written
		{"shardDelete", "DELETE", badKey, "", true},
		{"shardLog", "GET", sh + "/internal/v1/log?replica=x&epoch=0&lsn=0&hash=0&max=10", "", false},
		{"shardLog", "GET", sh + "/internal/v1/log?replica=x&lsn=nope", "", true},                           // 400
		{"shardLog", "GET", follower + "/internal/v1/log?replica=x&epoch=0&lsn=0&hash=0&max=10", "", true},  // 409
		{"shardPut", "PUT", follower + shard.KeyPath(shard.StorageKey("users", "u2", "")), `{"a":1}`, true}, // 409
		{"shardList", "GET", sh + list, "", true},                                                           // 400: no X-KV-Epoch
	}

	exercised := map[string]bool{}
	for _, s := range steps {
		codes, ok := documented[s.op]
		if !ok {
			t.Fatalf("step uses %q, which isn't in internal-openapi.yaml", s.op)
		}
		exercised[s.op] = true
		code, body := call(t, s.method, s.url, s.body)
		if !codes[code] {
			t.Errorf("%s %s -> %d, not documented for %s (documented: %v)", s.method, s.url, code, s.op, keys(codes))
		}
		if s.errorBody {
			var e struct {
				Error string `json:"error"`
			}
			if json.Unmarshal([]byte(body), &e) != nil || e.Error == "" {
				t.Errorf("%s %s -> %d with body %q, want {\"error\": ...}", s.method, s.url, code, body)
			}
		}
	}
	// Listing with the epoch named: the leader answers, a follower refuses (409).
	for _, u := range []string{sh + list, follower + list} {
		exercised["shardList"] = true
		if code, _ := callEpoch(t, u, "1"); !documented["shardList"][code] {
			t.Errorf("GET %s -> %d, not documented for shardList", u, code)
		}
	}
	for op := range documented {
		if !exercised[op] {
			t.Errorf("operation %s is in internal-openapi.yaml but not exercised by this test", op)
		}
	}
}

// callEpoch is a GET naming the epoch the replica should lead (listing, ADR-0042).
func callEpoch(t *testing.T, url, epoch string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set(shard.HeaderEpoch, epoch)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}
