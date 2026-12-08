package shard

import (
	"encoding/base64"
	"net/http"
	"strconv"

	"github.com/iravelmakina/capstone-kv/internal/httpx"
	"github.com/iravelmakina/capstone-kv/internal/store"
)

// Item listing on a replica (ADR-0042): the coordinator asks a replica set's leader for the
// committed entries whose storage key starts with a prefix (a table, or a table and a
// partition key), after a key, a page at a time.
//
//	GET /internal/v1/items?prefix=<base64url>&after=<base64url>&limit=<n>
//	X-KV-Epoch: <the epoch the coordinator believes this replica leads>
//
// Only the leader of that epoch answers; anyone else answers 409, so a deposed leader the
// coordinator still trusts can't serve a stale page.

// MaxListLimit is the most entries one internal listing returns.
const MaxListLimit = 1000

// ListAnswer is a page of a listing: entries in key order, and whether more follow.
type ListAnswer struct {
	Items []store.Copy `json:"items"`
	More  bool         `json:"more,omitempty"`
}

// ListPath is the internal URL of a listing page.
func ListPath(prefix, after string, limit int) string {
	enc := base64.RawURLEncoding.EncodeToString
	return "/internal/v1/items?prefix=" + enc([]byte(prefix)) + "&after=" + enc([]byte(after)) +
		"&limit=" + strconv.Itoa(limit)
}

func (r *Replica) listItems(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	prefix, err1 := base64.RawURLEncoding.DecodeString(q.Get("prefix"))
	after, err2 := base64.RawURLEncoding.DecodeString(q.Get("after"))
	limit, err3 := strconv.Atoi(q.Get("limit"))
	want, err4 := strconv.ParseUint(req.Header.Get(HeaderEpoch), 10, 64)
	if err1 != nil || err2 != nil || len(prefix) == 0 || err3 != nil || limit < 1 || limit > MaxListLimit {
		httpx.WriteError(w, http.StatusBadRequest, "prefix and after must be base64url, prefix non-empty, limit 1-1000")
		return
	}
	if err4 != nil || want == 0 {
		httpx.WriteError(w, http.StatusBadRequest, HeaderEpoch+" must name the epoch the caller expects this replica to lead")
		return
	}
	r.mu.Lock()
	leader, epoch := r.isLeaderLocked(), r.epoch
	r.mu.Unlock()
	if !leader || epoch != want {
		httpx.WriteError(w, http.StatusConflict, "not the leader of epoch "+strconv.FormatUint(want, 10))
		return
	}
	items, more := r.st.List(string(prefix), string(after), limit)
	if items == nil {
		items = []store.Copy{}
	}
	w.Header().Set(HeaderEpoch, strconv.FormatUint(epoch, 10))
	httpx.WriteJSON(w, http.StatusOK, ListAnswer{Items: items, More: more})
}
