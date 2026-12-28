package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"example.invalid/tunnel-hub-server/internal/store"
	"example.invalid/tunnel-hub-server/internal/tunnel"
	"github.com/gorilla/websocket"
)

func TestTransferClaim(t *testing.T) {
	relay := NewRelay(nil, NewManager(), nil, "example", "m.example.test", "example.test", 3)
	session, _ := newManagerTestSession(t)
	active := &ActiveTunnel{Key: DesktopConnectionKey("desk"), SessionID: "a", Yamux: session}
	relay.Manager.SetActive(active)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	item := &transfer{ctx: ctx, session: active, host: "desk.m.example.test", method: "POST", done: make(chan transferFile, 1)}
	relay.transfers.items["key"] = item
	call := func(method, host, body string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, "/transfer?ticket=key", strings.NewReader(body))
		req.Host = host
		rec := httptest.NewRecorder()
		relay.HandlePublic(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: %d", method, host, rec.Code)
		}
	}
	call("GET", item.host, "", 404)
	call("POST", "other.m.example.test", "abc", 404)
	call("POST", "DESK.m.example.test:443", "abc", 204)
	file := <-item.done
	defer os.Remove(file.Path)
	if file.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("abc"))) || file.SizeBytes != 3 {
		t.Fatal("incorrect content")
	}
	call("POST", item.host, "abc", 404)
	item.used = false
	call("POST", item.host, "abcd", 413)
	if failed := <-item.done; failed.Path != "" || failed.status != 413 {
		t.Fatal("oversize file staged")
	}
	item.used = false
	expired, expire := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer expire()
	item.ctx = expired
	call("POST", item.host, "abc", 404)
	item.ctx = ctx
	replacement, _ := newManagerTestSession(t)
	relay.Manager.SetActive(&ActiveTunnel{Key: active.Key, SessionID: "b", Yamux: replacement})
	call("POST", item.host, "abc", 404)
}

func TestTransferReceiptFirst(t *testing.T) {
	for _, mode := range []string{"success", "old", "missing size", "wrong digest", "replace", "cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			r := NewRelay(nil, NewManager(), nil, "example", "m.example.test", "example.test", 10)
			server, client := newManagerTestSession(t)
			key := DesktopConnectionKey("desk")
			r.Manager.SetActive(&ActiveTunnel{Key: key, SessionID: "a", Yamux: server})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			req := httptest.NewRequest("GET", "https://desk.m.example.test/api/resource", nil).WithContext(ctx)
			result := make(chan int, 1)
			go func() {
				_, file, status, _ := r.desktopTransfer(req, store.DesktopDevice{DeviceKey: "desk", PublicHost: req.Host}, "token", "id", transferPayload{File: "chat/a"}, "")
				if file.Path != "" {
					os.Remove(file.Path)
				}
				result <- status
			}()
			stream, err := client.AcceptStream()
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			var open tunnel.StreamRequest
			if tunnel.ReadJSON(stream, &open) != nil {
				t.Fatal("open")
			}
			tunnel.WriteJSON(stream, tunnel.NewSuccessResponse(open.NS, open.Type, open.ID, nil))
			_, data, err := tunnel.ReadWSFrame(stream)
			var request desktopBusinessRequest
			if err != nil || json.Unmarshal(data, &request) != nil {
				t.Fatal("request")
			}
			receipt := map[string]any{"file": "chat/a", "mimeType": "text/plain", "status": 204}
			if mode != "old" {
				receipt["revision"] = "3:1"
				receipt["documentKind"] = "document-text"
				receipt["sha256"] = fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))
				if mode != "missing size" {
					receipt["sizeBytes"] = 3
				}
			}
			response, _ := json.Marshal(map[string]any{"frame": "response", "type": request.Type, "id": "id", "ns": "ap", "code": 0, "data": receipt})
			tunnel.WriteWSFrame(stream, websocket.TextMessage, response)
			want := 502
			switch mode {
			case "success", "wrong digest":
				select {
				case <-result:
					t.Fatal("early completion")
				case <-time.After(15 * time.Millisecond):
				}
				body := "bad"
				if mode == "success" {
					body = "abc"
					want = 200
				}
				rec := httptest.NewRecorder()
				r.HandlePublic(rec, httptest.NewRequest("POST", request.Payload.PushURL, strings.NewReader(body)))
				if rec.Code != 204 {
					t.Fatal(rec.Code)
				}
			case "cancel":
				cancel()
				want = 504
			case "replace":
				replacement, _ := newManagerTestSession(t)
				r.Manager.SetActive(&ActiveTunnel{Key: key, SessionID: "b", Yamux: replacement})
			case "timeout":
				want = 504
			}
			select {
			case status := <-result:
				if status != want {
					t.Fatalf("got %d want %d", status, want)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("waiter leaked")
			}
			files, err := os.ReadDir(os.TempDir())
			if err != nil || len(files) > 0 || len(r.transfers.items) != 0 || r.Manager.activeStreams.Load() != 0 {
				t.Fatal("transfer not cleaned")
			}
		})
	}
}
