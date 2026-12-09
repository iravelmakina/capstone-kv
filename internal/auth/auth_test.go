package auth

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iravelmakina/capstone-kv/internal/quota"
)

func writeKeys(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckAndScopes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	writeKeys(t, path, `[{"name":"mcp","sha256":"`+Hash("secret-1")+`","scopes":["read","write"]}]`)
	k, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	key, ok := k.Check("secret-1")
	if !ok || key.Name != "mcp" {
		t.Fatalf("valid key: %+v, %v", key, ok)
	}
	if !key.Allows(Read) || !key.Allows(Write) || key.Allows(Delete) || key.Allows(Admin) {
		t.Fatalf("scopes wrong: %v", key.Scopes)
	}
	if _, ok := k.Check("secret-2"); ok {
		t.Fatal("unknown key accepted")
	}
	if _, ok := k.Check(""); ok {
		t.Fatal("empty key accepted")
	}
}

func TestBearer(t *testing.T) {
	for in, want := range map[string]string{
		"Bearer abc": "abc", "bearer abc": "abc", "Bearer  abc ": "abc",
		"Basic abc": "", "Bearer": "", "": "",
	} {
		if got := Bearer(in); got != want {
			t.Errorf("Bearer(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMissingOrInvalidFileRefused(t *testing.T) {
	dir := t.TempDir()
	if _, err := Load(filepath.Join(dir, "none.json")); err == nil {
		t.Fatal("missing file accepted")
	}
	bad := filepath.Join(dir, "bad.json")
	writeKeys(t, bad, `[{"name":"x","sha256":"short","scopes":["read"]}]`)
	if _, err := Load(bad); err == nil {
		t.Fatal("bad hash accepted")
	}
}

// Spec "Key rotated without a restart": a key removed from the file stops working within
// the watch interval; the others keep working; an invalid file keeps the old keys.
func TestWatchReloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	two := `[{"name":"a","sha256":"` + Hash("ka") + `","scopes":["read"]},{"name":"b","sha256":"` + Hash("kb") + `","scopes":["read"]}]`
	writeKeys(t, path, two)
	k, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go k.Watch(ctx, 10*time.Millisecond)

	writeKeys(t, path, `[{"name":"b","sha256":"`+Hash("kb")+`","scopes":["read"]}]`)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := k.Check("ka"); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("removed key still accepted")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := k.Check("kb"); !ok {
		t.Fatal("remaining key rejected")
	}
	writeKeys(t, path, `not json at all`)
	time.Sleep(100 * time.Millisecond)
	if _, ok := k.Check("kb"); !ok {
		t.Fatal("an invalid file dropped the loaded keys")
	}
}

// keyJSON is one key of a keys file, with quota as raw JSON ("" for none).
func keyJSON(name, value, quota string) string {
	s := `{"name":"` + name + `","sha256":"` + Hash(value) + `","scopes":["read","write"]`
	if quota != "" {
		s += `,"quota":` + quota
	}
	return s + "}"
}

// Spec "Quota per API key in the keys file": the bounds, and the shapes a quota may not
// take. Each file is checked at Load.
func TestQuotaValidation(t *testing.T) {
	for _, c := range []struct {
		name  string
		quota string
		ok    bool
	}{
		{"smallest", `{"rate":0.01,"burst":1}`, true},
		{"largest", `{"rate":100000,"burst":100000}`, true},
		{"null is no quota", `null`, true},
		{"rate 0", `{"rate":0,"burst":10}`, false},
		{"rate negative", `{"rate":-1,"burst":10}`, false},
		{"rate above 100,000", `{"rate":100000.5,"burst":10}`, false},
		{"burst 0", `{"rate":100,"burst":0}`, false},
		{"burst above 100,000", `{"rate":100,"burst":100001}`, false},
		{"burst not an integer", `{"rate":100,"burst":1.5}`, false},
		{"burst missing", `{"rate":100}`, false},
		{"rate missing", `{"burst":10}`, false},
		{"empty", `{}`, false},
		{"rate a string", `{"rate":"100","burst":10}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "keys.json")
			writeKeys(t, path, `[`+keyJSON("tenant-a", "ka", c.quota)+`]`)
			_, err := Load(path)
			if c.ok && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !c.ok && err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// A file without quotas loads as before: every key unlimited. A key's quota comes back
// from Check.
func TestQuotaOnTheKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	writeKeys(t, path, `[`+keyJSON("ops", "ko", "")+`,`+keyJSON("tenant-b", "kb", `{"rate":400,"burst":100}`)+`]`)
	k, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if key, _ := k.Check("ko"); key.Quota != nil {
		t.Fatalf("ops: quota %+v, want none", *key.Quota)
	}
	if key, _ := k.Check("kb"); key.Quota == nil || *key.Quota != (quota.Limit{Rate: 400, Burst: 100}) {
		t.Fatalf("tenant-b: quota %v, want 400/s, burst 100", key.Quota)
	}
}

// Spec scenario "Same name, different quotas" and ADR-0052, decision 3: keys with one name
// carry the same quota or none.
func TestSameNameSameQuota(t *testing.T) {
	q100 := `{"rate":100,"burst":50}`
	for _, c := range []struct {
		name   string
		q1, q2 string
		ok     bool
	}{
		{"both without", "", "", true},
		{"both the same", q100, `{"burst":50,"rate":100.0}`, true},
		{"one without", q100, "", false},
		{"the other without", "", q100, false},
		{"different rate", q100, `{"rate":200,"burst":50}`, false},
		{"different burst", q100, `{"rate":100,"burst":51}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "keys.json")
			writeKeys(t, path, `[`+keyJSON("tenant-a", "old", c.q1)+`,`+keyJSON("tenant-b", "kb", "")+`,`+keyJSON("tenant-a", "new", c.q2)+`]`)
			_, err := Load(path)
			if c.ok && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !c.ok && err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// Spec scenarios "Invalid quota at start" and "Invalid quota at reload": the file that
// Load refuses is ignored at reload, and the keys and quotas loaded before stay. A valid
// change of quota is taken.
func TestInvalidQuotaAtReloadKeepsTheOldKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	writeKeys(t, path, `[`+keyJSON("tenant-a", "ka", `{"rate":100,"burst":50}`)+`]`)
	k, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`[` + keyJSON("tenant-a", "ka", `{"rate":0,"burst":10}`) + `]`,
		`[` + keyJSON("tenant-a", "ka", `{"rate":100,"burst":0}`) + `]`,
		`[` + keyJSON("tenant-a", "ka", `{"rate":100,"burst":50}`) + `,` + keyJSON("tenant-a", "kn", "") + `]`,
	} {
		writeKeys(t, path, bad)
		if _, err := Load(path); err == nil {
			t.Fatalf("Load accepted %s", bad)
		}
		if err := k.reload(); err == nil {
			t.Fatalf("reload accepted %s", bad)
		}
		key, ok := k.Check("ka")
		if !ok || key.Quota == nil || *key.Quota != (quota.Limit{Rate: 100, Burst: 50}) {
			t.Fatalf("after %s: key %+v, %v; want tenant-a at 100/s, burst 50", bad, key, ok)
		}
		if _, ok := k.Check("kn"); ok {
			t.Fatal("a key from the refused file was accepted")
		}
	}
	writeKeys(t, path, `[`+keyJSON("tenant-a", "ka", `{"rate":200,"burst":50}`)+`]`)
	if err := k.reload(); err != nil {
		t.Fatal(err)
	}
	if key, _ := k.Check("ka"); key.Quota == nil || key.Quota.Rate != 200 {
		t.Fatalf("quota after a valid change: %v, want rate 200", key.Quota)
	}
}

// Limits gives each limited name once, and leaves out names without a quota.
func TestLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	q := `{"rate":100,"burst":50}`
	writeKeys(t, path, `[`+keyJSON("ops", "ko", "")+`,`+keyJSON("tenant-a", "old", q)+`,`+keyJSON("tenant-a", "new", q)+`]`)
	k, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	got := k.Limits()
	if len(got) != 1 || got["tenant-a"] != (quota.Limit{Rate: 100, Burst: 50}) {
		t.Fatalf("Limits() = %v, want only tenant-a at 100/s, burst 50", got)
	}
}
