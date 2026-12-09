package coordinator

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/iravelmakina/capstone-kv/internal/auth"
	"github.com/iravelmakina/capstone-kv/internal/buildinfo"
	"github.com/iravelmakina/capstone-kv/internal/cache"
	"github.com/iravelmakina/capstone-kv/internal/httpx"
	"github.com/iravelmakina/capstone-kv/internal/metrics"
	"github.com/iravelmakina/capstone-kv/internal/quota"
)

// reqInfo is what the handlers learn about a request while serving it, read back by
// observe for the metrics and the log line (ADR-0025, ADR-0029).
type reqInfo struct {
	id        string
	principal string        // the API key's name; "-" before authentication
	shard     string        // the shard the item belongs to, once routed
	keyHash   string        // a hash of the storage key, never the key itself
	replicas  []string      // reads: "1a=2.1ms" per replica asked
	cache     string        // reads: hit, miss or bypass (Bonus 3, ADR-0049)
	throttled bool          // answered 429 by the key's quota: no log line of its own (ADR-0046)
	quotaWait time.Duration // time slept for the key's next token (ADR-0052); not in the latency SLI (ADR-0054)
}

type infoKey struct{}

// info returns the request's reqInfo; requests that didn't pass through observe get an
// empty one, so handlers never have to check.
func info(r *http.Request) *reqInfo {
	if ri, ok := r.Context().Value(infoKey{}).(*reqInfo); ok {
		return ri
	}
	return &reqInfo{principal: "-"}
}

// coordMetrics are the coordinator's own series.
type coordMetrics struct {
	reg      *metrics.Registry
	requests *metrics.CounterVec   // kv_requests_total{op,code,shard,principal}
	latency  *metrics.HistogramVec // kv_request_duration_seconds{op,shard}
	hold     *metrics.HistogramVec // kv_write_hold_seconds{shard}

	// The read cache (Bonus 3, ADR-0049 decision 8): empty while the cache is off.
	cacheRequests *metrics.CounterVec // kv_cache_requests_total{result}
	cacheSkipped  *metrics.CounterVec // kv_cache_fills_skipped_total{reason}
	cacheEvicted  *metrics.CounterVec // kv_cache_evictions_total{reason}

	// Quotas (Bonus 1, ADR-0052 decision 6): requests that named their client instance.
	paced *metrics.CounterVec // kv_quota_paced_requests_total{principal,refused}
	// The time admitted requests waited for a token, kept out of latency (ADR-0054).
	quotaWait *metrics.HistogramVec // kv_quota_wait_seconds{principal}
}

// quotaWaitBuckets cover ADR-0052's bound of 25 ms, plus a little for oversleeping.
var quotaWaitBuckets = []float64{0.001, 0.002, 0.005, 0.01, 0.015, 0.02, 0.025, 0.03}

