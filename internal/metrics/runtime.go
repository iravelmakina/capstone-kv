package metrics

import (
	"io"
	"math"
	"runtime"
	rm "runtime/metrics"
	"sort"
)

// AddRuntime registers the Go runtime metrics the dashboard shows (ADR-0025): goroutines,
// heap in use, GC cycles and GC pause times, read from runtime/metrics on every scrape;
// and the process's CPU time with GOMAXPROCS (ADR-0039).
func (r *Registry) AddRuntime() {
	r.Gauge("go_goroutines", "Goroutines that currently exist.", func() float64 {
		return float64(runtime.NumGoroutine())
	})
	r.Gauge("go_heap_bytes", "Bytes of heap memory occupied by live and not-yet-freed objects.", func() float64 {
		return readUint("/memory/classes/heap/objects:bytes")
	})
	r.CounterFunc("go_gc_cycles_total", "Completed GC cycles since the process started.", func() float64 {
		return readUint("/gc/cycles/total:gc-cycles")
	})
	r.add(&gcPauses{bounds: []float64{0.00001, 0.0001, 0.0005, 0.001, 0.005, 0.01, 0.05, 0.1}})
	// CPU used and the CPUs the process may use (ADR-0039), for CoordinatorBound's CPU
	// condition: rate(process_cpu_seconds_total) / go_gomaxprocs.
	r.CounterFunc("process_cpu_seconds_total", "CPU time used by this process, user plus system, in seconds.", processCPUSeconds)
	r.Gauge("go_gomaxprocs", "CPUs the Go scheduler may use at once (GOMAXPROCS).", func() float64 {
		return float64(runtime.GOMAXPROCS(0))
	})
}

// AddBuildInfo registers kv_build_info{version,role} = 1 (M5, spec health-endpoints), the
// usual "info" metric: `count by (version) (kv_build_info)` shows which releases run.
func (r *Registry) AddBuildInfo(version, role string) {
	r.GaugeFunc("kv_build_info", "Always 1; the labels name the release this process runs.",
		[]string{"version", "role"}, func() []Sample {
			return []Sample{{Labels: []string{version, role}, Value: 1}}
		})
}

func readUint(name string) float64 {
	s := []rm.Sample{{Name: name}}
	rm.Read(s)
	if s[0].Value.Kind() != rm.KindUint64 {
		return 0
	}
	return float64(s[0].Value.Uint64())
}

// gcPauses turns the runtime's own pause histogram into our fixed buckets on every scrape.
// The runtime keeps finer buckets; each of its buckets is counted under the first of ours
// that its upper edge fits in, so a bound is never too low.
type gcPauses struct{ bounds []float64 }

func (g *gcPauses) write(w io.Writer, cn, cv []string) {
	s := []rm.Sample{{Name: "/gc/pauses:seconds"}}
	rm.Read(s)
	if s[0].Value.Kind() != rm.KindFloat64Histogram {
		return
	}
	h := s[0].Value.Float64Histogram()
	counts := make([]uint64, len(g.bounds)+1)
	var total uint64
	var sum float64
	for i, n := range h.Counts {
		if n == 0 {
			continue
		}
		lo, hi := h.Buckets[i], h.Buckets[i+1]
		j := sort.SearchFloat64s(g.bounds, hi)
		counts[j] += n
		total += n
		mid := hi // estimate of each pause in the bucket, for the sum
		if isFinite(lo) && isFinite(hi) {
			mid = (lo + hi) / 2
		} else if isFinite(lo) {
			mid = lo
		}
		sum += mid * float64(n)
	}
	hist := &Histogram{bounds: g.bounds, counts: counts, sum: sum, count: total}
	vec := &HistogramVec{bounds: g.bounds, v: newVec("go_gc_pause_seconds",
		"Stop-the-world GC pause times (sum estimated from bucket midpoints).", "histogram", nil,
		func() *Histogram { return hist })}
	vec.With()
	vec.write(w, cn, cv)
}

func isFinite(f float64) bool { return !math.IsInf(f, 0) && !math.IsNaN(f) }
