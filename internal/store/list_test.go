package store

import (
	"strings"
	"testing"
)

// List (ADR-0042): live entries with a prefix, after a key, sorted, paged; no tombstones.
func TestListPrefixAfterLimit(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	for _, k := range []string{"t\x00b\x00", "t\x00a\x00", "t\x00c\x00", "u\x00a\x00", "t\x00d\x00"} {
		write(t, s, 1, OpPut, k, "v")
	}
	write(t, s, 1, OpDelete, "t\x00c\x00", "") // a tombstone is never listed

	got, more := s.List("t\x00", "", 2)
	if keys(got) != "a,b" || !more {
		t.Fatalf("first page = %s more=%v, want a,b more=true", keys(got), more)
	}
	got, more = s.List("t\x00", got[len(got)-1].Key, 2)
	if keys(got) != "d" || more {
		t.Fatalf("second page = %s more=%v, want d more=false", keys(got), more)
	}
	if got[0].Stamp == 0 || string(got[0].Value) != "v" {
		t.Fatalf("entry %+v: want its value and stamp", got[0])
	}
	if got, _ := s.List("u\x00", "", 10); keys(got) != "a" {
		t.Fatalf("other prefix = %s, want a", keys(got))
	}
}

// keys names the listed entries by their second field ("t\x00a\x00" -> "a").
func keys(cs []Copy) string {
	var out []string
	for _, c := range cs {
		out = append(out, strings.Split(c.Key, "\x00")[1])
	}
	return strings.Join(out, ",")
}
