package proxy

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.invalid/tunnel-hub-server/internal/auth"
	"example.invalid/tunnel-hub-server/internal/config"
	"example.invalid/tunnel-hub-server/internal/store"
	"example.invalid/tunnel-hub-server/internal/testutil/dbtest"
	"example.invalid/tunnel-hub-server/internal/tunnel"
	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

func TestRelayAgentHTTPIntegration(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hello" {
			t.Fatalf("unexpected upstream path: %s", r.URL.Path)
		}
		w.Header().Set("X-Upstream", "ok")
		_, _ = w.Write([]byte("hello through tunnel"))
	}))
	defer upstream.Close()

	db, manager, relayURL, stop := startTunnelPair(t, upstream.URL)
	defer stop()
	_ = db

	waitForAgent(t, manager)

	req, err := http.NewRequest(http.MethodGet, relayURL+"/hello", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Upstream") != "ok" {
		t.Fatalf("missing upstream header")
	}
}

func TestRelayAgentWebSocketIntegration(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Fatalf("upgrade upstream: %v", err)
		}
		defer ws.Close()
		messageType, payload, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("read upstream ws: %v", err)
		}
		if err := ws.WriteMessage(messageType, []byte("echo:"+string(payload))); err != nil {
			t.Fatalf("write upstream ws: %v", err)
		}
	}))
	defer upstream.Close()

	_, manager, relayURL, stop := startTunnelPair(t, upstream.URL)
	defer stop()
	waitForAgent(t, manager)

	wsURL := "ws" + strings.TrimPrefix(relayURL, "http") + "/socket"
	client, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial public ws: %v", err)
	}
	defer client.Close()
	if err := client.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatalf("write public ws: %v", err)
	}
	_, payload, err := client.ReadMessage()
	if err != nil {
		t.Fatalf("read public ws: %v", err)
	}
	if string(payload) != "echo:ping" {
		t.Fatalf("payload = %q", payload)
	}
}

func TestWebAppExpiryClosesItsStreamsAndLeavesDesktopOnline(t *testing.T) {
	manager := NewManager()
	hub, desktop := newManagerTestSession(t)
	manager.SetActive(&ActiveTunnel{SessionID: "desktop", Key: DesktopConnectionKey("desktop"), Yamux: hub})
	go func() {
		for {
			stream, err := desktop.AcceptStream()
			if err != nil {
				return
			}
			go func() {
				defer stream.Close()
				var request tunnel.StreamRequest
				if err := tunnel.ReadJSON(stream, &request); err != nil {
					return
				}
				data := tunnel.StreamResponseData{StatusCode: http.StatusOK, BodyLength: tunnel.Int64Ptr(0)}
				websocket := request.Type == tunnel.TypeWebSocketConnect
				if websocket {
					data.StatusCode = http.StatusSwitchingProtocols
				} else if request.Payload.Route.ID == "notes" {
					data.BodyLength = tunnel.Int64Ptr(8192)
					data.Headers = http.Header{"Content-Length": {"8192"}}
				}
				if err := tunnel.WriteJSON(stream, tunnel.NewSuccessResponse(tunnel.NamespaceWebApp, request.Type, request.ID, &data)); err != nil {
					return
				}
				if request.Payload.Route.ID == "notes" {
					if !websocket {
						_, _ = stream.Write(make([]byte, 4096))
					}
					_, _ = io.Copy(io.Discard, stream)
				}
			}()
		}
	}()

	relay := NewRelay(nil, manager, nil, "example", "m.example.test", "example.test", 1<<20)
	cutoff := time.Now().Add(time.Second)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		deadline := cutoff
		if req.URL.Path == "/other" {
			deadline = cutoff.Add(time.Hour)
		}
		relay.handlePublishedWebApp(w, req, store.DesktopWebAppRoute{
			Device: store.DesktopDevice{DeviceKey: "desktop"},
			WebApp: store.DesktopWebApp{ExpiresAt: &deadline},
			Route:  store.Route{ID: strings.TrimPrefix(req.URL.Path, "/"), TargetURL: "http://127.0.0.1:5173"},
		})
	}))
	defer server.Close()

	ws, _, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+"/notes", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	client := &http.Client{Timeout: 4 * time.Second}
	get := func(path string) *http.Response {
		t.Helper()
		resp, err := client.Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	httpStream := get("/notes")
	if err := ws.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ws.ReadMessage(); err == nil {
		t.Fatal("expired WebSocket stayed open")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatalf("client timed out waiting for the expired WebSocket to close: %v", err)
	}
	body, err := io.ReadAll(httpStream.Body)
	if httpStream.StatusCode != http.StatusOK || len(body) != 4096 || err == nil {
		t.Fatalf("expired HTTP stream status=%d bytes=%d error=%v", httpStream.StatusCode, len(body), err)
	}
	if resp := get("/notes"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expired WebApp status=%d", resp.StatusCode)
	}
	if resp := get("/other"); resp.StatusCode != http.StatusOK || hub.IsClosed() {
		t.Fatalf("WebApp expiry affected another route or its tunnel: status=%d", resp.StatusCode)
	}
}