func newCoordMetrics(m *Membership) *coordMetrics {
	reg := metrics.New()
	cm := &coordMetrics{
		reg: reg,
		requests: reg.Counter("kv_requests_total",
			"Public API requests by operation, status code, shard and API key name.", "op", "code", "shard", "principal"),
		latency: reg.Histogram("kv_request_duration_seconds",
			"Public API request latency at the coordinator, by operation and shard.", metrics.LatencyBuckets, "op", "shard"),
		hold: reg.Histogram("kv_write_hold_seconds",
			"Time writes waited on a shard's write hold (planned leader transfer, ADR-0036).", metrics.LatencyBuckets, "shard"),
		cacheRequests: reg.Counter("kv_cache_requests_total",
			"Item reads by where the answer came from: hit, miss or bypass (read cache, ADR-0049).", "result"),
		cacheSkipped: reg.Counter("kv_cache_fills_skipped_total",
			"Read answers not stored in the cache, by reason (ADR-0050, ADR-0051).", "reason"),
		cacheEvicted: reg.Counter("kv_cache_evictions_total",
			"Cached answers removed by size, TTL or an owner/epoch change.", "reason"),
		paced: reg.Counter("kv_quota_paced_requests_total",
			"Requests of limited keys that carried KV-Client-Instance (clients that pace themselves), by key name and whether refused.",
			"principal", "refused"),
		quotaWait: reg.Histogram("kv_quota_wait_seconds",
			"Time admitted requests of limited keys waited in the coordinator for their token (ADR-0052), by key name; not part of kv_request_duration_seconds (ADR-0054).",
			quotaWaitBuckets, "principal"),
	}
	reg.GaugeFunc("kv_replica_up", "1 if the replica has sent a heartbeat within the timeout.",
		[]string{"shard", "replica", "node"}, func() []metrics.Sample {
			var out []metrics.Sample
			for _, s := range m.Status() {
				for _, r := range s.Replicas {
					out = append(out, metrics.Sample{Labels: []string{s.ID, r.ID, nodeOf(r.Address)}, Value: boolValue(r.Available)})
				}
			}
			return out
		})
	reg.GaugeFunc("kv_shard_has_leader", "1 if the shard has a leader that is alive.",
		[]string{"shard"}, func() []metrics.Sample {
			var out []metrics.Sample
			for _, s := range m.Status() {
				alive := false
				for _, r := range s.Replicas {
					alive = alive || (r.ID == s.Leader && r.Available)
				}
				out = append(out, metrics.Sample{Labels: []string{s.ID}, Value: boolValue(alive)})
			}
			return out
		})
	reg.GaugeFunc("kv_shard_leader_epoch", "The shard's current leader epoch; a step is a leader change.",
		[]string{"shard", "leader"}, func() []metrics.Sample {
			var out []metrics.Sample
			for _, s := range m.Status() {
				out = append(out, metrics.Sample{Labels: []string{s.ID, s.Leader}, Value: float64(s.Epoch)})
			}
			return out
		})
	reg.GaugeFunc("kv_replica_last_lsn", "The last LSN each replica reported in its heartbeat.",
		[]string{"shard", "replica"}, func() []metrics.Sample {
			var out []metrics.Sample
			for _, s := range m.Status() {
				for _, r := range s.Replicas {
					out = append(out, metrics.Sample{Labels: []string{s.ID, r.ID}, Value: float64(r.Last.LSN)})
				}
			}
			return out
		})
	reg.GaugeFunc("kv_shard_state", "1 for each replica set's state: pending, active, leaving or retired (ADR-0033).",
		[]string{"shard", "state"}, func() []metrics.Sample {
			var out []metrics.Sample
			for _, s := range m.Status() {
				out = append(out, metrics.Sample{Labels: []string{s.ID, s.State}, Value: 1})
			}
			return out
		})
	reg.Gauge("kv_ring_shards", "Replica sets on the hash ring (active or leaving): the store's capacity in sets.",
		func() float64 {
			n := 0
			for _, s := range m.Status() {
				if onRing(s.State) {
					n++
				}
			}
			return float64(n)
		})
	reg.Gauge("kv_migration_running", "1 while a migration (a ring change, ADR-0033) is running.", func() float64 {
		return boolValue(m.CurrentMigration().Running())
	})
	reg.GaugeFunc("kv_migration_phase", "1 for the current (or last) migration's phase.", []string{"migration", "phase"},
		func() []metrics.Sample {
			if mg := m.CurrentMigration(); mg != nil {
				return []metrics.Sample{{Labels: []string{mg.ID, mg.Phase}, Value: 1}}
			}
			return nil
		})
	reg.CounterFunc("kv_migration_progress_total",
		"Records copied or scanned and steps completed by the migration runner; flat while running = stalled.",
		func() float64 { return float64(m.migProgress.Load()) })
	sourceSamples := func(value func(*SourceProgress) float64) func() []metrics.Sample {
		return func() []metrics.Sample {
			mg := m.CurrentMigration()
			if !mg.Running() {
				return nil
			}
			var out []metrics.Sample
			for src, p := range mg.Sources {
				out = append(out, metrics.Sample{Labels: []string{src}, Value: value(p)})
			}
			return out
		}
	}
	reg.GaugeFunc("kv_migration_records_copied", "Running migration: records applied on new owners, per source.",
		[]string{"source"}, sourceSamples(func(p *SourceProgress) float64 { return float64(p.Copied) }))
	reg.GaugeFunc("kv_migration_records_left", "Running migration: committed records the source still has to send (tail).",
		[]string{"source"}, sourceSamples(func(p *SourceProgress) float64 { return float64(max(p.Left, 0)) }))
	reg.Gauge("kv_nodes", "Nodes (instances) the coordinator knows a live replica on: capacity in machines.", func() float64 {
		nodes := map[string]bool{}
		for _, s := range m.Status() {
			for _, r := range s.Replicas {
				if r.Available {
					nodes[nodeOf(r.Address)] = true
				}
			}
		}
		return float64(len(nodes))
	})
	reg.GaugeFunc("kv_node_leaders", "Shard leaders running on each node (ADR-0036: at most one where possible).",
		[]string{"node"}, func() []metrics.Sample {
			perNode, _ := m.LeaderPlacement()
			out := make([]metrics.Sample, 0, len(perNode))
			for node, n := range perNode {
				out = append(out, metrics.Sample{Labels: []string{node}, Value: float64(n)})
			}
			return out
		})
	reg.Gauge("kv_leaders_colocated",
		"Shards whose leader shares a node with another leader while a live follower is on a leaderless node.",
		func() float64 {
			_, colocated := m.LeaderPlacement()
			return float64(len(colocated))
		})
	reg.AddRuntime()
	reg.AddBuildInfo(buildinfo.Version, "coordinator")
	return cm
}

