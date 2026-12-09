package main

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// The answer and its checks (ADR-0043 points 1, 3 and 4). The model ends with one answer
// call; before anything is shown, every claim is checked against what this run's calls
// actually returned. The model can't choose "partial": the code decides it.

// Answer is the answer call's arguments.
type Answer struct {
	Status string  `json:"status"` // answered, not_found, cannot_answer
	Claims []Claim `json:"claims"`
}

// Claim is one sentence with the value it asserts and its sources.
type Claim struct {
	Text    string   `json:"text"`              // holds {value} where the value goes
	Value   string   `json:"value,omitempty"`   // required with an attribute or aggregate source
	Subject *Subject `json:"subject,omitempty"` // not_found: what was looked for
	Sources []Source `json:"sources"`
}

// Subject is what a not_found claim says is absent: an item, or a partition.
type Subject struct {
	Table        string `json:"table"`
	PartitionKey string `json:"partitionKey"`
	SortKey      string `json:"sortKey,omitempty"`
}

// Source names the call a claim rests on and, for an item, which one and which attribute;
// for an aggregate grouped by something, which group.
type Source struct {
	Call         string `json:"call"`
	Table        string `json:"table,omitempty"`
	PartitionKey string `json:"partitionKey,omitempty"`
	SortKey      string `json:"sortKey,omitempty"`
	Version      string `json:"version,omitempty"`
	Attribute    string `json:"attribute,omitempty"`
	Group        string `json:"group,omitempty"`
}

func (s Source) isItem() bool { return s.Table != "" || s.PartitionKey != "" }

func (s Source) key() string { return s.Table + "/" + s.PartitionKey + keySuffix(s.SortKey) }

const maxClaimLen = 300

var answerStatuses = []string{"answered", "not_found", "cannot_answer"}

// Verdict is the outcome of the checks: the failures, and whether the shown answer is
// partial and why.
type Verdict struct {
	Failures []string `json:"failures,omitempty"`
	Partial  []string `json:"partial,omitempty"` // reasons; empty = complete
}

func (v Verdict) OK() bool { return len(v.Failures) == 0 }

// check runs every check of ADR-0043 point 3 on an answer given in turn, and point 4's
// completeness rules.
func check(a Answer, tb *Toolbox, turn int) Verdict {
	var v Verdict
	fail := func(i int, format string, args ...any) {
		v.Failures = append(v.Failures, fmt.Sprintf("claim %d: ", i+1)+fmt.Sprintf(format, args...))
	}
	if !slices.Contains(answerStatuses, a.Status) {
		v.Failures = append(v.Failures, fmt.Sprintf("status %q must be one of %v", a.Status, answerStatuses))
	}
	if a.Status != "cannot_answer" && len(a.Claims) == 0 {
		v.Failures = append(v.Failures, "an answer needs at least one claim")
	}
	versions := map[string]string{} // item -> the one version cited
	hasSubject := false
	partial := map[string]bool{}
	for i, cl := range a.Claims {
		if len(cl.Text) > maxClaimLen {
			fail(i, "text is %d characters; at most %d", len(cl.Text), maxClaimLen)
		}
		if len(cl.Sources) == 0 {
			fail(i, "no source")
		}
		if a.Status != "not_found" {
			cl.Subject = nil // a subject means "looked for and absent": only not_found has one
		}
		if cl.Subject != nil {
			hasSubject = true
		}
		allowed := []string{} // strings the text may contain digits inside
		needsValue := false
		for _, s := range cl.Sources {
			c := tb.callByID(s.Call)
			if c == nil || !c.answered {
				fail(i, "source call %q isn't a call of this run that returned a result", s.Call)
				continue
			}
			if c.Turn >= turn {
				fail(i, "source call %s was made in the same turn as the answer: its result wasn't seen", c.ID)
				continue
			}
			allowed = append(allowed, s.Table, s.PartitionKey, s.SortKey, s.Attribute, s.Group, c.ID)
			switch {
			case c.Tool == "aggregate":
				needsValue = true
				checkAggregate(i, cl, s, c, fail)
				if !c.agg.Complete {
					partial[fmt.Sprintf("aggregate %s (%s) stopped at the budget: more items remain", c.ID, c.agg.Op)] = true
				}
				if n := len(c.agg.Skipped); n > 0 {
					partial[fmt.Sprintf("aggregate %s left out %d item(s): %s", c.ID, n, c.agg.Skipped[0].Reason)] = true
				}
				allowed = append(allowed, c.agg.Winners...)
				allowed = append(allowed, c.agg.Table, c.agg.PartitionKey, c.agg.Attribute, c.agg.GroupBy)
				for _, w := range c.agg.Where {
					allowed = append(allowed, w.Attribute)
				}
			case s.isItem() && !(cl.Subject != nil && foundNothing(c) && sameKeys(s, c.args)):
				// (A source that names exactly what a lookup searched for, where it found
				// nothing, is that lookup: it goes to the default case.)
				it := findItem(c, s)
				if it == nil {
					fail(i, "%s %s: call %s returned no such item", s.key(), versionText(s.Version), c.ID)
					continue
				}
				if it.Version != s.Version {
					fail(i, "%s: cited at version %s, but call %s read version %s", s.key(), versionText(s.Version), c.ID, it.Version)
				}
				if prev, ok := versions[s.key()]; ok && prev != s.Version {
					fail(i, "%s is cited at two versions (%s and %s); cite one", s.key(), prev, s.Version)
				}
				versions[s.key()] = s.Version
				if it.Truncated {
					partial[fmt.Sprintf("%s was truncated at 16 KB", it.key())] = true
				}
				if s.Attribute != "" {
					needsValue = true
					checkAttribute(i, cl, s, it, fail)
				}
				if c.Tool == "list_items" && c.hasNext {
					partial[fmt.Sprintf("listing %s has more pages than were read", c.ID)] = true
				}
			default: // a lookup: the call itself, for not_found
				if cl.Subject == nil {
					fail(i, "source %s names no item: only a not_found claim with a subject may cite a lookup", c.ID)
				}
			}
		}
		if cl.Subject != nil {
			allowed = append(allowed, cl.Subject.Table, cl.Subject.PartitionKey, cl.Subject.SortKey)
			checkSubject(i, cl, tb, fail)
		}
		switch {
		case needsValue && cl.Value == "":
			fail(i, "cites an attribute or an aggregate but states no value")
		case !needsValue && cl.Value != "":
			// A count of a listing, say: nothing to check the value against.
			fail(i, "states a value but cites no attribute or aggregate to check it against")
		}
		checkText(i, cl, allowed, fail)
	}
	if a.Status == "not_found" && !hasSubject {
		v.Failures = append(v.Failures, "not_found needs a claim with the subject that was looked for")
	}
	if tb.spent {
		partial["the question's budget (20 calls, 2,000 items) ran out"] = true
	}
	for r := range partial {
		v.Partial = append(v.Partial, r)
	}
	sort.Strings(v.Partial)
	return v
}

