package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// seed creates the tables (users too), writes every item exactly as the file has it, and
// the markers, with the given key.
func TestSeed(t *testing.T) {
	d, _ := loadTestData(t)
	var mu sync.Mutex
	puts := map[string]string{}
	var posts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer ops-key" {
			w.WriteHeader(401)
			return
		}
		b, _ := io.ReadAll(r.Body)
		switch r.Method {
		case "POST":
			posts = append(posts, string(b))
			w.WriteHeader(201)
		case "PUT":
			puts[r.URL.EscapedPath()] = string(b)
			w.WriteHeader(200)
		}
	}))
	defer srv.Close()
	if err := seed(context.Background(), srv.URL, "ops-key", d, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(posts) != 3 || !strings.Contains(posts[2], `"users"`) {
		t.Fatalf("tables created: %v", posts)
	}
	if len(puts) != len(d.Items)+3 {
		t.Fatalf("%d puts, want %d items and 3 markers", len(puts), len(d.Items)+3)
	}
	if v := puts["/v1/tables/orders/items/c-02/o-0007"]; !strings.Contains(v, `"amount":310.00,`) {
		t.Fatalf("o-0007 sent as %s: amounts must keep two decimals", v)
	}
	for _, m := range []string{"/v1/tables/customers/items/_synthetic", "/v1/tables/orders/items/_synthetic/_", "/v1/tables/users/items/_synthetic"} {
		if !strings.Contains(puts[m], `"synthetic":true`) {
			t.Errorf("marker %s: %q", m, puts[m])
		}
	}
	if err := seed(context.Background(), srv.URL, "wrong", d, io.Discard); err == nil {
		t.Fatal("a refused key went unnoticed")
	}
}
