package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Rendering (ADR-0043 point 6, ADR-0044 point 7): plain text, built by code. Each claim's
// {value} is filled from the checked source, not from the model's words; stored strings
// are quoted and attributed; every control character from the model or the store is
// printed escaped, so no text can move the cursor, retitle the terminal or forge a source
// line; the source lines and the footer are written by code, after the claims.

// Meta is what the footer says.
type Meta struct {
	ReadAt   time.Time
	StoreURL string
	RunID    string
}

// render is the shown answer, which passed check (v).
func render(a Answer, v Verdict, tb *Toolbox, m Meta) string {
	var b strings.Builder
	if len(v.Partial) > 0 {
		b.WriteString("PARTIAL: " + esc(strings.Join(v.Partial, "; "), true) + "\n\n")
	}
	if a.Status == "cannot_answer" {
		b.WriteString("The analyst declined: the question isn't answered by the data in the store.\n")
	}
	var lines []string // source lines, numbered in order of first citation
	num := map[string]int{}
	for _, cl := range a.Claims {
		text := esc(cl.Text, true)
		if cl.Value != "" {
			text = strings.Replace(text, "{value}", filled(cl, tb), 1)
		}
		var refs []string
		for _, s := range cl.Sources {
			line := sourceLine(s, cl, tb)
			n, ok := num[line]
			if !ok {
				lines = append(lines, line)
				n = len(lines)
				num[line] = n
			}
			refs = append(refs, fmt.Sprintf("[%d]", n))
		}
		b.WriteString(text + " " + strings.Join(refs, "") + "\n")
	}
	b.WriteString("\n")
	for i, l := range lines {
		fmt.Fprintf(&b, "[%d] %s\n", i+1, l)
	}
	fmt.Fprintf(&b, "read %s UTC from %s · run %s\n", m.ReadAt.UTC().Format(time.DateTime), esc(m.StoreURL, true), m.RunID)
	return b.String()
}

// withheld is what the reader sees when the answer failed its checks twice.
func withheld(failures int, runID string) string {
	return fmt.Sprintf("No verified answer: the answer failed %d check(s) after one retry, so it isn't shown (run record %s).\n", failures, runID)
}

// filled is the claim's value as the checked source has it: a number at the claim's
// decimals, argmax/argmin winners with the value that won, a stored string quoted.
func filled(cl Claim, tb *Toolbox) string {
	for _, s := range cl.Sources {
		c := tb.callByID(s.Call)
		if c == nil {
			continue
		}
		switch {
		case c.agg != nil && len(c.agg.Winners) > 0:
			r := c.agg
			what := r.Attribute + " " + r.WinValue
			if r.Attribute == "" {
				what = r.WinValue + " items"
			}
			return esc(strings.Join(r.Winners, ", "), true) + " (" + esc(what, true) + ")"
		case c.agg != nil:
			src := c.agg.Result
			if s.Group != "" {
				src = c.agg.Groups[s.Group]
			}
			return atDecimals(src, cl.Value)
		case s.Attribute != "":
			if it := findItem(c, s); it != nil {
				var obj map[string]json.RawMessage
				if json.Unmarshal([]byte(it.Value), &obj) == nil {
					raw := obj[s.Attribute]
					if _, _, isNum := number(raw); isNum {
						return atDecimals(string(raw), cl.Value)
					}
					return "«" + esc(literal(raw), true) + "»"
				}
			}
		}
	}
	return esc(cl.Value, true) // not reached for a checked claim
}

// atDecimals formats the source's number with as many decimals as the claim gave.
func atDecimals(source, claim string) string {
	f, err := strconv.ParseFloat(source, 64)
	if err != nil {
		return esc(source, true)
	}
	return strconv.FormatFloat(f, 'f', decimalsOf(strings.ReplaceAll(claim, ",", "")), 64)
}

// sourceLine describes one source; the same line for the same source, so it is numbered once.
func sourceLine(s Source, cl Claim, tb *Toolbox) string {
	c := tb.callByID(s.Call)
	if c == nil {
		return esc("call "+s.Call, true)
	}
	switch {
	case c.agg != nil:
		r := c.agg
		var b strings.Builder
		fmt.Fprintf(&b, "aggregate %s(%s) on %s", r.Op, r.Attribute, r.Table)
		if r.PartitionKey != "" {
			b.WriteString(", partition " + r.PartitionKey)
		}
		for i, w := range r.Where {
			val, _ := json.Marshal(w.Value)
			b.WriteString(map[bool]string{true: " where ", false: " and "}[i == 0] + w.Attribute + " " + w.Op + " " + literal(val))
		}
		if r.GroupBy != "" {
			b.WriteString(" grouped by " + r.GroupBy)
		}
		if s.Group != "" {
			b.WriteString(", group " + s.Group)
		}
		fmt.Fprintf(&b, ": %d items, %s", r.Count, map[bool]string{true: "complete", false: "incomplete"}[r.Complete])
		if n := len(r.Skipped); n > 0 {
			fmt.Fprintf(&b, ", %d skipped", n)
		}
		fmt.Fprintf(&b, " (call %s)", c.ID)
		return esc(b.String(), true)
	case s.isItem():
		line := s.key() + " @ " + s.Version
		if at, ok := writtenAt(s.Version); ok {
			line += " (written " + at.Format(time.DateTime) + " UTC)"
		}
		if s.Attribute != "" {
			line += ", attribute " + s.Attribute
		}
		return esc(line+" (call "+c.ID+")", true)
	default: // a lookup, for not_found
		a := c.args
		what := subjectText(a.subject())
		found := "not found"
		if c.Tool == "list_items" {
			what = a.Table + ", partition " + a.PartitionKey
			found = "no items"
		}
		return esc(c.Tool+" "+what+" → "+found+" (call "+c.ID+")", true)
	}
}

// writtenAt decodes a version (an HLC stamp, ADR-0028: milliseconds << 16 | counter).
func writtenAt(version string) (time.Time, bool) {
	v, err := strconv.ParseUint(version, 10, 64)
	if err != nil || v>>16 == 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(v >> 16)).UTC(), true
}

// esc prints control characters (C0, DEL, C1) as \xNN; with flat, newlines and tabs become
// spaces first, so a claim stays on its line.
func esc(s string, flat bool) string {
	var b strings.Builder
	for _, r := range s {
		if flat && (r == '\n' || r == '\r' || r == '\t') {
			b.WriteByte(' ')
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			fmt.Fprintf(&b, `\x%02x`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