// nodeOf is the host part of a replica's address: replicas on the same instance share it,
// which is how alerts tell a node down from one replica down (ADR-0020 placement).
func nodeOf(address string) string {
	if u, err := url.Parse(address); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return address
}

// portOf is ":8081" for a replica address, so a log line tells two replicas on one node apart.
func portOf(address string) string {
	if u, err := url.Parse(address); err == nil && u.Port() != "" {
		return ":" + u.Port()
	}
	return ""
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// itemOp names an item request's operation for metrics and logs.
func itemOp(r *http.Request) string {
	switch r.Method {
	case http.MethodPut:
		return "write"
	case http.MethodDelete:
		return "delete"
	case http.MethodHead:
		return "exists"
	}
	return "read"
}

// UseCache turns the read cache on (Bonus 3, ADR-0049). Called once, before serving.
func (c *Coordinator) UseCache(cfg cache.Config) {
	cfg.Evicted = func(reason string) { c.metrics.cacheEvicted.With(reason).Inc() }
	c.cache = cache.New(cfg)
	c.metrics.reg.Gauge("kv_cache_bytes", "Accounted bytes of the read cache: keys, values, markers and overhead.",
		func() float64 { return float64(c.cache.Stats().Bytes) })
	c.metrics.reg.Gauge("kv_cache_entries", "Items with an answer in the read cache.",
		func() float64 { return float64(c.cache.Stats().Entries) })
}

// UseKeys makes every public route require an API key with the right scope (ADR-0027),
// and limits the keys that have a quota (Bonus 1, ADR-0046). RunQuotas does the limiter's
// periodic work.
func (c *Coordinator) UseKeys(k *auth.Keyring) {
	c.keys = k
	c.limiter = quota.NewLimiter(nil)
	limits := func(value func(quota.Limit) float64) func() []metrics.Sample {
		return func() []metrics.Sample {
			var out []metrics.Sample
			for name, lim := range c.keys.Limits() {
				out = append(out, metrics.Sample{Labels: []string{name}, Value: value(lim)})
			}
			return out
		}
	}
	reg := c.metrics.reg
	reg.GaugeFunc("kv_quota_rate", "Each limited key name's quota: requests per second.",
		[]string{"principal"}, limits(func(l quota.Limit) float64 { return l.Rate }))
	reg.GaugeFunc("kv_quota_burst", "Each limited key name's quota: the burst, in requests.",
		[]string{"principal"}, limits(func(l quota.Limit) float64 { return float64(l.Burst) }))
	reg.GaugeFunc("kv_quota_client_instances", "Client instances of each limited key name seen in the last 10 s.",
		[]string{"principal"}, func() []metrics.Sample {
			var out []metrics.Sample
			for name, n := range c.limiter.Instances() {
				out = append(out, metrics.Sample{Labels: []string{name}, Value: float64(n)})
			}
			return out
		})
}

// HeaderClientInstance names the client process a request comes from, so the coordinator
// can count how many share a key's quota (ADR-0047). Optional; 1-64 letters, digits or '-'.
const HeaderClientInstance = "KV-Client-Instance"

// RunQuotas does the limiter's periodic work until ctx ends: every 10 s one "throttled"
// log line per key refused in that time, instead of a line per 429 (ADR-0046, decision 7),
// and every minute a sweep that frees the buckets of idle keys and of names that left the
// keys file or lost their quota. Call it after UseKeys.
func (c *Coordinator) RunQuotas(ctx context.Context) {
	logs, sweeps := time.NewTicker(throttledWindow), time.NewTicker(time.Minute)
	defer logs.Stop()
	defer sweeps.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-logs.C:
			c.logThrottled()
		case <-sweeps.C:
			c.limiter.Sweep(c.keys.Limits())
		}
	}
}

