package main

import (
	"fmt"
	"strings"
	"testing"
)

func items(values ...string) []Item {
	var out []Item
	for i, v := range values {
		out = append(out, Item{Table: "orders", PartitionKey: "c", SortKey: fmt.Sprintf("o%d", i+1), Version: fmt.Sprint(i + 1), Value: v})
	}
	return out
}

// Spec "Aggregates computed in code": table-driven.
func TestCompute(t *testing.T) {
	orders := items(
		`{"amount":100.00,"status":"shipped","city":"Kyiv"}`,
		`{"amount":20.50,"status":"cancelled","city":"Lviv"}`,
		`{"amount":310.00,"status":"shipped","city":"Kyiv"}`,
		`{"amount":5.25,"status":"shipped","city":"Odesa"}`,
		`{"status":"shipped","city":"Kyiv"}`, // no amount
	)
	shipped := []Cond{{Attribute: "status", Op: "=", Value: "shipped"}}
	for _, tc := range []struct {
		name string
		in   AggInput
		want string // result, groups, or winners:value
	}{
		{"count", AggInput{Op: "count"}, "5"},
		{"count shipped", AggInput{Op: "count", Where: shipped}, "4"},
		{"sum shipped", AggInput{Op: "sum", Attribute: "amount", Where: shipped}, "415.25"},
		{"avg", AggInput{Op: "avg", Attribute: "amount"}, "108.94"},
		{"min", AggInput{Op: "min", Attribute: "amount"}, "5.25"},
		{"max", AggInput{Op: "max", Attribute: "amount"}, "310.00"},
		{"amount > 50", AggInput{Op: "count", Where: []Cond{{Attribute: "amount", Op: ">", Value: 50}}}, "2"},
		{"amount > \"50\"", AggInput{Op: "count", Where: []Cond{{Attribute: "amount", Op: ">", Value: "50"}}}, "2"},
		{"status != cancelled", AggInput{Op: "count", Where: []Cond{{Attribute: "status", Op: "!=", Value: "cancelled"}}}, "4"},
		{"contains", AggInput{Op: "count", Where: []Cond{{Attribute: "city", Op: "contains", Value: "iv"}}}, "4"},
		{"nothing matches", AggInput{Op: "sum", Attribute: "amount", Where: []Cond{{Attribute: "status", Op: "=", Value: "lost"}}}, "0"},
		{"count by city", AggInput{Op: "count", GroupBy: "city"}, "map[Kyiv:3 Lviv:1 Odesa:1]"},
		{"sum by status", AggInput{Op: "sum", Attribute: "amount", GroupBy: "status"}, "map[cancelled:20.50 shipped:415.25]"},
		{"argmax amount", AggInput{Op: "argmax", Attribute: "amount"}, "[c/o3]:310.00"},
		{"argmin amount", AggInput{Op: "argmin", Attribute: "amount"}, "[c/o4]:5.25"},
		{"most customers by city", AggInput{Op: "argmax", GroupBy: "city"}, "[Kyiv]:3"},
	} {
		r := compute(tc.in, orders)
		got := r.Result
		switch {
		case r.Groups != nil:
			got = fmt.Sprint(r.Groups)
		case r.Winners != nil:
			got = fmt.Sprint(r.Winners) + ":" + r.WinValue
		}
		if got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// Spec "Largest with a tie": every winner is named.
func TestArgmaxTies(t *testing.T) {
	r := compute(AggInput{Op: "argmax", Attribute: "amount"}, items(`{"amount":310.00}`, `{"amount":5}`, `{"amount":310.00}`))
	if fmt.Sprint(r.Winners) != "[c/o1 c/o3]" || r.WinValue != "310.00" {
		t.Fatalf("winners %v at %s, want both o1 and o3 at 310.00", r.Winners, r.WinValue)
	}
	r = compute(AggInput{Op: "argmax", GroupBy: "city"}, items(`{"city":"Kyiv"}`, `{"city":"Lviv"}`))
	if len(r.Winners) != 2 {
		t.Fatalf("group tie: winners %v", r.Winners)
	}
}

// A truncated value: the attributes whole before the cut are read; one cut at the end, or
// past the cut, isn't.
func TestTruncatedAttributes(t *testing.T) {
	it := Item{Value: `{"city":"Lviv","amount":12.50,"notes":"xxxx`, Truncated: true}
	obj, ok := attributes(it)
	if !ok || literal(obj["city"]) != "Lviv" || string(obj["amount"]) != "12.50" || obj["notes"] != nil {
		t.Fatalf("attributes %v", obj)
	}
	if obj, _ := attributes(Item{Value: `{"city":"Lviv","amount":2`, Truncated: true}); obj["amount"] != nil {
		t.Fatal("a number at the cut was read")
	}
	if _, ok := attributes(Item{Value: `{"a":1`}); ok {
		t.Fatal("a broken value that wasn't truncated was read")
	}
	r := compute(AggInput{Op: "count", GroupBy: "city"}, []Item{it, {Value: `{"notes":"yy`, Truncated: true}})
	if r.Groups["Lviv"] != "1" || len(r.Skipped) != 1 || !strings.Contains(r.Skipped[0].Reason, "before city") {
		t.Fatalf("groups %v skipped %v", r.Groups, r.Skipped)
	}
}

// Skipped items (missing attribute, truncated value) are reported with the reason; the
// basis holds the items used, with versions.
func TestSkippedAndBasis(t *testing.T) {
	in := items(`{"amount":1.5}`, `{"other":1}`, `{"amount":"x"}`, `{"amount":2`)
	in[3].Truncated = true
	r := compute(AggInput{Op: "sum", Attribute: "amount"}, in)
	if r.Result != "1.5" || r.Count != 1 || len(r.Basis) != 1 || r.Basis[0].Version != "1" {
		t.Fatalf("sum %s over %d (basis %v)", r.Result, r.Count, r.Basis)
	}
	if len(r.Skipped) != 3 || !strings.Contains(r.Skipped[2].Reason, "truncated") {
		t.Fatalf("skipped %v", r.Skipped)
	}
	if r.Basis[0].Value != "" {
		t.Fatal("the basis must not carry values")
	}
}

func TestAggInputChecks(t *testing.T) {
	for _, in := range []AggInput{
		{Op: "median"}, {Op: "count", Attribute: "amount"}, {Op: "sum"},
		{Op: "argmax"}, {Op: "argmax", Attribute: "a", GroupBy: "b"},
		{Op: "count", Where: []Cond{{Attribute: "a", Op: "~"}}},
	} {
		if in.check() == nil {
			t.Errorf("%+v accepted", in)
		}
	}
}

// Within one partition, winners are named by sort key alone; across a table, by both keys.
func TestWinnerNames(t *testing.T) {
	in := []Item{{PartitionKey: "c-02", SortKey: "o-0007", Value: `{"amount":310.00}`}, {PartitionKey: "c-02", SortKey: "o-0001", Value: `{"amount":5}`}}
	if r := compute(AggInput{Op: "argmax", Attribute: "amount", PartitionKey: "c-02"}, in); fmt.Sprint(r.Winners) != "[o-0007]" {
		t.Errorf("in a partition: %v", r.Winners)
	}
	if r := compute(AggInput{Op: "argmax", Attribute: "amount"}, in); fmt.Sprint(r.Winners) != "[c-02/o-0007]" {
		t.Errorf("across the table: %v", r.Winners)
	}
}
