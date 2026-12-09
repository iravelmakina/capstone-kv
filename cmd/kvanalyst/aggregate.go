package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// aggregate (ADR-0043 point 2): counts, sums, averages, minimums, maximums, and the items
// or groups with the largest or smallest value, computed here in Go over items listed
// through kvmcp, reading every page. The model never adds numbers up itself.

var aggOps = []string{"count", "sum", "avg", "min", "max", "argmax", "argmin"}
var condOps = []string{"=", "!=", "<", "<=", ">", ">=", "contains"}

// Cond is one where condition on a top-level attribute.
type Cond struct {
	Attribute string `json:"attribute"`
	Op        string `json:"op"`
	Value     any    `json:"value"`
}

// AggInput is aggregate's arguments.
type AggInput struct {
	Table        string `json:"table"`
	PartitionKey string `json:"partitionKey,omitempty"`
	Where        []Cond `json:"where,omitempty"`
	Op           string `json:"op"`
	Attribute    string `json:"attribute,omitempty"`
	GroupBy      string `json:"groupBy,omitempty"`
}

// Skip is an item aggregate left out, and why.
type Skip struct {
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// AggResult is what aggregate found. Result holds a single figure; Groups one per group;
// Winners the item keys or groups that won argmax/argmin (all of them on a tie), with
// WinValue the value that won. Numbers are text with Decimals digits after the point.
type AggResult struct {
	AggInput
	Result   string            `json:"result,omitempty"`
	Groups   map[string]string `json:"groups,omitempty"`
	Winners  []string          `json:"winners,omitempty"`
	WinValue string            `json:"winValue,omitempty"`
	Decimals int               `json:"decimals"`
	Count    int               `json:"count"`    // items in the basis
	Complete bool              `json:"complete"` // every page read
	Skipped  []Skip            `json:"skipped,omitempty"`
	Basis    []Item            `json:"basis,omitempty"` // key and version of every item used (no values)
}

// forModel is the result without the basis, which can be 2,000 items long.
func (r *AggResult) forModel() map[string]any {
	m := map[string]any{"op": r.Op, "table": r.Table, "count": r.Count, "complete": r.Complete, "decimals": r.Decimals}
	for k, v := range map[string]any{"partitionKey": r.PartitionKey, "attribute": r.Attribute, "groupBy": r.GroupBy,
		"result": r.Result, "winValue": r.WinValue} {
		if v != "" {
			m[k] = v
		}
	}
	if len(r.Where) > 0 {
		m["where"] = r.Where
	}
	if r.Groups != nil {
		m["groups"] = r.Groups
	}
	if r.Winners != nil {
		m["winners"] = r.Winners
	}
	if n := len(r.Skipped); n > 0 {
		m["skipped"] = r.Skipped[:min(n, 20)]
		m["skippedTotal"] = n
	}
	return m
}

// aggregate reads every page of the table or partition through kvmcp and computes.
func (tb *Toolbox) aggregate(ctx context.Context, c *Call, t Table, in AggInput) (*AggResult, error) {
	if err := in.check(); err != nil {
		return nil, err
	}
	var items []Item
	complete, after := true, ""
	for {
		if tb.nItems >= maxItems {
			complete, tb.spent = false, true
			break
		}
		args := map[string]any{"table": t.Name, "limit": min(pageSize, maxItems-tb.nItems)}
		if in.PartitionKey != "" {
			args["partitionKey"] = in.PartitionKey
		}
		if after != "" {
			args["after"] = after
		}
		r, err := tb.page(ctx, args)
		c.RequestIDs = append(c.RequestIDs, r.RequestIDs...)
		if err != nil {
			return nil, err
		}
		for _, it := range r.Items {
			it.Table = t.Name
			items = append(items, it)
		}
		if r.Next == "" {
			break
		}
		after = r.Next
	}
	res := compute(in, items)
	res.Complete = complete
	c.items, c.Basis = res.Basis, res.Basis
	return res, nil
}

func (in AggInput) check() error {
	switch {
	case !slices.Contains(aggOps, in.Op):
		return fmt.Errorf("op must be one of %v", aggOps)
	case in.Op == "count" && in.Attribute != "":
		return errors.New("count takes no attribute")
	case (in.Op == "argmax" || in.Op == "argmin") && in.GroupBy != "" && in.Attribute != "":
		return errors.New("argmax/argmin take either an attribute (the item with the largest value) or groupBy (the group with the most items), not both")
	case (in.Op == "argmax" || in.Op == "argmin") && in.GroupBy == "" && in.Attribute == "":
		return errors.New("argmax/argmin need an attribute or groupBy")
	case in.Op != "count" && in.Op != "argmax" && in.Op != "argmin" && in.Attribute == "":
		return fmt.Errorf("%s needs an attribute", in.Op)
	}
	for _, w := range in.Where {
		if w.Attribute == "" || !slices.Contains(condOps, w.Op) {
			return fmt.Errorf("a where condition needs an attribute and an op among %v", condOps)
		}
	}
	return nil
}

// compute is aggregate's arithmetic over the items read (pure, so it is easy to test).
func compute(in AggInput, items []Item) *AggResult {
	res := &AggResult{AggInput: in}
	type acc struct {
		n        int
		sum      float64
		min, max float64
	}
	groups := map[string]*acc{}
	var order []string // groups in first-seen order
	var best float64
	decimals := 0
	for _, it := range items {
		obj, ok := attributes(it)
		if !ok {
			res.Skipped = append(res.Skipped, Skip{Key: it.key(), Reason: "value isn't a JSON object"})
			continue
		}
		if missing := unreadable(it, obj, in); missing != "" { // past the 16 KB cut: can't decide
			res.Skipped = append(res.Skipped, Skip{Key: it.key(), Reason: "value truncated at 16 KB before " + missing})
			continue
		}
		if !matches(in.Where, obj) {
			continue
		}
		g := ""
		if in.GroupBy != "" {
			raw, ok := obj[in.GroupBy]
			if !ok {
				res.Skipped = append(res.Skipped, Skip{Key: it.key(), Reason: "no " + in.GroupBy})
				continue
			}
			g = literal(raw)
		}
		var v float64
		if in.Attribute != "" {
			raw, ok := obj[in.Attribute]
			n, d, isNum := number(raw)
			if !ok || !isNum {
				res.Skipped = append(res.Skipped, Skip{Key: it.key(), Reason: in.Attribute + " missing or not a number"})
				continue
			}
			v, decimals = n, max(decimals, d)
		}
		res.Basis = append(res.Basis, Item{Table: it.Table, PartitionKey: it.PartitionKey, SortKey: it.SortKey, Version: it.Version})
		if in.Op == "argmax" || in.Op == "argmin" {
			if in.Attribute != "" { // the item(s) with the largest/smallest value
				better := len(res.Winners) == 0 || (in.Op == "argmax" && v > best) || (in.Op == "argmin" && v < best)
				switch {
				case better:
					best, res.Winners = v, []string{winnerName(in, it)}
				case v == best:
					res.Winners = append(res.Winners, winnerName(in, it))
				}
				continue
			}
		}
		a := groups[g]
		if a == nil {
			a = &acc{min: math.Inf(1), max: math.Inf(-1)}
			groups[g] = a
			order = append(order, g)
		}
		a.n++
		a.sum += v
		a.min, a.max = math.Min(a.min, v), math.Max(a.max, v)
	}
	res.Count = len(res.Basis)
	res.Decimals = decimals
	if in.Op == "avg" {
		res.Decimals = max(decimals, 2)
	}
	if in.Op == "count" || (in.GroupBy != "" && in.Attribute == "") {
		res.Decimals = 0
	}
	figure := func(a *acc) string {
		var x float64
		switch in.Op {
		case "count", "argmax", "argmin":
			x = float64(a.n)
		case "sum":
			x = a.sum
		case "avg":
			x = a.sum / float64(a.n)
		case "min":
			x = a.min
		case "max":
			x = a.max
		}
		return strconv.FormatFloat(x, 'f', res.Decimals, 64)
	}
	switch {
	case (in.Op == "argmax" || in.Op == "argmin") && in.Attribute != "":
		if len(res.Winners) > 0 {
			res.WinValue = strconv.FormatFloat(best, 'f', res.Decimals, 64)
		}
	case in.Op == "argmax" || in.Op == "argmin": // the group(s) with the most/fewest items
		for _, g := range order {
			n := float64(groups[g].n)
			better := len(res.Winners) == 0 || (in.Op == "argmax" && n > best) || (in.Op == "argmin" && n < best)
			switch {
			case better:
				best, res.Winners = n, []string{g}
			case n == best:
				res.Winners = append(res.Winners, g)
			}
		}
		if len(res.Winners) > 0 {
			res.WinValue = strconv.FormatFloat(best, 'f', 0, 64)
		}
	case in.GroupBy != "":
		res.Groups = map[string]string{}
		for _, g := range order {
			res.Groups[g] = figure(groups[g])
		}
	default:
		if a := groups[""]; a != nil {
			res.Result = figure(a)
		} else if in.Op == "count" || in.Op == "sum" {
			res.Result = strconv.FormatFloat(0, 'f', res.Decimals, 64) // nothing matched: 0
		}
	}
	return res
}

// attributes are an item's top-level attributes. For a value truncated at 16 KB (no longer
// valid JSON) they are those that come whole before the cut; ok is false when the value
// isn't a JSON object at all.
func attributes(it Item) (map[string]json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(it.Value), &obj); err == nil {
		return obj, obj != nil
	}
	if !it.Truncated {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(it.Value))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	obj = map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		k, isKey := t.(string)
		if err != nil || !isKey {
			break
		}
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			break // this attribute's value runs past the cut
		}
		// A number or literal at the very end may itself be cut ("amount":2 from 25): keep an
		// attribute only if something follows it.
		if strings.TrimLeft(it.Value[dec.InputOffset():], " \t\r\n") == "" {
			break
		}
		obj[k] = raw
	}
	return obj, true
}