const throttledWindow = 10 * time.Second

// logThrottled writes one line per key name refused since the last call, in name order:
// {"msg":"throttled","principal":"tenant-a","count":4210,"window_s":10}.
func (c *Coordinator) logThrottled() {
	refused := c.limiter.TakeRefusals()
	names := make([]string, 0, len(refused))
	for name := range refused {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		slog.Info("throttled", "principal", name, "count", refused[name], "window_s", throttledWindow.Seconds())
	}
}

// scopeOf is the scope an operation needs.
func scopeOf(op, method string) string {
	switch {
	case op == "write":
		return auth.Write
	case op == "delete":
		return auth.Delete
	case op == "table" && method == http.MethodPost:
		return auth.Admin
	case op == "admin": // M5 admin actions: migrations, leader transfer
		return auth.Admin
	case op == "status": // M5 admin reads: cluster state, migration
		return auth.Status
	}
	return auth.Read
}

// observe wraps a public route: it gives the request an ID (returned to the client),
// checks its API key, quota and scope, and afterwards counts it, records its latency and
// logs one JSON line about it, naming the key (never its value). A 429 from the key's quota
// is counted and timed but not logged on its own line: RunQuotas logs them per key. The
// latency recorded leaves out any wait for the key's next token (ADR-0054): that wait is
// in kv_quota_wait_seconds and in the log line, whose duration_ms stays the whole time.
func (c *Coordinator) observe(op func(*http.Request) string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ri := &reqInfo{id: httpx.RequestID(r), principal: "-"}
		w.Header().Set(httpx.HeaderRequestID, ri.id)
		rec := &httpx.StatusRecorder{ResponseWriter: w}
		name := op(r)
		if c.authorize(rec, r, ri, scopeOf(name, r.Method)) {
			h(rec, r.WithContext(context.WithValue(r.Context(), infoKey{}, ri)))
		}

		code, took := rec.Code(), time.Since(start)
		c.metrics.requests.With(name, strconv.Itoa(code), ri.shard, ri.principal).Inc()
		c.metrics.latency.With(name, ri.shard).Observe((took - ri.quotaWait).Seconds())
		attrs := []any{"request_id", ri.id, "principal", ri.principal, "op", name, "status", code,
			"duration_ms", float64(took.Microseconds()) / 1000}
		if ri.quotaWait > 0 {
			attrs = append(attrs, "quota_wait_ms", float64(ri.quotaWait.Microseconds())/1000)
		}
		if ri.shard != "" {
			attrs = append(attrs, "shard", ri.shard, "key_hash", ri.keyHash)
		}
		if len(ri.replicas) > 0 {
			attrs = append(attrs, "replicas", strings.Join(ri.replicas, ","))
		}
		if ri.cache != "" {
			attrs = append(attrs, "cache", ri.cache)
		}
		if !ri.throttled {
			slog.Info("request", attrs...)
		}
	}
}

