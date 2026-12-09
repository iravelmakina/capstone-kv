package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/pingcap/go-ycsb/pkg/ycsb"
)

// seedRecorder stands in for go-ycsb's core workload: it takes the seed the way core does
// (time.Now().UnixNano() in InitThread) and records it.
type seedRecorder struct {
	ycsb.Workload
	mu    sync.Mutex
	seeds map[int64]int
}

func (s *seedRecorder) InitThread(ctx context.Context, _, _ int) context.Context {
	seed := time.Now().UnixNano()
	s.mu.Lock()
	s.seeds[seed]++
	s.mu.Unlock()
	return ctx
}

// 64 threads starting together, as go-ycsb's client starts them, get 64 different seeds.
func TestDistinctSeeds(t *testing.T) {
	rec := &seedRecorder{seeds: map[int64]int{}}
	w := &distinctSeeds{Workload: rec}
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Add(1)
		go func() { defer wg.Done(); w.InitThread(context.Background(), i, 64) }()
	}
	wg.Wait()
	if len(rec.seeds) != 64 {
		t.Fatalf("64 threads got %d distinct seeds", len(rec.seeds))
	}
}