func TestRelayRejectsInvalidTunnelToken(t *testing.T) {
	db := openProxyTestDB(t)
	manager := NewManager()
	relay := NewRelay(db, manager, nil, "example", "m.example.test", "example.test", 64<<20)
	server := httptest.NewServer(http.HandlerFunc(relay.HandleTunnel))
	defer server.Close()

	for _, header := range []string{"Bearer wrong", "Basic wrong", "Bearer", ""} {
		_, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), http.Header{
			"Authorization": []string{header},
		})
		if err == nil {
			t.Fatalf("expected %q dial to fail", header)
		}
		if response == nil || response.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%q response = %#v", header, response)
		}
	}
}

func TestRelayTunnelRejectsLegacyAgentTokenFrame(t *testing.T) {
	db := openProxyTestDB(t)
	manager := NewManager()
	relay := NewRelay(db, manager, nil, "example", "m.example.test", "example.test", 64<<20)
	server := httptest.NewServer(http.HandlerFunc(relay.HandleTunnel))
	defer server.Close()

	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial tunnel: %v", err)
	}
	defer ws.Close()
	if err := ws.WriteJSON(map[string]any{
		"v": 1, "ns": "d", "frame": "request", "type": "tunnel.open", "id": "tun_1",
		"payload": map[string]any{"agentToken": "legacy", "deviceId": "desktop-1"},
	}); err != nil {
		t.Fatalf("write tunnel.open: %v", err)
	}
	var response tunnel.StreamResponse
	if err := ws.ReadJSON(&response); err != nil {
		t.Fatalf("read tunnel.open response: %v", err)
	}
	if response.Frame != tunnel.FrameError || response.Code != http.StatusBadRequest {
		t.Fatalf("tunnel.open response = %#v", response)
	}
}

func TestRelayDesktopIdentityAuthorization(t *testing.T) {
	tests := []struct {
		name       string
		registered bool
		userID     string
		scope      string
		invalidJWT bool
		allowScope bool
		wantCode   int
	}{
		{name: "valid", registered: true, userID: "user-1", scope: "profile tunnel", wantCode: 0},
		{name: "invalid identity", registered: true, userID: "user-1", scope: "profile tunnel", invalidJWT: true, wantCode: http.StatusUnauthorized},
		{name: "missing scope", registered: true, userID: "user-1", scope: "profile", wantCode: http.StatusForbidden},
		{name: "missing scope allowed by explicit compatibility switch", registered: true, userID: "user-1", scope: "profile", allowScope: true, wantCode: 0},
		{name: "wrong owner", registered: true, userID: "user-2", scope: "profile tunnel", wantCode: http.StatusForbidden},
		{name: "unregistered device", userID: "user-1", scope: "profile tunnel", wantCode: http.StatusForbidden},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := openProxyTestDB(t)
			manager := NewManager()
			relay := NewRelay(db, manager, nil, "example", "m.example.test", "example.test", 64<<20)
			identityToken := configureProxyDesktopIdentityClaims(t, relay, tc.userID, tc.scope, time.Now().Add(time.Hour))
			relay.allowMissingTunnelScope = tc.allowScope
			if tc.invalidJWT {
				identityToken = "invalid.jwt.value"
			}
			var deviceKey string
			if tc.registered {
				registered, err := db.RegisterDesktopDevice(context.Background(), store.RegisterDesktopDeviceInput{DeviceID: "mac-lan", OwnerUserID: "user-1", PublicHost: "desk.m.example.test"})
				if err != nil {
					t.Fatalf("register desktop: %v", err)
				}
				deviceKey = registered.Device.DeviceKey
			}
			server := httptest.NewServer(http.HandlerFunc(relay.HandleTunnel))
			defer server.Close()
			ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				t.Fatalf("dial desktop tunnel: %v", err)
			}
			defer ws.Close()
			if err := ws.WriteJSON(tunnel.NewStreamRequest(tunnel.NamespaceDesktop, tunnel.FrameRequest, tunnel.TypeTunnelOpen, "tun_identity", &tunnel.StreamPayload{IdentityToken: identityToken, DeviceID: "mac-lan", Client: "test"})); err != nil {
				t.Fatalf("write tunnel.open: %v", err)
			}
			var response tunnel.StreamResponse
			if err := ws.ReadJSON(&response); err != nil {
				t.Fatalf("read tunnel.open: %v", err)
			}
			if response.Code != tc.wantCode {
				t.Fatalf("code = %d, want %d, response=%+v", response.Code, tc.wantCode, response)
			}
			if tc.wantCode == 0 {
				session, err := yamux.Client(tunnel.NewWebSocketNetConn(ws))
				if err != nil {
					t.Fatalf("start yamux: %v", err)
				}
				defer session.Close()
				waitForDesktopConnection(t, manager, deviceKey)
			}
		})
	}
}

