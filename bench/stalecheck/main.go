// Command stalecheck is the end-to-end staleness checker for the coordinator's read cache
// (Bonus 3, task 6.3a; design "When the cache hurts"). One writer per key writes 1, 2, 3, ...
// and records the highest value acknowledged (200). Readers, before each read, note that
// value; a read that then returns a smaller one is stale: it started after an
// acknowledged write and returned something older. Run it while leaders move and
// replicas stop (scripts/cache-failure-tests.sh).
//
//	stalecheck -url http://localhost:8080 -key-file secrets/ops.key -duration 150s
//
// The API key is read from a file, never from the command line. Prints a summary and
// exits 1 if any read was stale.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func main() {
	base := flag.String("url", "http://localhost:8080", "coordinator base URL")
	keyFile := flag.String("key-file", "", "file holding an API key with read and write scopes")
	table := flag.String("table", "stalecheck", "table to use (created if missing)")
	nKeys := flag.Int("keys", 20, "keys, one writer each")
	readers := flag.Int("readers", 32, "concurrent readers")
	pause := flag.Duration("write-pause", 20*time.Millisecond, "longest random pause between a key's writes, so reads can hit")
	duration := flag.Duration("duration", 2*time.Minute, "how long to run")
	flag.Parse()

	key := ""
	if *keyFile != "" {
		raw, err := os.ReadFile(*keyFile)
		if err != nil {
			log.Fatal(err)
		}
		key = strings.TrimSpace(string(raw))
	}
	// One kept-alive connection per goroutine. Go's default keeps only 2 idle per host, so
	// the rest would open and close a connection per request; on macOS the closed ones pile
	// up in TIME_WAIT until new localhost connections stall (the first run did).
	conns := *nKeys + *readers
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		MaxIdleConns: conns, MaxIdleConnsPerHost: conns, IdleConnTimeout: 90 * time.Second}}
	do := func(method, url string, body []byte) (int, []byte, string) {
		req, _ := http.NewRequest(method, url, bytes.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b, resp.Header.Get("X-KV-Cache")
	}
	do("POST", *base+"/v1/tables", []byte(`{"name":"`+*table+`","partitionKey":"k"}`))
	item := func(i int) string { return fmt.Sprintf("%s/v1/tables/%s/items/key-%d", *base, *table, i) }

	acked := make([]atomic.Int64, *nKeys)
	var stop atomic.Bool
	var wg sync.WaitGroup
	var mu sync.Mutex
	writes, reads := map[int]int{}, map[string]int{} // by status; by "status cache"
	var stale []string

	for i := range *nKeys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for v := int64(1); !stop.Load(); v++ {
				code, _, _ := do("PUT", item(i), []byte(fmt.Sprintf(`{"v":%d}`, v)))
				if code == http.StatusOK {
					acked[i].Store(v)
				}
				mu.Lock()
				writes[code]++
				mu.Unlock()
				time.Sleep(time.Duration(rand.Int64N(int64(*pause) + 1)))
			}
		}()
	}
	for range *readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				i := rand.IntN(*nKeys)
				floor := acked[i].Load()
				start := time.Now()
				code, body, src := do("GET", item(i), nil)
				mu.Lock()
				reads[fmt.Sprintf("%d %s", code, src)]++
				mu.Unlock()
				if code != http.StatusOK {
					continue
				}
				var got struct{ V int64 }
				if json.Unmarshal(body, &got) == nil && got.V < floor {
					mu.Lock()
					stale = append(stale, fmt.Sprintf("%s key-%d: read %d after %d was acknowledged (%s)",
						start.Format("15:04:05.000"), i, got.V, floor, src))
					mu.Unlock()
				}
			}
		}()
	}
	time.Sleep(*duration)
	stop.Store(true)
	wg.Wait()

	fmt.Printf("writes by status: %s\n", summary(writes))
	total, hits := 0, 0
	rs := map[int]int{}
	for k, n := range reads {
		total += n
		if strings.HasSuffix(k, " hit") {
			hits += n
		}
		var code int
		fmt.Sscan(k, &code)
		rs[code] += n
	}
	fmt.Printf("reads by status: %s\n", summary(rs))
	fmt.Printf("reads by status and X-KV-Cache: %v\n", reads)
	fmt.Printf("reads %d, hits %d (%.1f%%), stale %d\n", total, hits, 100*float64(hits)/float64(max(total, 1)), len(stale))
	for i, s := range stale {
		if i == 10 {
			fmt.Printf("... %d more\n", len(stale)-10)
			break
		}
		fmt.Println("STALE", s)
	}
	if len(stale) > 0 {
		os.Exit(1)
	}
}

func summary(m map[int]int) string {
	codes := make([]int, 0, len(m))
	for c := range m {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	parts := make([]string, 0, len(codes))
	for _, c := range codes {
		parts = append(parts, fmt.Sprintf("%d×%d", c, m[c]))
	}
	return strings.Join(parts, " ")
}
