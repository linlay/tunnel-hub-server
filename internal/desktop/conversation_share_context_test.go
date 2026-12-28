package desktop

import (
	"bytes"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestConversationShareContext(t *testing.T) {
	s, db := newDesktopTestServer(t)
	data, err := os.ReadFile("testdata/conversation-context.json")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	expiry := now.Add(time.Hour)
	create := func(snapshot []byte, expires *time.Time, once bool) string {
		share, err := db.CreateConversationShare(t.Context(), "owner", "chat", 1, snapshot, now, expires, once)
		if err != nil {
			t.Fatal(err)
		}
		return share.ID
	}
	read := func(id, method string, status int) *httptest.ResponseRecorder {
		rec := performConversationShareRequest(s, method, "/share/"+id+"/context", nil, "")
		if rec.Code != status || rec.Header().Get("Cache-Control") != "no-store" || len(rec.Result().Cookies()) != 0 {
			t.Fatalf("%s got %d %v, want %d", method, rec.Code, rec.Header(), status)
		}
		return rec
	}
	id := create(data, &expiry, false)
	rec := read(id, "GET", 200)
	if rec.Header().Get("Content-Type") != "application/json" || rec.Body.String() != `{"hasAttachments":true,"title":"月费","turns":[[{"role":"user","text":"A 每月 180 元"},{"role":"user","text":"B 每月 120 元"},{"role":"assistant","text":"收到"}],[{"role":"assistant","text":"可以比较"}]]}` {
		t.Fatal(rec.Body.String())
	}
	if list, err := db.ListConversationShares(t.Context(), "owner", now); err != nil || len(list) != 1 || list[0].LastAccessedAt != nil {
		t.Fatal("unexpected access record", err)
	}
	page := performConversationShareRequest(s, "GET", "/share/"+id, nil, "")
	if page.Code != 200 || !bytes.Equal(page.Body.Bytes(), data) {
		t.Fatal("public snapshot changed")
	}
	read(id, "HEAD", 405)
	read(id, "POST", 405)
	read(create(data, nil, true), "GET", 404)
	read(create(bytes.Replace(data, []byte("收到"), bytes.Repeat([]byte("x"), 1<<20), 1), nil, false), "GET", 413)
	s.now = func() time.Time { return expiry }
	read(id, "GET", 404)
	revoked := create(data, nil, false)
	if err := db.RevokeConversationShare(t.Context(), revoked, "owner", expiry); err != nil {
		t.Fatal(err)
	}
	read(revoked, "GET", 404)
}
