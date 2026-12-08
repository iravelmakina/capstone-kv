package coordinator

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/iravelmakina/capstone-kv/internal/httpx"
	"github.com/iravelmakina/capstone-kv/internal/ring"
	"github.com/iravelmakina/capstone-kv/internal/shard"
	"github.com/iravelmakina/capstone-kv/internal/store"
)

// Item listing (ADR-0042, spec kv-api "Item listing"):
//
//	GET /v1/tables/{table}/items?partitionKey=&after=&limit=
//
// With partitionKey (a Query) one replica set holds every item of the partition. Without
// it (a Scan) every set holding data is asked. During a migration a moved key sits on two
// sets, so an entry is kept only if a read of its key would be routed to the set that
// returned it, and a page is built under one routing: if the routing changed while the
// sets were asked, the page is built again. Items come from each leader's committed state,
// fenced by the epoch the coordinator believes it leads.

const (
	defaultListLimit = 50
	maxListLimit     = 100
	maxListBytes     = 1 << 20  // a page stops early once its values pass 1 MiB
	maxListedValue   = 16 << 10 // a longer value is sent truncated, as text, with a flag
	listAttempts     = 3        // pages built under a changing routing, then 503
	listRounds       = 50       // fetch rounds within one attempt when ownership filters out a whole round
)

// ListedItem is one item of a listing page.
type ListedItem struct {
	PartitionKey string          `json:"partitionKey"`
	SortKey      string          `json:"sortKey,omitempty"`
	Version      string          `json:"version"`             // the HLC stamp, as a read's ETag
	Value        json.RawMessage `json:"value,omitempty"`     // the item, when it is at most 16 KiB
	ValueText    string          `json:"valueText,omitempty"` // else its first 16 KiB, as text
	Truncated    bool            `json:"truncated,omitempty"`
}

// ListPage is the answer: items in key byte order, and a cursor when more remain.
type ListPage struct {
	Items []ListedItem `json:"items"`
	Next  string       `json:"next,omitempty"`
}

// listSet is one set a page asks: its leader and the epoch it should be leading.
type listSet struct {
	id, addr string
	epoch    uint64
}

// routingTokenLocked names the routing now: the ring's sets and, during a migration, its
// ID, phase and the sources that have cut over. Two equal tokens mean no key changed owner
// in between (a migration only moves forward). Callers hold m.mu.
func (m *Membership) routingTokenLocked() string {
	var b strings.Builder
	b.WriteString(strings.Join(m.ring.Shards(), ","))
	if m.mig.Running() {
		fmt.Fprintf(&b, "|%s|%s", m.mig.ID, m.mig.Phase)
		srcs := make([]string, 0, len(m.mig.Sources))
		for id, p := range m.mig.Sources {
			if p.CutOver {
				srcs = append(srcs, id)
			}
		}
		sort.Strings(srcs)
		b.WriteString("|cut:" + strings.Join(srcs, ","))
	}
	return b.String()
}

// listPlan returns the routing token and the sets to ask: for a partition (routing not
// nil) the set a read of it goes to now; for a scan, every set on the ring and, during a
// migration, every set before and after it. missing names a set without a live leader.
func (m *Membership) listPlan(routing []byte) (token string, sets []listSet, missing string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var ids []string
	if routing != nil {
		if id, ok := m.ownerLocked(routing); ok {
			ids = []string{id}
		}
	} else {
		seen := map[string]bool{}
		add := func(list []string) {
			for _, id := range list {
				if !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
		}
		add(m.ring.Shards())
		if m.mig.Running() {
			add(m.mig.Before)
			add(m.mig.After)
		}
		sort.Strings(ids)
	}
	for _, id := range ids {
		set := m.shards[id]
		if set == nil || set.leader == "" || !m.liveLocked(set.replicas[set.leader]) {
			return "", nil, id
		}
		sets = append(sets, listSet{id: id, addr: set.replicas[set.leader].address, epoch: set.epoch})
	}
	return m.routingTokenLocked(), sets, ""
}

// ownedIf reports, for each storage key, whether a read of it goes to set now, if the
// routing is still the one token names; ok is false when it changed.
func (m *Membership) ownedIf(token, set string, keys []string) (owned []bool, ok bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.routingTokenLocked() != token {
		return nil, false
	}
	owned = make([]bool, len(keys))
	for i, k := range keys {
		id, found := m.ownerLocked(shard.RoutingKeyOf(k))
		owned[i] = found && id == set
	}
	return owned, true
}

// listItems serves GET /v1/tables/{table}/items.
func (c *Coordinator) listItems(w http.ResponseWriter, r *http.Request) {
	if ready, n := c.members.Ready(); !ready {
		httpx.WriteError(w, http.StatusServiceUnavailable, fmt.Sprintf("waiting for shards to register (%d so far)", n))
		return
	}
	name := r.PathValue("table")
	t, ok := c.table(name)
	if !ok {
		httpx.WriteError(w, http.StatusNotFound, "table not found")
		return
	}
	q := r.URL.Query()
	limit := defaultListLimit
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > maxListLimit {
			httpx.WriteError(w, http.StatusBadRequest, "limit must be 1-100")
			return
		}
		limit = n
	}
	prefix, ri := name+"\x00", info(r)
	var routing []byte
	if q.Has("partitionKey") {
		pk := q.Get("partitionKey")
		if pk == "" {
			httpx.WriteError(w, http.StatusBadRequest, "partitionKey is empty")
			return
		}
		if err := checkKeyValue(pk); err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "partition key: "+err.Error())
			return
		}
		prefix += pk + "\x00"
		routing = ring.RoutingKey(name, pk)
	}
	after := ""
	if s := q.Get("after"); s != "" {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil || !strings.HasPrefix(string(b), prefix) {
			httpx.WriteError(w, http.StatusBadRequest, "after is not a cursor of this listing")
			return
		}
		after = string(b)
	}
	if routing == nil {
		ri.shard = "all"
	}

	copies, more, status, msg := c.listPage(ri, prefix, routing, after, limit)
	if status != 0 {
		c.fail(w, ri.shard, status, msg)
		return
	}
	page := ListPage{Items: make([]ListedItem, 0, len(copies))}
	for _, cp := range copies {
		page.Items = append(page.Items, listedItem(t, cp))
	}
	if more && len(copies) > 0 {
		page.Next = base64.RawURLEncoding.EncodeToString([]byte(copies[len(copies)-1].Key))
	}
	httpx.WriteJSON(w, http.StatusOK, page)
}

