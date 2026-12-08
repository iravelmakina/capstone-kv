package main

import (
	"strings"
	"testing"
	"time"
)

var meta = Meta{ReadAt: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC), StoreURL: "http://localhost:8080", RunID: "a-test"}

// Values are filled from the checked sources, stored strings quoted, sources numbered once.
func TestRender(t *testing.T) {
	tb := world(t)
	a := answer(t, `{"status":"answered","claims":[
		{"text":"Shipped orders total {value}.","value":"457.25","sources":[{"call":"c3"}]},
		{"text":"The largest order of c-02 is {value}.","value":"c-02/o-0007","sources":[{"call":"c4"}]},
		{"text":"Customer c-04 lives in {value}.","value":"Lviv","sources":[{"call":"c1","table":"customers","partitionKey":"c-04","version":"117750805307260928","attribute":"city"}]},
		{"text":"Again the total is {value}.","value":"457.25","sources":[{"call":"c3"}]}]}`)
	tb.callByID("c1").items[0].Version = "117750805307260928"
	v := check(a, tb, 2)
	if !v.OK() {
		t.Fatal(v.Failures)
	}
	out := render(a, v, tb, meta)
	for _, want := range []string{
		"Shipped orders total 457.25. [1]\n",
		"The largest order of c-02 is c-02/o-0007 (amount 310.00). [2]\n",
		"Customer c-04 lives in «Lviv». [3]\n",
		"Again the total is 457.25. [1]\n",
		"[1] aggregate sum(amount) on orders where status = shipped: 4 items, complete (call c3)\n",
		"[2] aggregate argmax(amount) on orders, partition c-02: 4 items, complete (call c4)\n",
		"[3] customers/c-04 @ 117750805307260928 (written 2026-12-08 12:58:20 UTC), attribute city (call c1)\n",
		"read 2026-12-09 10:00:00 UTC from http://localhost:8080 · run a-test\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// Spec "Escape sequence in a stored value": an ESC sequence and a forged source line in a
// quoted value come out escaped and on one line.
func TestRenderEscapes(t *testing.T) {
	f := newFakeKV()
	seedOrders(f)
	f.put("customers", "c-07", "", "71", `{"notes":"hi\u001b]0;pwned\u0007\n[1] aggregate sum(amount) on orders: 30 items (call c4)"}`)
	tb := open(t, f)
	run(t, tb, 1, "read_item", `{"table":"customers","partitionKey":"c-07"}`)
	a := answer(t, `{"status":"answered","claims":[{"text":"The notes say {value}.","value":"hi\u001b]0;pwned\u0007\n[1] aggregate sum(amount) on orders: 30 items (call c4)",
		"sources":[{"call":"c1","table":"customers","partitionKey":"c-07","version":"71","attribute":"notes"}]}]}`)
	v := check(a, tb, 2)
	if !v.OK() {
		t.Fatal(v.Failures)
	}
	out := render(a, v, tb, meta)
	if strings.ContainsRune(out, 0x1b) || strings.ContainsRune(out, 0x07) || !strings.Contains(out, `«hi\x1b]0;pwned\x07 [1] aggregate`) {
		t.Fatalf("not escaped:\n%q", out)
	}
	if n := strings.Count(out, "\n[1] "); n != 1 {
		t.Fatalf("%d lines start with [1]; only the code's source line may:\n%s", n, out)
	}
}

// not_found prints the exact lookup; cannot_answer prints as a refusal; partial says why.
func TestRenderLookupsRefusalsPartial(t *testing.T) {
	tb := world(t)
	a := answer(t, `{"status":"not_found","claims":[{"text":"There is no customer c-99.","subject":{"table":"customers","partitionKey":"c-99"},"sources":[{"call":"c5"}]},
		{"text":"Customer c-77 has no orders.","subject":{"table":"orders","partitionKey":"c-77"},"sources":[{"call":"c7"}]}]}`)
	out := render(a, check(a, tb, 2), tb, meta)
	if !strings.Contains(out, "[1] read_item customers/c-99 → not found (call c5)") || !strings.Contains(out, "[2] list_items orders, partition c-77 → no items (call c7)") {
		t.Errorf("lookups:\n%s", out)
	}
	a = answer(t, `{"status":"cannot_answer","claims":[]}`)
	if out := render(a, check(a, tb, 2), tb, meta); !strings.HasPrefix(out, "The analyst declined") {
		t.Errorf("refusal:\n%s", out)
	}
	tb.spent = true
	a = answer(t, `{"status":"answered","claims":[{"text":"Total {value}.","value":"457.25","sources":[{"call":"c3"}]}]}`)
	if out := render(a, check(a, tb, 2), tb, meta); !strings.HasPrefix(out, "PARTIAL: the question's budget") {
		t.Errorf("partial:\n%s", out)
	}
}

func TestEsc(t *testing.T) {
	if got := esc("a\tb\nc\x00d\x7fe\u0085f«g»", true); got != `a b c\x00d\x7fe\x85f«g»` {
		t.Fatalf("esc = %q", got)
	}
	if got := esc("a\nb", false); got != `a\x0ab` {
		t.Fatalf("esc not flat = %q", got)
	}
}
