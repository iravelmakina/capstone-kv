// Package auth checks API keys on the public API (ADR-0027). Keys are stored only as
// SHA-256 hashes, with a name and scopes, in a JSON file that the coordinator reloads when
// it changes, so a key is added or revoked without a restart:
//
//	[{"name": "ops", "sha256": "<hex>", "scopes": ["read", "write", "delete", "admin"]},
//	 {"name": "tenant-a", "sha256": "<hex>", "scopes": ["read", "write"], "quota": {"rate": 100, "burst": 50}}, ...]
//
// A key with a quota is limited by the coordinator (Bonus 1, ADR-0046); one without is not.
// The file comes from a Secrets Manager secret in AWS and from `make keys` locally; key
// values themselves are never in the repository or in a log line.
package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/iravelmakina/capstone-kv/internal/quota"
)

// Scopes, one per kind of operation.
const (
	Read   = "read"   // GET and HEAD on items; list and describe tables
	Write  = "write"  // PUT on items
	Delete = "delete" // DELETE on items
	Admin  = "admin"  // create tables; M5 admin actions (migrations, leader transfer)
	// Status reads the cluster state on the admin API and nothing else: no item, no admin
	// action (M5, ADR-0034: the ops agent's key). An admin key may read it too.
	Status = "status"
)

// Key is one API key as stored: its name, the hash of its value, what it may do, and its
// quota (nil: not limited). Keys with the same name share one quota (ADR-0046).
type Key struct {
	Name   string       `json:"name"`
	SHA256 string       `json:"sha256"`
	Scopes []string     `json:"scopes"`
	Quota  *quota.Limit `json:"quota,omitempty"`
}

// The largest quota the keys file accepts (spec api-throttling).
const (
	maxQuotaRate  = 100_000 // requests per second
	maxQuotaBurst = 100_000
)

// Allows reports whether the key has the scope. Admin includes Status: whoever may change
// the cluster may also look at it.
func (k Key) Allows(scope string) bool {
	return slices.Contains(k.Scopes, scope) || (scope == Status && slices.Contains(k.Scopes, Admin))
}

// Hash returns the hex SHA-256 of a key value, the form the keys file holds.
func Hash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// Keyring is the set of valid keys, reloaded from its file.
type Keyring struct {
	path    string
	mu      sync.RWMutex
	byHash  map[string]Key
	modTime time.Time
	size    int64
}

// Load reads the keys file. A configured file that is missing or invalid is an error: the
// coordinator then refuses to start rather than serve without keys.
func Load(path string) (*Keyring, error) {
	k := &Keyring{path: path}
	if err := k.reload(); err != nil {
		return nil, err
	}
	return k, nil
}

func (k *Keyring) reload() error {
	info, err := os.Stat(k.path)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(k.path)
	if err != nil {
		return err
	}
	var keys []Key
	if err := json.Unmarshal(raw, &keys); err != nil {
		return fmt.Errorf("%s: %w", k.path, err)
	}
	byHash := make(map[string]Key, len(keys))
	quotas := make(map[string]*quota.Limit, len(keys)) // name → the quota of its first key
	for _, key := range keys {
		h := strings.ToLower(key.SHA256)
		if len(h) != 64 || key.Name == "" {
			return fmt.Errorf("%s: every key needs a name and a 64-character sha256", k.path)
		}
		if q := key.Quota; q != nil && !(q.Rate > 0 && q.Rate <= maxQuotaRate && q.Burst >= 1 && q.Burst <= maxQuotaBurst) {
			return fmt.Errorf("%s: key %q: a quota needs a rate above 0 and at most %d, and a burst from 1 to %d",
				k.path, key.Name, maxQuotaRate, maxQuotaBurst)
		}
		if first, seen := quotas[key.Name]; !seen {
			quotas[key.Name] = key.Quota
		} else if !sameQuota(first, key.Quota) {
			return fmt.Errorf("%s: the keys named %q carry different quotas; they must carry the same one or none", k.path, key.Name)
		}
		byHash[h] = key
	}
	k.mu.Lock()
	k.byHash, k.modTime, k.size = byHash, info.ModTime(), info.Size()
	k.mu.Unlock()
	return nil
}

// sameQuota reports whether two keys of one name are limited the same way: both without a
// quota, or both with equal ones (ADR-0052, decision 3).
func sameQuota(a, b *quota.Limit) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Watch reloads the file whenever its time or size changes, checking every interval,
// until ctx ends. A file that becomes invalid is reported and the previous keys stay.
func (k *Keyring) Watch(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			info, err := os.Stat(k.path)
			if err != nil {
				slog.Error("api keys file unreadable; keeping the loaded keys", "path", k.path, "error", err)
				continue
			}
			k.mu.RLock()
			same := info.ModTime().Equal(k.modTime) && info.Size() == k.size
			k.mu.RUnlock()
			if same {
				continue
			}
			if err := k.reload(); err != nil {
				slog.Error("api keys file invalid; keeping the loaded keys", "error", err)
				continue
			}
			k.mu.RLock()
			n := len(k.byHash)
			k.mu.RUnlock()
			slog.Info("api keys reloaded", "keys", n)
		}
	}
}

// Check returns the key whose value is token.
func (k *Keyring) Check(token string) (Key, bool) {
	if token == "" {
		return Key{}, false
	}
	h := Hash(token)
	k.mu.RLock()
	defer k.mu.RUnlock()
	key, ok := k.byHash[h]
	return key, ok
}

// Limits returns the quota of every key name that has one, for the limiter's sweep: a
// name missing here has left the keys file or lost its quota.
func (k *Keyring) Limits() map[string]quota.Limit {
	k.mu.RLock()
	defer k.mu.RUnlock()
	out := map[string]quota.Limit{}
	for _, key := range k.byHash {
		if key.Quota != nil {
			out[key.Name] = *key.Quota
		}
	}
	return out
}

// Bearer returns the token from an "Authorization: Bearer <token>" header value.
func Bearer(header string) string {
	const prefix = "Bearer "
	if len(header) > len(prefix) && strings.EqualFold(header[:len(prefix)], prefix) {
		return strings.TrimSpace(header[len(prefix):])
	}
	return ""
}