// authorize checks the request's key, records its name as the principal, takes a token
// from the key's quota and checks the scope, in that order (ADR-0052, decision 2): a 401
// takes no token, a 403 takes one. It answers 401, 429 or 403 itself when the request may
// not go on.
func (c *Coordinator) authorize(w http.ResponseWriter, r *http.Request, ri *reqInfo, scope string) bool {
	if c.keys == nil {
		return true
	}
	key, ok := c.keys.Check(auth.Bearer(r.Header.Get("Authorization")))
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="capstone-kv"`)
		httpx.WriteError(w, http.StatusUnauthorized, "a valid API key is required: Authorization: Bearer <key>")
		return false
	}
	ri.principal = key.Name
	if !c.admit(w, r, ri, key) {
		return false
	}
	if !key.Allows(scope) {
		httpx.WriteError(w, http.StatusForbidden, "this key may not "+scope)
		return false
	}
	return true
}

// admit takes one token from the key's quota (ADR-0046, ADR-0052). A key without a quota
// always goes on, and its answers carry no quota headers. Every answer to a limited key
// carries them, refused or not. A token due within 25 ms is waited for here; the time
// actually slept goes to kv_quota_wait_seconds and ri.quotaWait, not to the latency SLI
// (ADR-0054). A token further away gets a 429, before any replica is asked.
func (c *Coordinator) admit(w http.ResponseWriter, r *http.Request, ri *reqInfo, key auth.Key) bool {
	d := c.limiter.Allow(key.Name, key.Quota, r.Header.Get(HeaderClientInstance))
	if !d.Limited {
		return true
	}
	if d.Paced {
		c.metrics.paced.With(key.Name, strconv.FormatBool(!d.OK)).Inc()
	}
	rate := strconv.FormatFloat(d.Limit.Rate, 'f', -1, 64)
	h := w.Header()
	h.Set("KV-Quota-Limit", rate)
	h.Set("KV-Quota-Burst", strconv.Itoa(d.Limit.Burst))
	h.Set("KV-Quota-Instances", strconv.Itoa(d.Instances))
	if !d.OK {
		ri.throttled = true
		// A refused request's wait is over 25 ms (MaxDelay), so rounded up it is at least 1 s.
		h.Set("Retry-After", strconv.FormatInt(ceilDiv(d.Wait, time.Second), 10))
		httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":        fmt.Sprintf("quota exceeded for key %s: %s requests/s, burst %d", key.Name, rate, d.Limit.Burst),
			"retryAfterMs": ceilDiv(d.Wait, time.Millisecond),
		})
		return false
	}
	if d.Delay > 0 {
		slept := time.Now()
		if c.sleep != nil {
			c.sleep(d.Delay)
		} else {
			time.Sleep(d.Delay)
		}
		ri.quotaWait = time.Since(slept)
		c.metrics.quotaWait.With(key.Name).Observe(ri.quotaWait.Seconds())
	}
	return true
}

// ceilDiv is d in whole units, rounded up: 27.5 ms is 28 ms, 30 ms is 1 s. It doesn't
// overflow for the largest Duration, which a very slow quota's wait can be.
func ceilDiv(d, unit time.Duration) int64 {
	n := int64(d / unit)
	if d%unit != 0 {
		n++
	}
	return n
}

// SDHandler is Prometheus' HTTP service discovery for the replicas (ADR-0035): every
// replica of a set that isn't retired, at its metrics port (its API port + 1100: 9181-9183
// in AWS, 9180 inside each local container). New replica sets are scraped as soon as they
// register, without editing a target list. Served on the metrics port, next to /metrics.
func (c *Coordinator) SDHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targets := []string{}
		for _, s := range c.members.Status() {
			if s.State == StateRetired {
				continue
			}
			for _, r := range s.Replicas {
				if t := metricsTarget(r.Address); t != "" {
					targets = append(targets, t)
				}
			}
		}
		sort.Strings(targets)
		httpx.WriteJSON(w, http.StatusOK, []map[string]any{{"targets": targets}})
	})
}

// metricsTarget is host:port of a replica's metrics listener, from its API address.
func metricsTarget(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		return ""
	}
	return net.JoinHostPort(u.Hostname(), strconv.Itoa(port+1100))
}

// MetricsHandler serves the coordinator's metrics, on the metrics port (ADR-0025).
func (c *Coordinator) MetricsHandler() http.Handler { return c.metrics.reg.Handler() }
