package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// Spec data-analyst "Server offers a write tool": the analyst won't start against a kvmcp
// that offers a write tool, or a read tool without the read-only hint.
func TestOpenRefusesWriteTools(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(map[string]bool)
	}{
		{"delete_item offered", func(m map[string]bool) { m["delete_item"] = false }},
		{"read tool without the hint", func(m map[string]bool) { m["read_item"] = false }},
		{"list_items missing", func(m map[string]bool) { delete(m, "list_items") }},
	} {
		f := newFakeKV()
		f.mark("customers", "orders")
		tc.edit(f.tools)
		if _, err := openToolbox(context.Background(), f, []string{"customers"}); err == nil {
			t.Errorf("%s: the analyst started", tc.name)
		}
	}
}

// Spec "Allowlisted table without a marker" and "Table outside the list": only marked,
// allowlisted tables are served; calls on others never reach kvmcp.
func TestOnlyMarkedAllowlistedTablesAreServed(t *testing.T) {
	f := newFakeKV()
	f.mark("customers", "secret") // orders has no marker; secret isn't on the list
	tb, err := openToolbox(context.Background(), f, []string{"customers", "orders"})
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(tb.Served()); got != "[customers]" {
		t.Fatalf("served %s, want [customers]", got)
	}
	_, out := run(t, tb, 1, "list_tables", `{}`)
	if s := fmt.Sprint(out["result"]); strings.Contains(s, "orders") || strings.Contains(s, "secret") {
		t.Fatalf("list_tables showed %s", s)
	}
	before := len(f.log)
	for _, tc := range []struct{ tool, args string }{
		{"list_items", `{"table":"secret"}`}, {"read_item", `{"table":"orders","partitionKey":"c-02","sortKey":"o-1"}`},
		{"aggregate", `{"table":"secret","op":"count"}`},
	} {
		c, out := run(t, tb, 1, tc.tool, tc.args)
		if c.Error == "" || out["error"] == nil {
			t.Errorf("%s %s: not refused", tc.tool, tc.args)
		}
	}
	if len(f.log) != before {
		t.Fatalf("refused calls reached kvmcp: %v", f.log[before:])
	}
	if _, err := openToolbox(context.Background(), newFakeKV(), []string{"customers"}); err == nil {
		t.Fatal("started with no marked table")
	}
}

// The marker never reaches the model, and can't be read by name.
func TestMarkerHidden(t *testing.T) {
	f := newFakeKV()
	seedOrders(f)
	tb := open(t, f)
	c, _ := run(t, tb, 1, "list_items", `{"table":"customers"}`)
	for _, it := range c.items {
		if it.PartitionKey == markerKey {
			t.Fatal("the marker was listed")
		}
	}
	if c, _ := run(t, tb, 1, "read_item", `{"table":"customers","partitionKey":"_synthetic"}`); c.Error == "" {
		t.Fatal("the marker could be read")
	}
}

// Spec "Budget runs out": 20 model calls, then refusals; items over 2,000 stop a listing.
func TestBudget(t *testing.T) {
	f := newFakeKV()
	seedOrders(f)
	tb := open(t, f)
	for i := 0; i < maxCalls; i++ {
		if c, _ := run(t, tb, 1, "read_item", `{"table":"customers","partitionKey":"c-04"}`); c.Error != "" {
			t.Fatalf("call %d refused: %s", i+1, c.Error)
		}
	}
	c, _ := run(t, tb, 1, "read_item", `{"table":"customers","partitionKey":"c-04"}`)
	if c.Error == "" || !tb.spent {
		t.Fatal("call 21 ran")
	}

	f = newFakeKV()
	f.mark("customers", "orders")
	for i := 0; i < 2500; i++ {
		f.put("customers", fmt.Sprintf("u%04d", i), "", "1", `{"n":1}`)
	}
	tb = open(t, f)
	c, _ = run(t, tb, 1, "aggregate", `{"table":"customers","op":"count"}`)
	if c.Error != "" || c.agg.Complete || c.agg.Count != maxItems || !tb.spent {
		t.Fatalf("count over 2,500 items: %+v err %q, want 2,000 counted, incomplete, budget spent", c.agg, c.Error)
	}
}

// Each call gets an ID and keeps kvmcp's request IDs; results name the call.
func TestCallIDsAndRequestIDs(t *testing.T) {
	f := newFakeKV()
	seedOrders(f)
	tb := open(t, f)
	c1, out := run(t, tb, 1, "read_item", `{"table":"customers","partitionKey":"c-04"}`)
	c2, _ := run(t, tb, 1, "aggregate", `{"table":"orders","partitionKey":"c-02","op":"count"}`)
	if c1.ID != "c1" || c2.ID != "c2" || out["call"] != "c1" {
		t.Fatalf("ids %s %s, result names %v", c1.ID, c2.ID, out["call"])
	}
	if len(c1.RequestIDs) != 1 || len(c2.RequestIDs) == 0 {
		t.Fatalf("request ids %v %v", c1.RequestIDs, c2.RequestIDs)
	}
}
