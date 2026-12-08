package main

import (
	"context"
	"net/http/httptest"
	"os"
	"testing"
)

// The real kvmcp binary in read-only mode against the fake store: the evaluation's path,
// without the model. Runs only when KVMCP_BIN names a kvmcp binary, e.g.
//
//	(cd ../kvmcp && go build -o /tmp/kvmcp .) && KVMCP_BIN=/tmp/kvmcp go test -run TestRealKVMCP .
func TestRealKVMCP(t *testing.T) {
	bin := os.Getenv("KVMCP_BIN")
	if bin == "" {
		t.Skip("KVMCP_BIN not set")
	}
	d, _ := loadTestData(t)
	fake := newFakeStore(d)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	ctx := context.Background()
	st, err := startKVMCP(ctx, bin, srv.URL, "eval")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tb, err := openToolbox(ctx, st, []string{"customers", "orders", "users"})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(tb.Served()); got != 3 {
		t.Fatalf("served %v", tb.Served())
	}
	c, _ := run(t, tb, 1, "read_item", `{"table":"customers","partitionKey":"c-04"}`)
	if c.Error != "" || len(c.items) != 1 || c.items[0].Version == "" || len(c.RequestIDs) != 1 {
		t.Fatalf("read_item: %+v", c)
	}
	c, _ = run(t, tb, 1, "aggregate", `{"table":"orders","op":"sum","attribute":"amount"}`)
	if c.Error != "" || c.agg.Result != "23356.83" || c.agg.Count != 150 || !c.agg.Complete {
		t.Fatalf("sum of all orders: %+v err %q", c.agg, c.Error)
	}
	c, _ = run(t, tb, 1, "aggregate", `{"table":"customers","op":"argmax","groupBy":"city"}`)
	if c.Error != "" || len(c.agg.Winners) != 1 || c.agg.Winners[0] != "Kyiv" || len(c.agg.Skipped) != 0 {
		t.Fatalf("most customers: %+v", c.agg)
	}
	c, _ = run(t, tb, 1, "read_item", `{"table":"customers","partitionKey":"c-10"}`)
	if !c.items[0].Truncated {
		t.Fatal("c-10 not truncated")
	}
	if fake.Writes() != 0 {
		t.Fatalf("%d writes", fake.Writes())
	}
}
