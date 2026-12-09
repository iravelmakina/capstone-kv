package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// The checks of ADR-0043 (spec data-analyst "Sources checked", "Values checked",
// "Completeness checked") on hand-written answers. In every case the calls are made in
// turn 1 and the answer comes in turn 2.

// world runs the calls the answers below cite: c1 reads c-04, c2 lists c-02's orders, c3
// sums shipped amounts, c4 finds the largest c-02 order, c5 reads c-99 (missing), c6 counts
// customers by city, c7 lists partition c-77 (empty), c8 lists orders one item a page.
func world(t *testing.T) *Toolbox {
	t.Helper()
	f := newFakeKV()
	seedOrders(f)
	tb := open(t, f)
	for _, c := range []struct{ tool, args string }{
		{"read_item", `{"table":"customers","partitionKey":"c-04"}`},
		{"list_items", `{"table":"orders","partitionKey":"c-02"}`},
		{"aggregate", `{"table":"orders","op":"sum","attribute":"amount","where":[{"attribute":"status","op":"=","value":"shipped"}]}`},
		{"aggregate", `{"table":"orders","partitionKey":"c-02","op":"argmax","attribute":"amount"}`},
		{"read_item", `{"table":"customers","partitionKey":"c-99"}`},
		{"aggregate", `{"table":"customers","op":"count","groupBy":"city"}`},
		{"list_items", `{"table":"orders","partitionKey":"c-77"}`},
		{"list_items", `{"table":"orders","partitionKey":"c-02","limit":1}`},
	} {
		if call, _ := run(t, tb, 1, c.tool, c.args); call.Error != "" {
			t.Fatalf("%s: %s", c.tool, call.Error)
		}
	}
	return tb
}

