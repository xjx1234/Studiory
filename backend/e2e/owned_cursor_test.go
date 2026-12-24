//go:build integration

package e2e_test

import (
	"encoding/json"
	"net/http"
	"testing"
)

// CheckOwnedCursor 由示例和生成模块共用：调用方已为新用户创建一条记录。
func CheckOwnedCursor(t *testing.T, path, token, existingID string) {
	t.Helper()
	w, body := doJSON(t, http.MethodPost, path, map[string]any{"title": "cursor probe"}, bearer(token)...)
	var created struct {
		ID string `json:"id"`
	}
	if w.Code != http.StatusOK || body.Code != 0 || json.Unmarshal(body.Data, &created) != nil || created.ID == "" {
		t.Fatalf("create cursor probe: HTTP %d/%d", w.Code, body.Code)
	}
	route := path + "/cursor?limit=1"
	remaining := map[string]bool{existingID: true, created.ID: true}
	next := ""
	for i := 0; i < 2; i++ {
		w, body = doJSON(t, http.MethodGet, route+"&cursor="+next, nil, bearer(token)...)
		var page struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			Next  *string `json:"next_cursor"`
			Total *int    `json:"total"`
		}
		if err := json.Unmarshal(body.Data, &page); w.Code != http.StatusOK || body.Code != 0 || err != nil ||
			page.Total != nil || page.Next == nil || len(page.Items) != 1 || !remaining[page.Items[0].ID] {
			t.Fatalf("%s page %d: HTTP %d/%d decode=%v data=%s", route, i, w.Code, body.Code, err, body.Data)
		}
		delete(remaining, page.Items[0].ID)
		next = *page.Next
		if (i == 0) != (next != "") {
			t.Fatalf("unexpected continuation on page %d", i)
		}
		if i == 0 {
			other := registerAndLogin(t, uniquePhone(), "Str0ng!Pass")
			w, _ = doJSON(t, http.MethodGet, route+"&cursor="+next, nil, bearer(other.Tokens.AccessToken)...)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("cross-user cursor: HTTP %d", w.Code)
			}
		}
	}
	w, body = doJSON(t, http.MethodDelete, path+"/"+created.ID, nil, bearer(token)...)
	if w.Code != http.StatusOK || body.Code != 0 {
		t.Fatalf("delete cursor probe: HTTP %d/%d", w.Code, body.Code)
	}
}