// listedItem turns a storage entry into an item of the page.
func listedItem(t Table, cp store.Copy) ListedItem {
	parts := strings.SplitN(cp.Key, "\x00", 3)
	it := ListedItem{PartitionKey: parts[1], Version: strconv.FormatUint(cp.Stamp, 10)}
	if t.SortKey != "" && len(parts) == 3 {
		it.SortKey = parts[2]
	}
	if len(cp.Value) > maxListedValue {
		it.ValueText, it.Truncated = string(cp.Value[:maxListedValue]), true
	} else {
		it.Value = cp.Value
	}
	return it
}

// listPage builds one page: the first limit owned entries after `after`, in key order,
// at most maxListBytes of values (always at least one entry), and whether more follow. A
// non-zero status is the error to answer.
func (c *Coordinator) listPage(ri *reqInfo, prefix string, routing []byte, after string, limit int) (out []store.Copy, more bool, status int, msg string) {
attempts:
	for attempt := 0; attempt < listAttempts; attempt++ {
		token, sets, missing := c.members.listPlan(routing)
		if missing != "" {
			return nil, false, http.StatusServiceUnavailable, "shard " + missing + " has no live leader"
		}
		if routing != nil && len(sets) == 1 {
			ri.shard = sets[0].id
		}
		cursor := after
		for round := 0; round < listRounds; round++ {
			pages, status, msg := c.fetchLists(ri.id, sets, prefix, cursor, limit)
			if status == http.StatusConflict {
				continue attempts // a leader moved: plan again
			}
			if status != 0 {
				return nil, false, status, msg
			}
			if c.onListFetched != nil {
				c.onListFetched()
			}
			// An entry beyond the first key a set with more didn't return yet could be
			// preceded by one of that set's next entries: keep only those up to the bound.
			bound, bounded := "", false
			more = false
			var owned []store.Copy
			for i, s := range sets {
				p := pages[i]
				if p.More && len(p.Items) > 0 {
					if last := p.Items[len(p.Items)-1].Key; !bounded || last < bound {
						bound, bounded = last, true
					}
				}
				keys := make([]string, len(p.Items))
				for j, it := range p.Items {
					keys[j] = it.Key
				}
				own, ok := c.members.ownedIf(token, s.id, keys)
				if !ok {
					continue attempts // the routing changed while we asked
				}
				for j, it := range p.Items {
					if own[j] {
						owned = append(owned, it)
					}
				}
			}
			sort.Slice(owned, func(i, j int) bool { return owned[i].Key < owned[j].Key })
			if bounded {
				n := sort.Search(len(owned), func(i int) bool { return owned[i].Key > bound })
				owned, more = owned[:n], true
			}
			bytes := 0
			for i, it := range owned {
				if i == limit || (i > 0 && bytes+len(it.Value) > maxListBytes) {
					owned, more = owned[:i], true
					break
				}
				bytes += len(it.Value)
			}
			if len(owned) > 0 || !bounded {
				return owned, more && len(owned) > 0, 0, ""
			}
			cursor = bound // every entry of this round belonged to another set: go on from there
		}
		return nil, false, http.StatusServiceUnavailable, "listing found nothing owned after many rounds; retry"
	}
	return nil, false, http.StatusServiceUnavailable, "the routing kept changing during the listing; retry"
}

// fetchLists asks every set for a page at once. Status 409: some set's replica no longer
// leads the epoch we named; another non-zero status is the error to answer.
func (c *Coordinator) fetchLists(requestID string, sets []listSet, prefix, after string, limit int) ([]shard.ListAnswer, int, string) {
	pages := make([]shard.ListAnswer, len(sets))
	codes := make([]int, len(sets))
	var wg sync.WaitGroup
	for i, s := range sets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, s.addr+shard.ListPath(prefix, after, limit), nil)
			req.Header.Set(httpx.HeaderRequestID, requestID)
			req.Header.Set(shard.HeaderEpoch, strconv.FormatUint(s.epoch, 10))
			resp, err := c.client.Do(req)
			if err != nil {
				return // codes[i] stays 0: didn't answer
			}
			defer resp.Body.Close()
			codes[i] = resp.StatusCode
			if resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&pages[i]) != nil {
				codes[i] = 0
			}
		}()
	}
	wg.Wait()
	for i, code := range codes {
		switch code {
		case http.StatusOK:
		case http.StatusConflict:
			return nil, http.StatusConflict, ""
		default:
			return nil, http.StatusServiceUnavailable, "shard " + sets[i].id + " did not answer the listing"
		}
	}
	return pages, 0, ""
}