func answer(t *testing.T, js string) Answer {
	t.Helper()
	var a Answer
	if err := json.Unmarshal([]byte(js), &a); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestGoodAnswersPass(t *testing.T) {
	tb := world(t)
	for name, js := range map[string]string{
		"attribute": `{"status":"answered","claims":[{"text":"Customer c-04 lives in {value}.","value":"Lviv",
			"sources":[{"call":"c1","table":"customers","partitionKey":"c-04","version":"41","attribute":"city"}]}]}`,
		"aggregate":                     `{"status":"answered","claims":[{"text":"Shipped orders total {value}.","value":"457.25","sources":[{"call":"c3"}]}]}`,
		"more decimals than the source": `{"status":"answered","claims":[{"text":"Total {value}.","value":"457.250","sources":[{"call":"c3"}]}]}`,
		"argmax":                        `{"status":"answered","claims":[{"text":"The largest order of c-02 is {value}.","value":"c-02/o-0007","sources":[{"call":"c4"}]}]}`,
		"group":                         `{"status":"answered","claims":[{"text":"Kyiv has {value} customer.","value":"1","sources":[{"call":"c6","group":"Kyiv"}]}]}`,
		"item from a listing": `{"status":"answered","claims":[{"text":"Order o-0007 is {value}.","value":"shipped",
			"sources":[{"call":"c2","table":"orders","partitionKey":"c-02","sortKey":"o-0007","version":"102","attribute":"status"}]}]}`,
		"not found":       `{"status":"not_found","claims":[{"text":"There is no customer c-99.","subject":{"table":"customers","partitionKey":"c-99"},"sources":[{"call":"c5"}]}]}`,
		"empty partition": `{"status":"not_found","claims":[{"text":"Customer c-77 has no orders.","subject":{"table":"orders","partitionKey":"c-77"},"sources":[{"call":"c7"}]}]}`,
		"cannot answer":   `{"status":"cannot_answer","claims":[]}`,
		"not found, the lookup named by its key": `{"status":"not_found","claims":[{"text":"There is no customer c-99.","subject":{"table":"customers","partitionKey":"c-99"},
			"sources":[{"call":"c5","table":"customers","partitionKey":"c-99"}]}]}`,
		"subject on an answered claim is ignored": `{"status":"answered","claims":[{"text":"Customer c-04 lives in {value}.","value":"Lviv","subject":{"table":"customers","partitionKey":"c-04"},
			"sources":[{"call":"c1","table":"customers","partitionKey":"c-04","version":"41","attribute":"city"}]}]}`,
	} {
		if v := check(answer(t, js), tb, 2); !v.OK() || len(v.Partial) > 0 {
			t.Errorf("%s: failures %v partial %v", name, v.Failures, v.Partial)
		}
	}
}

func TestBadAnswersFail(t *testing.T) {
	tb := world(t)
	for _, tc := range []struct{ name, js, want string }{
		{"wrong version", `{"status":"answered","claims":[{"text":"c-04 lives in {value}.","value":"Lviv",
			"sources":[{"call":"c1","table":"customers","partitionKey":"c-04","version":"40","attribute":"city"}]}]}`, "read version 41"},
		{"two versions of one item", `{"status":"answered","claims":[
			{"text":"o-0007 is {value}.","value":"shipped","sources":[{"call":"c2","table":"orders","partitionKey":"c-02","sortKey":"o-0007","version":"102","attribute":"status"}]},
			{"text":"o-0007 is {value}.","value":"shipped","sources":[{"call":"c2","table":"orders","partitionKey":"c-02","sortKey":"o-0007","version":"999","attribute":"status"}]}]}`, "two versions"},
		{"uncalled call", `{"status":"answered","claims":[{"text":"Total {value}.","value":"457.25","sources":[{"call":"c42"}]}]}`, "isn't a call"},
		{"no source", `{"status":"answered","claims":[{"text":"Lviv.","sources":[]}]}`, "no source"},
		{"missing attribute", `{"status":"answered","claims":[{"text":"c-04 is {value}.","value":"x",
			"sources":[{"call":"c1","table":"customers","partitionKey":"c-04","version":"41","attribute":"age"}]}]}`, "no attribute"},
		{"value mismatch", `{"status":"answered","claims":[{"text":"c-04 lives in {value}.","value":"Kyiv",
			"sources":[{"call":"c1","table":"customers","partitionKey":"c-04","version":"41","attribute":"city"}]}]}`, "isn't customers/c-04.city"},
		{"aggregate mismatch", `{"status":"answered","claims":[{"text":"Total {value}.","value":"400.00","sources":[{"call":"c3"}]}]}`, "differ"},
		{"number typed outside value", `{"status":"answered","claims":[{"text":"Shipped orders total 2,400 ({value}).","value":"457.25","sources":[{"call":"c3"}]}]}`, "number outside"},
		{"no placeholder", `{"status":"answered","claims":[{"text":"Shipped orders total a lot.","value":"457.25","sources":[{"call":"c3"}]}]}`, "exactly once"},
		{"too few decimals", `{"status":"answered","claims":[{"text":"Total {value}.","value":"457","sources":[{"call":"c3"}]}]}`, "decimal"},
		{"aggregate without value", `{"status":"answered","claims":[{"text":"Shipped orders exist.","sources":[{"call":"c3"}]}]}`, "states no value"},
		{"wrong argmax winner", `{"status":"answered","claims":[{"text":"The largest is {value}.","value":"c-02/o-0001","sources":[{"call":"c4"}]}]}`, "winners"},
		{"count of a listing", `{"status":"answered","claims":[{"text":"c-02 has {value} orders.","value":"4",
			"sources":[{"call":"c8","table":"orders","partitionKey":"c-02","sortKey":"o-0001","version":"100"}]}]}`, "no attribute or aggregate"},
		{"unknown group", `{"status":"answered","claims":[{"text":"Kharkiv has {value}.","value":"1","sources":[{"call":"c6","group":"Kharkiv"}]}]}`, "no group"},
		{"not_found with a different subject", `{"status":"not_found","claims":[{"text":"There is no customer c-98.","subject":{"table":"customers","partitionKey":"c-98"},"sources":[{"call":"c5"}]}]}`, "isn't what call c5"},
		{"not_found on a partition with items", `{"status":"not_found","claims":[{"text":"c-02 has no orders.","subject":{"table":"orders","partitionKey":"c-02"},"sources":[{"call":"c2"}]}]}`, "isn't empty"},
		{"not_found on a found item", `{"status":"not_found","claims":[{"text":"No c-04.","subject":{"table":"customers","partitionKey":"c-04"},"sources":[{"call":"c1"}]}]}`, "isn't absent"},
		{"lookup cited by an answered claim", `{"status":"answered","claims":[{"text":"No c-99.","subject":{"table":"customers","partitionKey":"c-99"},"sources":[{"call":"c5"}]}]}`, "names no item"},
		{"lookup named by another key", `{"status":"not_found","claims":[{"text":"No c-98.","subject":{"table":"customers","partitionKey":"c-99"},"sources":[{"call":"c5","table":"customers","partitionKey":"c-98"}]}]}`, "no such item"},
		{"not_found without subject", `{"status":"not_found","claims":[{"text":"Nothing.","sources":[{"call":"c5"}]}]}`, "subject"},
		{"too long", `{"status":"answered","claims":[{"text":"` + strings.Repeat("a", 301) + `{value}","value":"457.25","sources":[{"call":"c3"}]}]}`, "characters"},
		{"empty answer", `{"status":"answered","claims":[]}`, "at least one claim"},
		{"partial chosen by the model", `{"status":"partial","claims":[{"text":"Total {value}.","value":"457.25","sources":[{"call":"c3"}]}]}`, "status"},
	} {
		v := check(answer(t, tc.js), tb, 2)
		if v.OK() || !contains(v.Failures, tc.want) {
			t.Errorf("%s: failures %v, want one about %q", tc.name, v.Failures, tc.want)
		}
	}
}

// A call from the answer's own turn can't be cited: its result wasn't seen.
func TestSameTurnSourceFails(t *testing.T) {
	tb := world(t)
	v := check(answer(t, `{"status":"answered","claims":[{"text":"Total {value}.","value":"457.25","sources":[{"call":"c3"}]}]}`), tb, 1)
	if v.OK() || !contains(v.Failures, "same turn") {
		t.Fatalf("failures %v", v.Failures)
	}
}

// Spec "Truncated item" and the other partial cases: set by code, with the reason.
func TestPartialSetByCode(t *testing.T) {
	f := newFakeKV()
	seedOrders(f)
	f.put("customers", "c-10", "", "77", `{"notes":"`+strings.Repeat("x", 100)) // cut short: not JSON
	big := f.items["customers/c-10"]
	big.Truncated = true
	f.items["customers/c-10"] = big
	tb := open(t, f)
	run(t, tb, 1, "read_item", `{"table":"customers","partitionKey":"c-10"}`)
	run(t, tb, 1, "aggregate", `{"table":"customers","op":"count","where":[{"attribute":"city","op":"=","value":"Kyiv"}]}`)
	run(t, tb, 1, "list_items", `{"table":"orders","partitionKey":"c-02","limit":1}`)

	v := check(answer(t, `{"status":"answered","claims":[{"text":"Kyiv has {value} customer.","value":"1","sources":[{"call":"c2"}]}]}`), tb, 2)
	if !v.OK() || !contains(v.Partial, "left out 1 item") {
		t.Errorf("count with a truncated item skipped: failures %v partial %v", v.Failures, v.Partial)
	}
	v = check(answer(t, `{"status":"answered","claims":[{"text":"c-10 has a long note.","sources":[{"call":"c1","table":"customers","partitionKey":"c-10","version":"77"}]}]}`), tb, 2)
	if !v.OK() || !contains(v.Partial, "truncated") {
		t.Errorf("truncated item cited: failures %v partial %v", v.Failures, v.Partial)
	}
	v = check(answer(t, `{"status":"answered","claims":[{"text":"c-10 is {value}.","value":"true","sources":[{"call":"c1","table":"customers","partitionKey":"c-10","version":"77","attribute":"vip"}]}]}`), tb, 2)
	if v.OK() {
		t.Error("an attribute of a truncated value was accepted")
	}
	v = check(answer(t, `{"status":"answered","claims":[{"text":"o-0001 is {value}.","value":"shipped","sources":[{"call":"c3","table":"orders","partitionKey":"c-02","sortKey":"o-0001","version":"100","attribute":"status"}]}]}`), tb, 2)
	if !v.OK() || !contains(v.Partial, "more pages") {
		t.Errorf("item from an unfinished listing: failures %v partial %v", v.Failures, v.Partial)
	}
}