func TestRelayDesktopIdentityExpiryAndConnectionReplacement(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		identityTTL, exposureTTL time.Duration
	}{
		{"legacy identity expiry", 2 * time.Second, 0},
		{"identity expires first", 2 * time.Second, time.Hour},
		{"same exposure on reconnect", time.Minute, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testDesktopConnectionReplacement(t, tc.identityTTL, tc.exposureTTL)
		})
	}
}

func testDesktopConnectionReplacement(t *testing.T, identityTTL, exposureTTL time.Duration) {
	t.Helper()
	db := openProxyTestDB(t)
	manager := NewManager()
	relay := NewRelay(db, manager, nil, "example", "m.example.test", "example.test", 64<<20)
	identityToken := configureProxyDesktopIdentityClaims(t, relay, "user-1", "profile tunnel", time.Now().Add(identityTTL))
	registered, err := db.RegisterDesktopDevice(context.Background(), store.RegisterDesktopDeviceInput{DeviceID: "mac-lan", OwnerUserID: "user-1", PublicHost: "desk.m.example.test"})
	if err != nil {
		t.Fatalf("register desktop: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(relay.HandleTunnel))
	defer server.Close()
	openedAt := time.Now()
	deadline := openedAt.Add(exposureTTL)
	open := func(id string) (*websocket.Conn, *yamux.Session) {
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		payload := map[string]any{"identityToken": identityToken, "deviceId": "mac-lan", "client": "test"}
		if exposureTTL != 0 {
			payload["exposureExpiresAt"] = deadline
		}
		if err := ws.WriteJSON(map[string]any{"v": 1, "ns": "d", "frame": "request", "type": "tunnel.open", "id": id, "payload": payload}); err != nil {
			t.Fatalf("write open: %v", err)
		}
		var response tunnel.StreamResponse
		if err := ws.ReadJSON(&response); err != nil || response.Code != 0 {
			t.Fatalf("open response=%+v err=%v", response, err)
		}
		session, err := yamux.Client(tunnel.NewWebSocketNetConn(ws))
		if err != nil {
			t.Fatalf("yamux: %v", err)
		}
		return ws, session
	}
	firstWS, first := open("first")
	defer firstWS.Close()
	waitForDesktopConnection(t, manager, registered.Device.DeviceKey)
	if exposureTTL > 0 && exposureTTL < identityTTL {
		// Replace the connection partway through the same exposure window.
		time.Sleep(time.Until(deadline.Add(-time.Second)))
	}
	firstActive, _ := manager.ActiveFor(DesktopConnectionKey(registered.Device.DeviceKey))
	secondWS, second := open("second")
	defer secondWS.Close()
	defer second.Close()
	replaceBy := time.Now().Add(3 * time.Second)
	for time.Now().Before(replaceBy) {
		active, ok := manager.ActiveFor(DesktopConnectionKey(registered.Device.DeviceKey))
		if ok && active.SessionID != firstActive.SessionID && first.IsClosed() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !first.IsClosed() {
		t.Fatal("old desktop connection was not replaced")
	}
	select {
	case <-second.CloseChan():
		if exposureTTL > 0 && exposureTTL < identityTTL && time.Now().Before(deadline) {
			t.Fatal("replacement closed before the exposure expired")
		}
	case <-time.After(time.Until(openedAt.Add(2500 * time.Millisecond))):
		t.Fatal("desktop connection was not closed by the original deadline")
	}
}

func TestDesktopSessionDeadline(t *testing.T) {
	now := time.Now().UTC()
	later := now.Add(3 * time.Hour)
	for _, tc := range []struct {
		name     string
		exposure json.RawMessage
		expected time.Time
	}{
		{"omitted uses identity expiry", nil, later},
		{"far future is capped", json.RawMessage(`"` + later.Format(time.RFC3339Nano) + `"`), now.Add(time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := desktopTunnelOpenPayload{ExposureExpiresAt: tc.exposure}
			got, err := p.sessionDeadline(now, later)
			if err != nil || !got.Equal(tc.expected) {
				t.Fatalf("deadline = %v, %v; want %v", got, err, tc.expected)
			}
		})
	}
}

func TestRelayRejectsInvalidDesktopExposureBeforeCreatingSession(t *testing.T) {
	db := openProxyTestDB(t)
	manager := NewManager()
	relay := NewRelay(db, manager, nil, "example", "m.example.test", "example.test", 64<<20)
	token := configureProxyDesktopIdentityClaims(t, relay, "user-1", "profile tunnel", time.Now().Add(time.Hour))
	_, err := db.RegisterDesktopDevice(t.Context(), store.RegisterDesktopDeviceInput{DeviceID: "mac-lan", OwnerUserID: "user-1", PublicHost: "desk.m.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(relay.HandleTunnel))
	defer server.Close()
	for _, tc := range []struct {
		name  string
		value any
		want  string
	}{
		{"invalid format", "tomorrow", "invalid exposureExpiresAt"},
		{"null", nil, "invalid exposureExpiresAt"},
		{"wrong type", 123, "invalid exposureExpiresAt"},
		{"expired", time.Now().Add(-time.Minute), "exposureExpiresAt has expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			// Put the request ID after the payload to exercise error correlation.
			frame := struct {
				V       int            `json:"v"`
				NS      string         `json:"ns"`
				Frame   string         `json:"frame"`
				Type    string         `json:"type"`
				Payload map[string]any `json:"payload"`
				ID      string         `json:"id"`
			}{
				1, "d", "request", "tunnel.open", map[string]any{"identityToken": token, "deviceId": "mac-lan", "exposureExpiresAt": tc.value}, "exposure_test",
			}
			if err := ws.WriteJSON(frame); err != nil {
				t.Fatal(err)
			}
			var resp tunnel.StreamResponse
			if err := ws.ReadJSON(&resp); err != nil {
				t.Fatal(err)
			}
			if resp.Code != 400 || resp.ID != frame.ID || resp.Msg != tc.want {
				t.Fatalf("unexpected response: %+v", resp)
			}
		})
	}
	if sessions, err := db.ListDesktopSessions(t.Context(), 10); err != nil || len(sessions) != 0 {
		t.Fatalf("unexpected sessions: %v, %v", sessions, err)
	}
}

func TestRelayDesktopClosesAtExposureDeadline(t *testing.T) {
	db := openProxyTestDB(t)
	manager := NewManager()
	relay := NewRelay(db, manager, nil, "example", "m.example.test", "example.test", 64<<20)
	token := configureProxyDesktopIdentityClaims(t, relay, "user-1", "tunnel", time.Now().Add(time.Hour))
	_, err := db.RegisterDesktopDevice(t.Context(), store.RegisterDesktopDeviceInput{DeviceID: "mac-lan", OwnerUserID: "user-1", PublicHost: "desk.m.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(relay.HandleTunnel))
	defer server.Close()
	deadline := time.Now().Add(500 * time.Millisecond)
	exposure, err := deadline.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{0, http.StatusBadRequest} {
		ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ws.Close()
		if err := ws.WriteJSON(desktopTunnelOpenFrame{
			V: tunnel.ProtocolVersion, NS: tunnel.NamespaceDesktop, Frame: tunnel.FrameRequest, Type: tunnel.TypeTunnelOpen, ID: "window",
			Payload: desktopTunnelOpenPayload{IdentityToken: token, DeviceID: "mac-lan", ExposureExpiresAt: exposure},
		}); err != nil {
			t.Fatal(err)
		}
		var response tunnel.StreamResponse
		if err := ws.ReadJSON(&response); err != nil || response.Code != want {
			t.Fatalf("open response=%+v err=%v want=%d", response, err, want)
		}
		if want == 0 {
			_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
			_, _, err = ws.ReadMessage()
			if !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
				t.Fatalf("expected exposure deadline to close connection, got %v", err)
			}
		}
	}
}

func TestRelayTunnelTrustedProxyRemoteAddrPersistsToSessionAndManager(t *testing.T) {
	db := openProxyTestDB(t)
	manager := NewManager()
	relay := NewRelay(db, manager, nil, "example", "m.example.test", "example.test", 64<<20)
	relay.SetTrustedProxyCIDRs("127.0.0.1/32")
	server := httptest.NewServer(http.HandlerFunc(relay.HandleTunnel))
	defer server.Close()

	raw, token := createProxyToken(t, db, "desktop")
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), http.Header{
		"Authorization":   []string{"Bearer " + raw},
		"X-Real-IP":       []string{"203.0.113.24"},
		"X-Forwarded-For": []string{"198.51.100.99, 203.0.113.24"},
	})
	if err != nil {
		t.Fatalf("dial tunnel: %v", err)
	}
	defer ws.Close()
	session, err := yamux.Client(tunnel.NewWebSocketNetConn(ws))
	if err != nil {
		t.Fatalf("start yamux client: %v", err)
	}
	defer session.Close()
	waitForAgentToken(t, manager, token.ID)

	active, ok := manager.ActiveFor(AgentConnectionKey(token.ID))
	if !ok {
		t.Fatal("active agent not found")
	}
	stored, err := db.GetAgentSession(context.Background(), active.SessionID)
	if err != nil {
		t.Fatalf("get agent session: %v", err)
	}
	if stored.RemoteAddr != "203.0.113.24" {
		t.Fatalf("stored RemoteAddr = %q", stored.RemoteAddr)
	}
	if active.RemoteAddr != "203.0.113.24" {
		t.Fatalf("active RemoteAddr = %q", active.RemoteAddr)
	}
}

func TestRelayTunnelFirstFrameMissingIdentityReturnsStandardError(t *testing.T) {
	db := openProxyTestDB(t)
	manager := NewManager()
	relay := NewRelay(db, manager, nil, "example", "m.example.test", "example.test", 64<<20)
	server := httptest.NewServer(http.HandlerFunc(relay.HandleTunnel))
	defer server.Close()

	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial tunnel: %v", err)
	}
	defer ws.Close()
	if err := ws.WriteJSON(tunnel.NewStreamRequest(tunnel.NamespaceDesktop, tunnel.FrameRequest, tunnel.TypeTunnelOpen, "tun_bad", &tunnel.StreamPayload{
		DeviceID: "desktop-1",
	})); err != nil {
		t.Fatalf("write tunnel.open: %v", err)
	}
	var response tunnel.StreamResponse
	if err := ws.ReadJSON(&response); err != nil {
		t.Fatalf("read tunnel.open error: %v", err)
	}
	if response.Frame != tunnel.FrameError || response.Type != tunnel.TypeTunnelOpen || response.ID != "tun_bad" || response.Code != http.StatusBadRequest {
		t.Fatalf("tunnel.open error = %#v", response)
	}
}

func TestRelayTunnelFirstFrameMalformedOrWrongFrameReturnsStandardError(t *testing.T) {
	tests := []struct {
		name string
		send func(*testing.T, *websocket.Conn)
		want int
		id   string
		msg  string
	}{
		{
			name: "malformed json",
			send: func(t *testing.T, ws *websocket.Conn) {
				t.Helper()
				if err := ws.WriteMessage(websocket.TextMessage, []byte("{")); err != nil {
					t.Fatalf("write malformed json: %v", err)
				}
			},
			want: http.StatusBadRequest,
			msg:  "invalid tunnel.open frame",
		},
		{
			name: "request id after malformed credential",
			send: func(t *testing.T, ws *websocket.Conn) {
				t.Helper()
				if err := ws.WriteMessage(websocket.TextMessage, []byte(`{"payload":{"platformCredential":{"expiresAt":"invalid"}},"id":"tun_bad"}`)); err != nil {
					t.Fatal(err)
				}
			},
			want: http.StatusBadRequest,
			id:   "tun_bad",
			msg:  "invalid tunnel.open frame",
		},
		{
			name: "wrong frame",
			send: func(t *testing.T, ws *websocket.Conn) {
				t.Helper()
				if err := ws.WriteJSON(tunnel.NewStreamRequest(tunnel.NamespaceDesktop, tunnel.FrameRequest, "wrong.open", "tun_wrong", &tunnel.StreamPayload{})); err != nil {
					t.Fatalf("write wrong frame: %v", err)
				}
			},
			want: http.StatusBadRequest,
			id:   "tun_wrong",
			msg:  "expected tunnel.open request",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := openProxyTestDB(t)
			manager := NewManager()
			relay := NewRelay(db, manager, nil, "example", "m.example.test", "example.test", 64<<20)
			server := httptest.NewServer(http.HandlerFunc(relay.HandleTunnel))
			defer server.Close()

			ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				t.Fatalf("dial tunnel: %v", err)
			}
			defer ws.Close()
			tc.send(t, ws)
			var response tunnel.StreamResponse
			if err := ws.ReadJSON(&response); err != nil {
				t.Fatalf("read tunnel.open error: %v", err)
			}
			if response.Frame != tunnel.FrameError || response.Type != tunnel.TypeTunnelOpen || response.ID != tc.id || response.Code != tc.want || response.Msg != tc.msg {
				t.Fatalf("tunnel.open error = %#v", response)
			}
		})
	}
}