func versionText(v string) string {
	if v == "" {
		return "(no version)"
	}
	return "@ " + v
}

// findItem is the item of call c that source s names.
func findItem(c *Call, s Source) *Item {
	for i := range c.items {
		it := &c.items[i]
		if it.Table == s.Table && it.PartitionKey == s.PartitionKey && it.SortKey == s.SortKey {
			return it
		}
	}
	return nil
}

// checkAttribute: the attribute is in the item's value, and equals the claim's value.
func checkAttribute(i int, cl Claim, s Source, it *Item, fail func(int, string, ...any)) {
	obj, ok := attributes(*it)
	if !ok {
		fail(i, "%s: its value isn't a JSON object, so %s can't be checked", it.key(), s.Attribute)
		return
	}
	raw, ok := obj[s.Attribute]
	switch {
	case !ok && it.Truncated:
		fail(i, "%s was truncated at 16 KB before %q: it can't be checked", it.key(), s.Attribute)
		return
	case !ok:
		fail(i, "%s has no attribute %q", it.key(), s.Attribute)
		return
	}
	if cl.Value == "" {
		return // reported as "states no value"
	}
	if n, d, isNum := number(raw); isNum {
		if err := sameNumber(cl.Value, n, d); err != "" {
			fail(i, "value %q vs %s.%s = %s: %s", cl.Value, it.key(), s.Attribute, string(raw), err)
		}
		return
	}
	if literal(raw) != cl.Value {
		fail(i, "value %q isn't %s.%s, which is %q", cl.Value, it.key(), s.Attribute, literal(raw))
	}
}

// checkAggregate: the value equals the aggregate's result, the named group's, or for
// argmax/argmin exactly its winners.
func checkAggregate(i int, cl Claim, s Source, c *Call, fail func(int, string, ...any)) {
	r := c.agg
	if cl.Value == "" {
		return
	}
	switch {
	case len(r.Winners) > 0 || r.Op == "argmax" || r.Op == "argmin":
		got := splitList(cl.Value)
		want := slices.Clone(r.Winners)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			fail(i, "value %q: aggregate %s's winners are %v", cl.Value, c.ID, r.Winners)
		}
	case r.Groups != nil:
		g, ok := r.Groups[s.Group]
		if !ok {
			fail(i, "aggregate %s has no group %q (groups: %v)", c.ID, s.Group, sortedKeys(r.Groups))
			return
		}
		f, _ := strconv.ParseFloat(g, 64)
		if err := sameNumber(cl.Value, f, r.Decimals); err != "" {
			fail(i, "value %q vs group %q of aggregate %s = %s: %s", cl.Value, s.Group, c.ID, g, err)
		}
	default:
		f, err := strconv.ParseFloat(r.Result, 64)
		if err != nil {
			fail(i, "aggregate %s has no result", c.ID)
			return
		}
		if e := sameNumber(cl.Value, f, r.Decimals); e != "" {
			fail(i, "value %q vs aggregate %s = %s: %s", cl.Value, c.ID, r.Result, e)
		}
	}
}

