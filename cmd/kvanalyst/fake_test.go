package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// fakeKV stands in for kvmcp --read-only over a store: tables, items with versions,
// listings in key order with a cursor, and a call log.
type fakeKV struct {
	tools  map[string]bool
	tables []Table
	items  map[string]Item // table/pk[/sk] -> item
	log    []string        // tool calls received
}

func newFakeKV() *fakeKV {
	return &fakeKV{
		tools:  map[string]bool{"list_tables": true, "read_item": true, "item_exists": true, "list_items": true},
		tables: []Table{{Name: "customers", PartitionKey: "customerId"}, {Name: "orders", PartitionKey: "customerId", SortKey: "orderId"}, {Name: "secret", PartitionKey: "id"}},
		items:  map[string]Item{},
	}
}

// put stores an item with a version; mark() adds the synthetic-data markers.
func (f *fakeKV) put(table, pk, sk, version, value string) {
	it := Item{Table: table, PartitionKey: pk, SortKey: sk, Version: version, Value: value}
	f.items[it.key()] = it
}

func (f *fakeKV) mark(tables ...string) {
	for _, t := range tables {
		sk := ""
		if t == "orders" {
			sk = markerSort
		}
		f.put(t, markerKey, sk, "1", `{"synthetic":true,"source":"test"}`)
	}
}

func (f *fakeKV) Tools(context.Context) (map[string]bool, error) { return f.tools, nil }

func (f *fakeKV) Call(_ context.Context, tool string, args map[string]any) (json.RawMessage, error) {
	f.log = append(f.log, tool)
	str := func(k string) string { s, _ := args[k].(string); return s }
	var out any
	switch tool {
	case "list_tables":
		out = map[string]any{"outcome": "found", "tables": f.tables, "requestIds": []string{"r-tables"}}
	case "read_item", "item_exists":
		k := str("table") + "/" + str("partitionKey") + keySuffix(str("sortKey"))
		it, ok := f.items[k]
		switch {
		case !ok:
			out = map[string]any{"outcome": "not_found", "requestIds": []string{"r-" + k}}
		case tool == "item_exists":
			out = map[string]any{"outcome": "exists", "version": it.Version, "requestIds": []string{"r-" + k}}
		default:
			out = map[string]any{"outcome": "found", "version": it.Version, "value": it.Value, "truncated": it.Truncated,
				"storedData": true, "requestIds": []string{"r-" + k}}
		}
	case "list_items":
		prefix := str("table") + "/"
		if pk := str("partitionKey"); pk != "" {
			prefix += pk + "/"
		}
		var keys []string
		for k, it := range f.items {
			if it.Table == str("table") && (str("partitionKey") == "" || it.PartitionKey == str("partitionKey")) && k > str("after") {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		limit := 50
		if l, ok := args["limit"].(int); ok {
			limit = l
		}
		next := ""
		if len(keys) > limit {
			keys, next = keys[:limit], keys[limit-1]
		}
		items := []Item{}
		for _, k := range keys {
			it := f.items[k]
			it.Table = ""
			items = append(items, it)
		}
		out = map[string]any{"outcome": "found", "items": items, "next": next, "requestIds": []string{fmt.Sprintf("r-list-%d", len(f.log))}}
	default:
		return nil, fmt.Errorf("fake kvmcp has no tool %s", tool)
	}
	return json.Marshal(out)
}

// open builds a toolbox over f serving customers and orders (marked).
func open(t *testing.T, f *fakeKV) *Toolbox {
	t.Helper()
	tb, err := openToolbox(context.Background(), f, []string{"customers", "orders"})
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

// run makes one model call in a turn and returns the call.
func run(t *testing.T, tb *Toolbox, turn int, tool, args string) (*Call, map[string]any) {
	t.Helper()
	return tb.Run(context.Background(), turn, tool, json.RawMessage(args))
}

// orders seeds a small orders table: c-02 has 4 orders, the largest o-0007 at 310.00.
func seedOrders(f *fakeKV) {
	f.mark("customers", "orders")
	f.put("customers", "c-04", "", "41", `{"name":"Olena","city":"Lviv"}`)
	f.put("customers", "c-05", "", "51", `{"name":"Taras","city":"Kyiv"}`)
	for i, o := range []struct{ pk, sk, amount, status string }{
		{"c-02", "o-0001", "100.00", "shipped"}, {"c-02", "o-0002", "20.50", "cancelled"},
		{"c-02", "o-0007", "310.00", "shipped"}, {"c-02", "o-0009", "5.25", "shipped"},
		{"c-05", "o-0003", "42.00", "shipped"},
	} {
		f.put("orders", o.pk, o.sk, fmt.Sprint(100+i), `{"amount":`+o.amount+`,"status":"`+o.status+`"}`)
	}
}

func contains(s []string, sub string) bool {
	for _, x := range s {
		if strings.Contains(x, sub) {
			return true
		}
	}
	return false
}
