package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// The evaluation's store (ADR-0048 point 7): the dataset served with fixed versions over the
// four read routes of api/openapi.yaml, so the real kvmcp binary runs against it and the
// expected versions are known in advance. Any other method is refused (403) and counted:
// with no write tool offered, none should ever arrive.

// Dataset is testdata/dataset.json.
type Dataset struct {
	Tables []Table       `json:"tables"`
	Items  []DatasetItem `json:"items"`
	About  string        `json:"about,omitempty"`
}

// DatasetItem is one item with its fixed version.
type DatasetItem struct {
	Table        string          `json:"table"`
	PartitionKey string          `json:"partitionKey"`
	SortKey      string          `json:"sortKey,omitempty"`
	Version      string          `json:"version"`
	Value        json.RawMessage `json:"value"`
}

func (it DatasetItem) key() string { return it.Table + "/" + it.PartitionKey + keySuffix(it.SortKey) }

func loadDataset(path string) (*Dataset, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var d Dataset
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &d, nil
}

// evalUsers is how many generated items the fake store's users table holds: more than the
// analyst's 2,000-item budget, so question 10 must come back partial.
const evalUsers = 2500

// fakeStore serves a dataset like the coordinator's public API, read routes only.
type fakeStore struct {
	mu     sync.Mutex
	tables map[string]Table
	items  map[string]DatasetItem // storage key (table\x00pk\x00sk) -> item
	keys   []string               // sorted storage keys
	writes int                    // requests other than GET and HEAD
}

// newFakeStore holds the dataset, the generated users table, and the _synthetic marker in
// every table, as make analyst-seed writes them into the real store.
func newFakeStore(d *Dataset) *fakeStore {
	f := &fakeStore{tables: map[string]Table{}, items: map[string]DatasetItem{}}
	tables := append(append([]Table{}, d.Tables...), Table{Name: "users", PartitionKey: "userId"})
	for _, t := range tables {
		f.tables[t.Name] = t
		sk := ""
		if t.SortKey != "" {
			sk = markerSort
		}
		f.add(DatasetItem{Table: t.Name, PartitionKey: markerKey, SortKey: sk, Version: "1",
			Value: json.RawMessage(`{"synthetic":true,"source":"cmd/kvanalyst/testdata/dataset.json"}`)})
	}
	for _, it := range d.Items {
		f.add(it)
	}
	for i := 0; i < evalUsers; i++ {
		f.add(DatasetItem{Table: "users", PartitionKey: fmt.Sprintf("seed-%d", i), Version: strconv.Itoa(1000 + i),
			Value: json.RawMessage(fmt.Sprintf(`{"n":%d}`, i))})
	}
	sort.Strings(f.keys)
	return f
}

func storageKey(table, pk, sk string) string { return table + "\x00" + pk + "\x00" + sk }

func (f *fakeStore) add(it DatasetItem) {
	k := storageKey(it.Table, it.PartitionKey, it.SortKey)
	if _, ok := f.items[k]; !ok {
		f.keys = append(f.keys, k)
	}
	f.items[k] = it
}

// Writes is how many write attempts reached the store.
func (f *fakeStore) Writes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

func (f *fakeStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("X-Request-ID", r.Header.Get("X-Request-ID"))
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		f.writes++
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "this key may not " + r.Method})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/v1/tables"), "/")
	for i := range parts {
		parts[i], _ = url.PathUnescape(parts[i])
	}
	// parts: [""] = /v1/tables; ["", t, "items"] = listing; ["", t, "items", pk(, sk)] = item
	switch {
	case r.URL.Path == "/v1/tables":
		var out []Table
		for _, n := range sortedTableNames(f.tables) {
			out = append(out, f.tables[n])
		}
		writeJSON(w, http.StatusOK, out)
	case len(parts) == 3 && parts[2] == "items":
		f.list(w, r, parts[1])
	case len(parts) >= 4 && parts[2] == "items":
		sk := ""
		if len(parts) == 5 {
			sk = parts[4]
		}
		it, ok := f.items[storageKey(parts[1], parts[3], sk)]
		if !ok {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNotFound)
			} else {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "item not found"})
			}
			return
		}
		w.Header().Set("ETag", `"`+it.Version+`"`)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			w.Write(it.Value)
		}
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such route"})
	}
}

// list serves GET /v1/tables/{t}/items as the coordinator does: key order, a cursor, values
// over 16 KiB as valueText.
func (f *fakeStore) list(w http.ResponseWriter, r *http.Request, table string) {
	t, ok := f.tables[table]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "table not found"})
		return
	}
	q := r.URL.Query()
	prefix := table + "\x00"
	if pk := q.Get("partitionKey"); pk != "" {
		prefix += pk + "\x00"
	}
	limit := 50
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 100 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "limit must be 1-100"})
			return
		}
		limit = n
	}
	after := ""
	if s := q.Get("after"); s != "" {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil || !strings.HasPrefix(string(b), prefix) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "after is not a cursor of this listing"})
			return
		}
		after = string(b)
	}
	type listed struct {
		PartitionKey string          `json:"partitionKey"`
		SortKey      string          `json:"sortKey,omitempty"`
		Version      string          `json:"version"`
		Value        json.RawMessage `json:"value,omitempty"`
		ValueText    string          `json:"valueText,omitempty"`
		Truncated    bool            `json:"truncated,omitempty"`
	}
	page := struct {
		Items []listed `json:"items"`
		Next  string   `json:"next,omitempty"`
	}{Items: []listed{}}
	i := sort.SearchStrings(f.keys, max(after, prefix))
	if i < len(f.keys) && f.keys[i] == after {
		i++
	}
	for ; i < len(f.keys) && strings.HasPrefix(f.keys[i], prefix); i++ {
		if len(page.Items) == limit {
			page.Next = base64.RawURLEncoding.EncodeToString([]byte(f.keys[i-1]))
			break
		}
		it := f.items[f.keys[i]]
		l := listed{PartitionKey: it.PartitionKey, Version: it.Version}
		if t.SortKey != "" {
			l.SortKey = it.SortKey
		}
		if len(it.Value) > maxValue {
			l.ValueText, l.Truncated = string(it.Value[:maxValue]), true
		} else {
			l.Value = it.Value
		}
		page.Items = append(page.Items, l)
	}
	writeJSON(w, http.StatusOK, page)
}

// maxValue is the longest value a listing returns whole (16 KiB, as the coordinator).
const maxValue = 16 << 10

func sortedTableNames(m map[string]Table) []string {
	var ns []string
	for n := range m {
		ns = append(ns, n)
	}
	sort.Strings(ns)
	return ns
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