// unreadable names an attribute aggregate needs that a truncated item doesn't show (it may
// sit past the cut); "" when every needed attribute is there, or the item isn't truncated.
func unreadable(it Item, obj map[string]json.RawMessage, in AggInput) string {
	if !it.Truncated {
		return ""
	}
	need := []string{in.Attribute, in.GroupBy}
	for _, w := range in.Where {
		need = append(need, w.Attribute)
	}
	for _, a := range need {
		if _, ok := obj[a]; a != "" && !ok {
			return a
		}
	}
	return ""
}

// winnerName names an argmax/argmin winner: within one partition by its sort key alone
// ("o-0007", as people and models say it), else by partition key and sort key
// ("c-02/o-0007"). Changed after the first evaluation (docs/bonus2/eval.txt).
func winnerName(in AggInput, it Item) string {
	if in.PartitionKey != "" && it.SortKey != "" {
		return it.SortKey
	}
	return it.PartitionKey + keySuffix(it.SortKey)
}

// matches reports whether an item passes every where condition. A missing attribute
// doesn't match (except !=).
func matches(where []Cond, obj map[string]json.RawMessage) bool {
	for _, w := range where {
		raw, ok := obj[w.Attribute]
		want, _ := json.Marshal(w.Value)
		if !ok {
			if w.Op == "!=" {
				continue
			}
			return false
		}
		if w.Op == "contains" {
			if !strings.Contains(literal(raw), literal(want)) {
				return false
			}
			continue
		}
		a, _, aNum := number(raw)
		b, _, bNum := number(want)
		if s, isStr := w.Value.(string); isStr && aNum { // "50" from the model still compares as 50
			if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				b, bNum = f, true
			}
		}
		var cmp int
		switch {
		case aNum && bNum:
			cmp = compareFloat(a, b)
		case w.Op == "=" || w.Op == "!=":
			cmp = map[bool]int{true: 0, false: 1}[literal(raw) == literal(want)]
		default:
			cmp = strings.Compare(literal(raw), literal(want))
		}
		ok = map[string]bool{"=": cmp == 0, "!=": cmp != 0, "<": cmp < 0, "<=": cmp <= 0, ">": cmp > 0, ">=": cmp >= 0}[w.Op]
		if !ok {
			return false
		}
	}
	return true
}

func compareFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// number parses a JSON number token and counts its decimals ("310.00" -> 310, 2).
func number(raw json.RawMessage) (float64, int, bool) {
	s := string(bytes.TrimSpace(raw))
	if s == "" || !(s[0] == '-' || (s[0] >= '0' && s[0] <= '9')) {
		return 0, 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, 0, false
	}
	return v, decimalsOf(s), true
}

func decimalsOf(s string) int {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		j := i + 1
		for j < len(s) && s[j] >= '0' && s[j] <= '9' {
			j++
		}
		return j - i - 1
	}
	return 0
}

// literal is a JSON value as plain text: a string unquoted, anything else as written.
func literal(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(bytes.TrimSpace(raw))
}
