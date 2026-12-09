package quota

import (
	"strconv"
	"sync/atomic"
	"testing"
)

// L6, task 2.4: what one Allow costs on the coordinator's hot path, on the real clock.
// RunParallel runs GOMAXPROCS goroutines (set with -cpu), all on one key unless the case
// says otherwise, so the entry's mutex is as contended as it can be:
//
//	go test -run '^$' -bench Allow -benchmem -cpu 1,4,12 ./internal/quota
func BenchmarkAllow(b *testing.B) {
	// A quota no benchmark reaches: every call goes on, and takes the whole accepted path.
	unlimited := Limit{Rate: 1e12, Burst: 1 << 30}
	cases := []struct {
		name     string
		lim      *Limit
		instance string
		perG     bool // each goroutine its own key name, so no two share an entry
	}{
		{name: "no quota", lim: nil},
		{name: "one key accepted", lim: &unlimited},
		{name: "one key accepted with instance ID", lim: &unlimited, instance: "7f3a9c2e-client"},
		// tenant-b's quota: after the first 100 calls almost every call is refused.
		{name: "one key refused", lim: &Limit{Rate: 400, Burst: 100}},
		{name: "key per goroutine accepted", lim: &unlimited, perG: true},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			l := NewLimiter(nil)
			var next atomic.Int64
			var ok atomic.Int64
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				name := "tenant-b"
				if c.perG {
					name = "tenant-" + strconv.FormatInt(next.Add(1), 10)
				}
				n := int64(0)
				for pb.Next() {
					if l.Allow(name, c.lim, c.instance).OK {
						n++
					}
				}
				ok.Add(n)
			})
			b.ReportMetric(float64(ok.Load())/float64(b.N), "accepted/op")
		})
	}
}
