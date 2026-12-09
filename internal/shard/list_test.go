package shard

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"testing"
)

// listPage asks n for a listing page, claiming it leads epoch.
func listPage(t *testing.T, n *node, epoch uint64, prefix, after string, limit int) (int, ListAnswer) {
	t.Helper()
	req, _ := http.NewRequest("GET", n.srv.URL+ListPath(prefix, after, limit), nil)
	req.Header.Set(HeaderEpoch, strconv.FormatUint(epoch, 10))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var ans ListAnswer
	body, _ := io.ReadAll(resp.Body)
	json.Unmarshal(body, &ans)
	return resp.StatusCode, ans
}

func listedKeys(a ListAnswer) []string {
	var out []string
	for _, it := range a.Items {
		out = append(out, it.Key)
	}
	return out
}

// Spec kv-api "Listing pages" on a replica: committed live entries with the prefix, in key
// order, limit and more; tombstones and other tables left out.
func TestListPagesOnTheLeader(t *testing.T) {
	a, _, _ := threeNodes(t)
	for _, k := range []string{"t\x00c\x00", "t\x00a\x00", "t\x00b\x00", "u\x00a\x00"} {
		if code := put(t, a, k, `{"v":1}`); code != 200 {
			t.Fatalf("put %q = %d", k, code)
		}
	}
	if code, _ := do(t, "DELETE", a.srv.URL+KeyPath("t\x00b\x00"), ""); code != http.StatusNoContent {
		t.Fatalf("delete = %d", code)
	}
	code, page := listPage(t, a, 1, "t\x00", "", 1)
	if code != 200 || len(page.Items) != 1 || page.Items[0].Key != "t\x00a\x00" || !page.More {
		t.Fatalf("first page = %d %q more=%v, want t/a with more", code, listedKeys(page), page.More)
	}
	if page.Items[0].Stamp == 0 || string(page.Items[0].Value) != `{"v":1}` {
		t.Fatalf("item %+v: want its value and stamp", page.Items[0])
	}
	_, page = listPage(t, a, 1, "t\x00", "t\x00a\x00", 10)
	if keys := listedKeys(page); len(keys) != 1 || keys[0] != "t\x00c\x00" || page.More {
		t.Fatalf("second page = %q more=%v, want only t/c (b is deleted)", keys, page.More)
	}
}

// Spec kv-api "Uncommitted write": a write the followers never got isn't listed.
func TestListLeavesOutUncommittedWrites(t *testing.T) {
	a, b, c := threeNodes(t)
	put(t, a, "t\x00a\x00", `{"v":1}`)
	b.stop()
	c.stop()
	if code := put(t, a, "t\x00b\x00", `{"v":1}`); code != http.StatusGatewayTimeout {
		t.Fatalf("put with both followers down = %d, want 504", code)
	}
	_, page := listPage(t, a, 1, "t\x00", "", 10)
	if keys := listedKeys(page); len(keys) != 1 || keys[0] != "t\x00a\x00" {
		t.Fatalf("listed %q, want only the committed t/a", keys)
	}
}

// Spec kv-api "Deposed leader": a replica that doesn't lead the epoch the caller names
// refuses, and so does a follower.
func TestListRefusesAStaleEpoch(t *testing.T) {
	a, b, c := threeNodes(t)
	put(t, a, "t\x00a\x00", `{"v":1}`)
	if code, _ := listPage(t, b, 1, "t\x00", "", 10); code != http.StatusConflict {
		t.Fatalf("follower listing = %d, want 409", code)
	}
	lead(2, b, a, b, c) // b takes over in epoch 2; a is deposed
	if code, _ := listPage(t, a, 1, "t\x00", "", 10); code != http.StatusConflict {
		t.Fatalf("deposed leader listing with epoch 1 = %d, want 409", code)
	}
	if code, _ := listPage(t, b, 1, "t\x00", "", 10); code != http.StatusConflict {
		t.Fatalf("new leader asked with the old epoch = %d, want 409", code)
	}
	if code, page := listPage(t, b, 2, "t\x00", "", 10); code != 200 || len(page.Items) != 1 {
		t.Fatalf("new leader with epoch 2 = %d %q, want 200 with t/a", code, listedKeys(page))
	}
}

func TestListRejectsBadRequests(t *testing.T) {
	a, _, _ := threeNodes(t)
	for _, tc := range []struct {
		name  string
		epoch uint64
		limit int
	}{{"no epoch", 0, 10}, {"limit 0", 1, 0}, {"limit too big", 1, MaxListLimit + 1}} {
		if code, _ := listPage(t, a, tc.epoch, "t\x00", "", tc.limit); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", tc.name, code)
		}
	}
}
