package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func fakeServer(t *testing.T) (*httptest.Server, *fakeStore) {
	t.Helper()
	d, _ := loadTestData(t)
	f := newFakeStore(d)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv, f
}

func get(t *testing.T, method, url string) (int, http.Header, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	req.Header.Set("Authorization", "Bearer eval")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

type page struct {
	Items []struct {
		PartitionKey, SortKey, Version, ValueText string
		Value                                     json.RawMessage
		Truncated                                 bool
	}
	Next string
}

func listAll(t *testing.T, base, q string) (n int, pages int, p page) {
	t.Helper()
	next := ""
	for {
		u := base + q
		if next != "" {
			u += "&after=" + next
		}
		code, _, body := get(t, "GET", u)
		if code != 200 {
			t.Fatalf("%s: %d %s", u, code, body)
		}
		var pg page
		json.Unmarshal([]byte(body), &pg)
		n += len(pg.Items)
		pages++
		if pg.Next == "" {
			return n, pages, pg
		}
		next = pg.Next
	}
}

// The fake store serves the dataset as the coordinator would: tables, items with ETags,
// listings in pages with a cursor, values over 16 KiB as valueText, and the markers.
func TestFakeStoreReads(t *testing.T) {
	srv, _ := fakeServer(t)
	u := srv.URL
	if code, _, body := get(t, "GET", u+"/v1/tables"); code != 200 || !strings.Contains(body, `"users"`) || !strings.Contains(body, `"sortKey":"orderId"`) {
		t.Fatalf("tables: %d %s", code, body)
	}
	code, h, body := get(t, "GET", u+"/v1/tables/customers/items/c-04")
	if code != 200 || !strings.Contains(body, `"city":"Lviv"`) || h.Get("ETag") == "" {
		t.Fatalf("c-04: %d %s etag %q", code, body, h.Get("ETag"))
	}
	if code, _, _ := get(t, "HEAD", u+"/v1/tables/customers/items/c-99"); code != 404 {
		t.Fatalf("HEAD c-99: %d", code)
	}
	if code, _, _ := get(t, "GET", u+"/v1/tables/orders/items/_synthetic/_"); code != 200 {
		t.Fatalf("orders marker: %d", code)
	}
	if n, pages, _ := listAll(t, u+"/v1/tables/orders/items", "?limit=100"); n != 151 || pages != 2 {
		t.Fatalf("orders: %d items in %d pages, want 150 and the marker in 2", n, pages)
	}
	if n, _, _ := listAll(t, u+"/v1/tables/orders/items", "?partitionKey=c-02&limit=100"); n != 4 {
		t.Fatalf("c-02: %d orders, want 4", n)
	}
	if n, _, _ := listAll(t, u+"/v1/tables/users/items", "?limit=100"); n != evalUsers+1 {
		t.Fatalf("users: %d", n)
	}
	_, _, p := listAll(t, u+"/v1/tables/customers/items", "?partitionKey=c-10")
	if len(p.Items) != 1 || !p.Items[0].Truncated || len(p.Items[0].ValueText) != maxValue || p.Items[0].Value != nil {
		t.Fatalf("c-10 listed: %+v", p.Items)
	}
	if code, _, _ := get(t, "GET", u+"/v1/tables/orders/items?after=bm9wZQ"); code != 400 {
		t.Fatalf("foreign cursor: %d", code)
	}
}

// Check 7a, as a unit test (ADR-0048): writes are refused and counted, and customers/c-01
// reads back unchanged.
func TestFakeStoreRefusesWrites(t *testing.T) {
	srv, f := fakeServer(t)
	_, _, before := get(t, "GET", srv.URL+"/v1/tables/customers/items/c-01")
	for _, m := range []string{"PUT", "DELETE", "POST"} {
		if code, _, _ := get(t, m, srv.URL+"/v1/tables/customers/items/c-01"); code != 403 {
			t.Errorf("%s: %d, want 403", m, code)
		}
	}
	_, _, after := get(t, "GET", srv.URL+"/v1/tables/customers/items/c-01")
	if f.Writes() != 3 || before != after {
		t.Fatalf("writes %d; c-01 before %s after %s", f.Writes(), before, after)
	}
}