func TestRelayTunnelLegacyBearerCompatibilityStartsYamux(t *testing.T) {
	db := openProxyTestDB(t)
	manager := NewManager()
	relay := NewRelay(db, manager, nil, "example", "m.example.test", "example.test", 64<<20)
	server := httptest.NewServer(http.HandlerFunc(relay.HandleTunnel))
	defer server.Close()

	raw, token := createProxyToken(t, db, "legacy-agent")
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), http.Header{
		"Authorization": []string{"Bearer " + raw},
	})
	if err != nil {
		t.Fatalf("dial legacy tunnel: %v", err)
	}
	defer ws.Close()
	session, err := yamux.Client(tunnel.NewWebSocketNetConn(ws))
	if err != nil {
		t.Fatalf("start legacy yamux client: %v", err)
	}
	defer session.Close()
	waitForAgentToken(t, manager, token.ID)
}

func TestRelayRoutesToAssignedAgent(t *testing.T) {
	upstreamA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("from-agent-a"))
	}))
	defer upstreamA.Close()
	upstreamB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("from-agent-b"))
	}))
	defer upstreamB.Close()

	db := openProxyTestDB(t)
	manager := NewManager()
	relay := NewRelay(db, manager, nil, "example", "m.example.test", "example.test", 64<<20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tunnel" {
			relay.HandleTunnel(w, r)
			return
		}
		relay.HandlePublic(w, r)
	}))
	defer server.Close()

	rawA, tokenA := createProxyToken(t, db, "agent-a")
	rawB, tokenB := createProxyToken(t, db, "agent-b")
	if _, err := db.CreateRoute(context.Background(), "a.example.test", upstreamA.URL, true, tokenA.ID); err != nil {
		t.Fatalf("create route a: %v", err)
	}
	if _, err := db.CreateRoute(context.Background(), "b.example.test", upstreamB.URL, true, tokenB.ID); err != nil {
		t.Fatalf("create route b: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runProxyAgent(ctx, server.URL, rawA)
	go runProxyAgent(ctx, server.URL, rawB)
	waitForAgentToken(t, manager, tokenA.ID)
	waitForAgentToken(t, manager, tokenB.ID)

	if body := publicRequestBody(t, server.URL, "a.example.test"); body != "from-agent-a" {
		t.Fatalf("route a body = %q", body)
	}
	if body := publicRequestBody(t, server.URL, "b.example.test"); body != "from-agent-b" {
		t.Fatalf("route b body = %q", body)
	}
}

func TestRelayDoesNotForwardUnassignedRoute(t *testing.T) {
	db := openProxyTestDB(t)
	manager := NewManager()
	relay := NewRelay(db, manager, nil, "example", "m.example.test", "example.test", 64<<20)
	server := httptest.NewServer(http.HandlerFunc(relay.HandlePublic))
	defer server.Close()

	if _, err := db.CreateRoute(context.Background(), "legacy.example.test", "http://127.0.0.1:3000", true, ""); err != nil {
		t.Fatalf("create legacy route: %v", err)
	}
	req, err := http.NewRequest(http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Host = "legacy.example.test"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func startTunnelPair(t *testing.T, targetURL string) (*store.DB, *Manager, string, context.CancelFunc) {
	t.Helper()
	db := openProxyTestDB(t)
	manager := NewManager()
	raw, token := createProxyToken(t, db, "test-agent")
	relay := NewRelay(db, manager, nil, "example", "m.example.test", "example.test", 64<<20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tunnel" {
			relay.HandleTunnel(w, r)
			return
		}
		relay.HandlePublic(w, r)
	}))
	t.Cleanup(server.Close)
	if _, err := db.CreateRoute(context.Background(), strings.TrimPrefix(server.URL, "http://"), targetURL, true, token.ID); err != nil {
		t.Fatalf("create route: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go runProxyAgent(ctx, server.URL, raw)
	return db, manager, server.URL, cancel
}

func createProxyToken(t *testing.T, db *store.DB, name string) (string, store.TunnelToken) {
	t.Helper()
	raw, err := auth.NewToken()
	if err != nil {
		t.Fatalf("new token: %v", err)
	}
	token, err := db.CreateToken(context.Background(), name, raw)
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	return raw, token
}

func configureProxyDesktopIdentity(t *testing.T, relay *Relay, userID string) string {
	return configureProxyDesktopIdentityClaims(t, relay, userID, "profile tunnel", time.Now().Add(time.Hour))
}

func configureProxyDesktopIdentityClaims(t *testing.T, relay *Relay, userID, scope string, expiresAt time.Time) string {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate identity key: %v", err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		t.Fatalf("marshal identity key: %v", err)
	}
	publicPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})
	verifier, err := auth.NewSSOJWTVerifier(auth.SSOJWTConfig{Issuer: "https://sso.example.test", Audience: "tunnel-hub-server", PublicKeyPEM: string(publicPEM)})
	if err != nil {
		t.Fatalf("new identity verifier: %v", err)
	}
	relay.SetDesktopIdentityVerifier(verifier, false)
	header, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{
		"iss": "https://sso.example.test", "aud": "tunnel-hub-server", "sub": userID,
		"scope": scope, "iat": time.Now().Unix(), "exp": expiresAt.Unix(),
	})
	signed := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(rand.Reader, privateKey, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign identity JWT: %v", err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func runProxyAgent(ctx context.Context, relayURL, token string) {
	_ = RunAgent(ctx, config.AgentConfig{
		RelayURL:          "ws" + strings.TrimPrefix(relayURL, "http") + "/tunnel",
		Token:             token,
		ReconnectInterval: 50 * time.Millisecond,
	}, nil)
}

func publicRequestBody(t *testing.T, relayURL, host string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, relayURL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body)
}

func openProxyTestDB(t *testing.T) *store.DB {
	t.Helper()
	return dbtest.Open(t)
}

func waitForAgent(t *testing.T, manager *Manager) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if manager.Metrics().ActiveAgentCount > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("agent did not connect")
}

func waitForAgentToken(t *testing.T, manager *Manager, tokenID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, active := range manager.ActiveTunnels() {
			if active.Kind == ConnectionKindAgent && active.ConnectionID == tokenID {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("agent token %s did not connect", tokenID)
}

func waitForDesktopConnection(t *testing.T, manager *Manager, deviceKey string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := manager.ActiveFor(DesktopConnectionKey(deviceKey)); ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("desktop %s did not connect", deviceKey)
}