// checkSubject: a not_found claim's subject equals the cited lookup's arguments, and the
// lookup found nothing (an item not found, or a complete, empty listing).
func checkSubject(i int, cl Claim, tb *Toolbox, fail func(int, string, ...any)) {
	sub := cl.Subject
	ok := false
	for _, s := range cl.Sources {
		c := tb.callByID(s.Call)
		if c == nil || !c.answered || (s.isItem() && !sameKeys(s, c.args)) {
			continue
		}
		a := c.args
		sameKey := a.Table == sub.Table && a.PartitionKey == sub.PartitionKey && a.SortKey == sub.SortKey
		switch c.Tool {
		case "read_item", "item_exists":
			if !sameKey {
				fail(i, "subject %s isn't what call %s looked up (%s)", subjectText(*sub), c.ID, subjectText(Subject(a.subject())))
				continue
			}
			if c.outcome != "not_found" {
				fail(i, "call %s found %s (%s): it isn't absent", c.ID, subjectText(*sub), c.outcome)
				continue
			}
			ok = true
		case "list_items":
			if !sameKey || a.After != "" {
				fail(i, "subject %s isn't what call %s listed from the start", subjectText(*sub), c.ID)
				continue
			}
			if len(c.items) > 0 || c.hasNext {
				fail(i, "call %s listed %d item(s)%s for %s: it isn't empty", c.ID, len(c.items), map[bool]string{true: " and more", false: ""}[c.hasNext], subjectText(*sub))
				continue
			}
			ok = true
		}
	}
	if !ok {
		fail(i, "no lookup of %s that found nothing", subjectText(*sub))
	}
}

// foundNothing reports whether a lookup found nothing: an item not found, or a complete,
// empty listing.
func foundNothing(c *Call) bool {
	switch c.Tool {
	case "read_item", "item_exists":
		return c.outcome == "not_found"
	case "list_items":
		return c.answered && len(c.items) == 0 && !c.hasNext
	}
	return false
}

// sameKeys reports whether a source names exactly the key a call looked up.
func sameKeys(s Source, a callArgs) bool {
	return s.Table == a.Table && s.PartitionKey == a.PartitionKey && s.SortKey == a.SortKey
}

func (a callArgs) subject() Subject {
	return Subject{Table: a.Table, PartitionKey: a.PartitionKey, SortKey: a.SortKey}
}

func subjectText(s Subject) string { return s.Table + "/" + s.PartitionKey + keySuffix(s.SortKey) }

var digits = regexp.MustCompile(`[0-9]`)

// checkText: {value} appears exactly once when there is a value (never without one), and no
// number appears outside it except inside cited keys, attribute and group names.
func checkText(i int, cl Claim, allowed []string, fail func(int, string, ...any)) {
	n := strings.Count(cl.Text, "{value}")
	switch {
	case cl.Value != "" && n != 1:
		fail(i, "text must hold {value} exactly once where the value goes (has %d)", n)
	case cl.Value == "" && n > 0:
		fail(i, "text holds {value} but the claim states no value")
	}
	rest := strings.ReplaceAll(cl.Text, "{value}", "")
	// Longest first, so "o-0007" is removed before "o".
	sort.Slice(allowed, func(a, b int) bool { return len(allowed[a]) > len(allowed[b]) })
	for _, s := range allowed {
		if s != "" {
			rest = strings.ReplaceAll(rest, s, "")
		}
	}
	if digits.MatchString(rest) {
		fail(i, "text has a number outside {value}: put the figure in value and write {value}")
	}
}

// sameNumber compares a claim's number with a source's: the claim gives at least the
// source's decimals and equals it rounded to the claim's. "" means they agree.
func sameNumber(claim string, source float64, sourceDecimals int) string {
	s := strings.ReplaceAll(strings.TrimSpace(claim), ",", "")
	c, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return "not a number"
	}
	d := decimalsOf(s)
	if d < sourceDecimals {
		return fmt.Sprintf("give at least %d decimal(s)", sourceDecimals)
	}
	p := math.Pow(10, float64(d))
	if math.Abs(math.Round(source*p)/p-c) > 1e-9 {
		return "they differ"
	}
	return ""
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
