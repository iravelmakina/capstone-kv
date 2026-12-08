package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// seed writes the demo data into a store (make analyst-seed, ADR-0048 point 4): the tables
// and items of the dataset, the users table if it's missing (make local-seed fills it), and
// the _synthetic marker in each. Values are sent exactly as the file has them (amounts keep
// their two decimals). It runs on the host with a key that may create tables and write (the
// ops key), never in the analyst's container, whose key may only read.
func seed(ctx context.Context, storeURL, key string, d *Dataset, out io.Writer) error {
	base := strings.TrimRight(storeURL, "/")
	client := &http.Client{Timeout: 10 * time.Second}
	do := func(method, path string, body []byte) (int, string, error) {
		req, _ := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, string(b), nil
	}
	tables := append(append([]Table{}, d.Tables...), Table{Name: "users", PartitionKey: "userId"})
	for _, t := range tables {
		body, _ := json.Marshal(t)
		code, msg, err := do(http.MethodPost, "/v1/tables", body)
		if err != nil {
			return err
		}
		if code != http.StatusCreated && code != http.StatusConflict { // 409: it exists
			return fmt.Errorf("create table %s: %d %s", t.Name, code, msg)
		}
	}
	items := append([]DatasetItem{}, d.Items...)
	for _, t := range tables {
		sk := ""
		if t.SortKey != "" {
			sk = markerSort
		}
		items = append(items, DatasetItem{Table: t.Name, PartitionKey: markerKey, SortKey: sk,
			Value: json.RawMessage(`{"synthetic":true,"source":"cmd/kvanalyst/testdata/dataset.json (make analyst-seed)"}`)})
	}
	for _, it := range items {
		path := "/v1/tables/" + url.PathEscape(it.Table) + "/items/" + url.PathEscape(it.PartitionKey)
		if it.SortKey != "" {
			path += "/" + url.PathEscape(it.SortKey)
		}
		code, msg, err := do(http.MethodPut, path, it.Value)
		if err != nil {
			return err
		}
		if code != http.StatusOK {
			return fmt.Errorf("put %s: %d %s", it.key(), code, msg)
		}
	}
	fmt.Fprintf(out, "seeded %d items into %v and the %s markers into %d tables at %s\n", len(d.Items), d.Tables, markerKey, len(tables), base)
	return nil
}
