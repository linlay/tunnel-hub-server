package desktop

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
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"example.invalid/tunnel-hub-server/internal/auth"
	"example.invalid/tunnel-hub-server/internal/config"
	"example.invalid/tunnel-hub-server/internal/proxy"
	"example.invalid/tunnel-hub-server/internal/store"
	"example.invalid/tunnel-hub-server/internal/testutil/dbtest"
	"example.invalid/tunnel-hub-server/internal/tunnel"
	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

var (
	defaultPlatformCredential = platformFixture("local-test-device")
	defaultDesktopJWT         string
	defaultDesktopPrivateKey  *rsa.PrivateKey
)

func TestRegisterRequiresOfficialJWT(t *testing.T) {
	server, _ := newDesktopTestServer(t)
	rec := performRegister(t, server, desktopRegisterBody("mac-mini", "http://127.0.0.1:7082", false), "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing JWT status = %d, body = %s", rec.Code, rec.Body.String())
	}

	rec = performRegister(t, server, desktopRegisterBody("mac-mini", "http://127.0.0.1:7082", false), "register-secret")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("legacy secret status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestRegisterDesktopDeviceReturnsOnlyDeviceEndpoints(t *testing.T) {
	server, db := newDesktopTestServer(t)
	rec := performRegister(t, server, desktopRegisterBody("mac-mini", "", false), defaultDesktopJWT)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	response := decodeRegisterResponse(t, rec.Body)
	if response.DeviceID != "mac-mini" {
		t.Fatalf("deviceId = %q", response.DeviceID)
	}
	assertDesktopPublicHost(t, response.PublicHost, "mac-mini")
	if response.WebSocketURL != "wss://"+response.PublicHost+"/ws" {
		t.Fatalf("webSocketUrl = %q", response.WebSocketURL)
	}
	if response.RelayURL != "wss://hub.example.test/tunnel" {
		t.Fatalf("relayUrl = %q", response.RelayURL)
	}
	if _, err := db.GetRouteByHost(context.Background(), response.PublicHost); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("desktop registration should not create route, got %v", err)
	}
	device, err := db.GetDesktopDeviceByPublicHost(context.Background(), response.PublicHost)
	if err != nil {
		t.Fatalf("get desktop device: %v", err)
	}
	if device.DeviceID != response.DeviceID || device.OwnerUserID != "42" {
		t.Fatalf("unexpected desktop device: %+v", device)
	}
	tokens, err := db.ListTokens(context.Background())
	if err != nil || len(tokens) != 0 {
		t.Fatalf("desktop registration created tunnel tokens: tokens=%+v err=%v", tokens, err)
	}
}

func TestRegisterDesktopDeviceReturnsConfiguredRelayPublicURL(t *testing.T) {
	server, _ := newDesktopTestServer(t)
	server.Config.RelayPublicURL = "ws://127.0.0.1:11961/tunnel"
	rec := performRegister(t, server, desktopRegisterBody("mac-mini", "", false), defaultDesktopJWT)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	response := decodeRegisterResponse(t, rec.Body)
	if response.RelayURL != "ws://127.0.0.1:11961/tunnel" {
		t.Fatalf("relayUrl = %q", response.RelayURL)
	}
}

func TestRegisterDesktopDeviceAcceptsSSOJWT(t *testing.T) {
	privateKey, publicKeyPEM := testSSOJWTKey(t)
	server, db := newDesktopTestServerWithConfig(t, config.RelayConfig{
		PublicBaseDomain:        "hub.example.test",
		DesktopPublicBaseDomain: "m.example.test",
		WebAppPublicBaseDomain:  "example.test",
		SSOJWTIssuer:            "https://official.example.test",
		SSOJWTPublicKeyPEM:      publicKeyPEM,
		SSOJWTAudience:          "tunnel-hub-server",
	})
	token := signTestSSOJWT(t, privateKey, testSSOJWTClaims{
		Issuer:   "https://official.example.test",
		Audience: "tunnel-hub-server",
		UserID:   "42",
		Email:    "desktop@example.test",
		Role:     "user",
		Scope:    "profile tunnel",
		Expires:  time.Now().Add(time.Hour),
	})

	rec := performRegister(t, server, desktopRegisterBody("jwt-device", "", false), token)
	if rec.Code != http.StatusOK {
		t.Fatalf("JWT registration status = %d body = %s", rec.Code, rec.Body.String())
	}
	response := decodeRegisterResponse(t, rec.Body)
	assertDesktopPublicHost(t, response.PublicHost, "jwt-device")
	if _, err := db.GetDesktopDeviceByPublicHost(context.Background(), response.PublicHost); err != nil {
		t.Fatalf("get JWT registered desktop device: %v", err)
	}

	wrongAudienceToken := signTestSSOJWT(t, privateKey, testSSOJWTClaims{
		Issuer:   "https://official.example.test",
		Audience: "market-server",
		UserID:   "42",
		Email:    "desktop@example.test",
		Role:     "user",
		Scope:    "profile tunnel",
		Expires:  time.Now().Add(time.Hour),
	})
	rec = performRegister(t, server, desktopRegisterBody("jwt-denied", "http://127.0.0.1:7082", false), wrongAudienceToken)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong audience status = %d body = %s", rec.Code, rec.Body.String())
	}

	noScopeToken := signTestSSOJWT(t, privateKey, testSSOJWTClaims{
		Issuer:   "https://official.example.test",
		Audience: "tunnel-hub-server",
		UserID:   "42",
		Email:    "desktop@example.test",
		Role:     "user",
		Scope:    "profile market",
		Expires:  time.Now().Add(time.Hour),
	})
	rec = performRegister(t, server, desktopRegisterBody("jwt-no-scope", "http://127.0.0.1:7082", false), noScopeToken)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing scope status = %d body = %s", rec.Code, rec.Body.String())
	}
}

func TestRegisterDesktopDeviceAcceptsRelaxedSSOJWT(t *testing.T) {
	privateKey, publicKeyPEM := testSSOJWTKey(t)
	server, _ := newDesktopTestServerWithConfig(t, config.RelayConfig{
		PublicBaseDomain:        "hub.example.test",
		DesktopPublicBaseDomain: "m.example.test",
		WebAppPublicBaseDomain:  "example.test",
		SSOJWTIssuer:            "https://official.example.test",
		SSOJWTPublicKeyPEM:      publicKeyPEM,
		SSOJWTAudience:          "tunnel",
		SSOJWTAllowAnyAudience:  true,
		SSOJWTAllowMissingScope: true,
	})
	token := signTestSSOJWT(t, privateKey, testSSOJWTClaims{
		Issuer:   "https://official.example.test",
		Audience: "unrelated-client",
		UserID:   "external-user",
		Email:    "external@example.test",
		Expires:  time.Now().Add(time.Hour),
	})

	rec := performRegister(t, server, desktopRegisterBody("relaxed-jwt-device", "", false), token)
	if rec.Code != http.StatusOK {
		t.Fatalf("relaxed desktop JWT status = %d body = %s", rec.Code, rec.Body.String())
	}
}

func TestRegisterDesktopDeviceReusesExistingDevice(t *testing.T) {
	server, db := newDesktopTestServer(t)
	first := decodeRegisterResponse(t, performRegister(t, server, desktopRegisterBody("mac-mini", "", false), defaultDesktopJWT).Body)

	rec := performRegister(t, server, desktopRegisterBody("mac-mini", "", false), defaultDesktopJWT)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	second := decodeRegisterResponse(t, rec.Body)
	if second.PublicHost != first.PublicHost || second.DeviceID != first.DeviceID {
		t.Fatalf("registration was not idempotent: first=%+v second=%+v", first, second)
	}
	if _, err := db.GetRouteByHost(context.Background(), second.PublicHost); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("desktop registration should not create route, got %v", err)
	}
}

func TestRegisterDesktopDeviceRejectsLegacyFields(t *testing.T) {
	server, _ := newDesktopTestServer(t)
	firstBody := `{"deviceId":"mac-mini","deviceSecret":"old-secret","targetUrl":"http://127.0.0.1:7082","rotateToken":false}`
	rec := performRegister(t, server, firstBody, defaultDesktopJWT)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
}

func TestRegisterDesktopDeviceAllowsSameDeviceIDForDifferentOwners(t *testing.T) {
	server, db := newDesktopTestServer(t)
	first := decodeRegisterResponse(t, performRegister(t, server, desktopRegisterBody("mac-mini", "", false), defaultDesktopJWT).Body)
	otherOwnerJWT := signTestSSOJWT(t, defaultDesktopPrivateKey, testSSOJWTClaims{
		Issuer:   "https://official.example.test",
		Audience: "tunnel-hub-server",
		UserID:   "43",
		Email:    "other@example.test",
		Role:     "user",
		Scope:    "profile tunnel",
		Expires:  time.Now().Add(time.Hour),
	})

	rec := performRegister(t, server, desktopRegisterBody("mac-mini", "", false), otherOwnerJWT)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	second := decodeRegisterResponse(t, rec.Body)
	if second.PublicHost == first.PublicHost {
		t.Fatalf("different owner should get an independent registration: first=%+v second=%+v", first, second)
	}
	assertDesktopPublicHost(t, second.PublicHost, "mac-mini")
	if _, err := db.GetRouteByHost(context.Background(), first.PublicHost); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("first desktop registration should not create route, got %v", err)
	}
	if _, err := db.GetRouteByHost(context.Background(), second.PublicHost); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("second desktop registration should not create route, got %v", err)
	}
}

func TestRegisterDesktopDeviceRejectsRotateToken(t *testing.T) {
	server, db := newDesktopTestServer(t)
	first := decodeRegisterResponse(t, performRegister(t, server, desktopRegisterBody("mac-mini", "", false), defaultDesktopJWT).Body)

	rec := performRegister(t, server, `{"deviceId":"mac-mini","rotateToken":true}`, defaultDesktopJWT)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	device, err := db.GetDesktopDeviceByPublicHost(context.Background(), first.PublicHost)
	if err != nil {
		t.Fatalf("get desktop device: %v", err)
	}
	if device.DeviceID != first.DeviceID {
		t.Fatalf("device changed after rejected request: %+v", device)
	}
}

func TestRegisterDesktopWebAppCreatesWARoute(t *testing.T) {
	server, db := newDesktopTestServer(t)
	_ = decodeRegisterResponse(t, performRegister(t, server, desktopRegisterBody("mac-mini", "", false), defaultDesktopJWT).Body)

	rec := performRegisterWebApp(t, server, "mac-mini", "notes", `{"targetUrl":"http://127.0.0.1:5173","renew":true}`, defaultDesktopJWT)
	if rec.Code != http.StatusOK {
		t.Fatalf("webapp status = %d body = %s", rec.Code, rec.Body.String())
	}
	response := decodeWebAppResponse(t, rec.Body)
	if response.DeviceID != "mac-mini" || response.Name != "notes" {
		t.Fatalf("unexpected webapp response: %+v", response)
	}
	assertWebAppPublicHost(t, response.PublicHost)
	if response.PublicURL != "https://"+response.PublicHost || response.TargetURL != "http://127.0.0.1:5173" || !response.Active {
		t.Fatalf("unexpected webapp response fields: %+v", response)
	}
	joined, err := db.GetActiveDesktopWebAppRouteByHost(context.Background(), response.PublicHost)
	if err != nil {
		t.Fatalf("get webapp route: %v", err)
	}
	if joined.Route.TargetURL != "http://127.0.0.1:5173" || joined.Route.TokenID != "" {
		t.Fatalf("unexpected webapp route: %+v", joined.Route)
	}
	const path = "/api/desktop/devices/mac-mini/webapps/notes"
	read := accountAPI(t, server, "GET", path, defaultDesktopJWT, "")
	if read.Code != 200 || decodeWebAppResponse(t, read.Body).WebAppID != joined.WebApp.ID {
		t.Fatal("owner cannot read published WebApp", read.Code)
	}
	foreign := signTestSSOJWT(t, defaultDesktopPrivateKey, testSSOJWTClaims{Issuer: server.Config.SSOJWTIssuer, Audience: server.Config.SSOJWTAudience, UserID: "foreign", Scope: "tunnel", Expires: time.Now().Add(time.Hour)})
	for token, status := range map[string]int{"": 401, foreign: 404} {
		if out := accountAPI(t, server, "GET", path, token, ""); out.Code != status {
			t.Fatal("foreign lookup accepted", out.Code)
		}
	}
	if disabled := performRegisterWebApp(t, server, "mac-mini", "notes", `{"targetUrl":"http://127.0.0.1:5173","active":false}`, defaultDesktopJWT); disabled.Code != 200 {
		t.Fatal("disable", disabled.Code)
	}
	if out := accountAPI(t, server, "GET", path, defaultDesktopJWT, ""); out.Code != 404 {
		t.Fatal("read activated publication", out.Code)
	}
}

func TestRegisterDesktopWebAppRequiresTargetURL(t *testing.T) {
	server, _ := newDesktopTestServer(t)
	_ = decodeRegisterResponse(t, performRegister(t, server, desktopRegisterBody("mac-mini", "", false), defaultDesktopJWT).Body)

	rec := performRegisterWebApp(t, server, "mac-mini", "notes", `{}`, defaultDesktopJWT)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing target status = %d body = %s", rec.Code, rec.Body.String())
	}
}

func TestDesktopPublicHostIgnoresLegacyMRoute(t *testing.T) {
	server, db := newDesktopTestServer(t)
	_ = decodeRegisterResponse(t, performRegister(t, server, desktopRegisterBody("mac-mini", "", false), defaultDesktopJWT).Body)
	_, token := createDesktopTestAgentToken(t, db, "legacy")
	if _, err := db.CreateRoute(context.Background(), "legacy.m.example.test", "http://127.0.0.1:7083", true, token.ID); err != nil {
		t.Fatalf("create legacy desktop route: %v", err)
	}

	relay := proxy.NewRelay(db, proxy.NewManager(), nil, "example", "m.example.test", "example.test", 64<<20)
	publicServer := httptest.NewServer(http.HandlerFunc(relay.HandlePublic))
	defer publicServer.Close()

	req, err := http.NewRequest(http.MethodGet, publicServer.URL+"/ws", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Host = "legacy.m.example.test"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do public request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("legacy *.m route should be ignored, status = %d", resp.StatusCode)
	}
}

func TestDesktopPublicWebSocketOfflineReturnsGatewayError(t *testing.T) {
	server, db := newDesktopTestServer(t)
	registration := decodeRegisterResponse(t, performRegister(t, server, desktopRegisterBody("mac-mini", "", false), defaultDesktopJWT).Body)

	relay := proxy.NewRelay(db, proxy.NewManager(), nil, "example", "m.example.test", "example.test", 64<<20)
	relay.SetDesktopIdentityVerifier(server.ssoJWT, false)
	publicServer := httptest.NewServer(http.HandlerFunc(relay.HandlePublic))
	defer publicServer.Close()

	serverURL, err := url.Parse(publicServer.URL)
	if err != nil {
		t.Fatalf("parse public server url: %v", err)
	}
	publicWSURL := "ws://" + registration.PublicHost + ":" + serverURL.Port() + "/ws"
	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, serverURL.Host)
	}}
	client, resp, err := dialer.Dial(publicWSURL, http.Header{"X-Account-Authorization": []string{"Bearer " + defaultDesktopJWT}})
	if err == nil {
		_ = client.Close()
		t.Fatal("expected offline desktop dial to fail")
	}
	if resp == nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("offline status = %#v, err = %v", resp, err)
	}
}

func TestDesktopRegistrationTunnelWebSocketIntegration(t *testing.T) {
	db := openDesktopTestDB(t)
	manager := proxy.NewManager()
	cfg := desktopTestConfig(t)
	relay := proxy.NewRelay(db, manager, nil, "example", cfg.DesktopPublicBaseDomain, cfg.WebAppPublicBaseDomain, 64<<20)
	verifier := desktopTestVerifier(t, cfg)
	relay.SetDesktopIdentityVerifier(verifier, cfg.SSOJWTAllowMissingScope)
	desktopServer, err := NewServer(db, cfg, nil, verifier)
	if err != nil {
		t.Fatalf("new desktop server: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tunnel":
			relay.HandleTunnel(w, r)
		case strings.HasPrefix(r.URL.Path, "/api/desktop"):
			desktopServer.ServeHTTP(w, r)
		default:
			relay.HandlePublic(w, r)
		}
	}))
	defer server.Close()

	registration := postRegisterHTTP(t, server.URL, `{"deviceId":"mac-mini","deviceName":"Test Desktop","reactivate":true}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runFakeDesktopBroker(t, ctx, server.URL, defaultDesktopJWT)
	waitForDesktopDevice(t, manager, registration.DeviceID)

	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	publicWSURL := "ws://" + registration.PublicHost + ":" + serverURL.Port() + "/ws"
	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, serverURL.Host)
	}}
	client, resp, err := dialer.DialContext(ctx, publicWSURL, http.Header{
		"X-Account-Authorization": []string{"Bearer " + defaultDesktopJWT},
		"Sec-WebSocket-Protocol":  []string{"bearer.desktop-token"},
	})
	if err != nil {
		t.Fatalf("dial public desktop ws: %v", err)
	}
	defer client.Close()
	if resp == nil || resp.Header.Get("Sec-WebSocket-Protocol") != "bearer.desktop-token" {
		t.Fatalf("subprotocol was not negotiated through desktop broker: %#v", resp)
	}
	if err := client.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatalf("write public desktop ws: %v", err)
	}
	_, payload, err := client.ReadMessage()
	if err != nil {
		t.Fatalf("read public desktop ws: %v", err)
	}
	if string(payload) != "desktop:ping" {
		t.Fatalf("payload = %q", payload)
	}
}

func TestDesktopPublicWebSocketRejectsURLCredentials(t *testing.T) {
	_, server, registration := newDesktopRelayIntegrationServer(t)
	client, response, err := dialDesktopPublicWebSocket(t, t.Context(), server.URL, registration.PublicHost, "/ws?token=secret", nil)
	if err == nil {
		client.Close()
		t.Fatal("URL credential accepted")
	}
	if response == nil || response.StatusCode != 400 {
		t.Fatalf("URL credential status: %#v", response)
	}
}

func TestDesktopPublicWebSocketBearerSubprotocolMetadata(t *testing.T) {
	manager, server, registration := newDesktopRelayIntegrationServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runFakeDesktopBrokerWithHandler(t, ctx, server.URL, defaultDesktopJWT, func(t *testing.T, stream *yamux.Stream, request tunnel.StreamRequest) {
		t.Helper()
		if request.Payload == nil || request.Payload.AuthToken != "protocol-token" || request.Payload.Subprotocol != "bearer.protocol-token" {
			t.Errorf("desktop auth metadata = %#v", request.Payload)
			return
		}
		if request.Payload.Public == nil || request.Payload.Public.Path != "/ws" {
			t.Errorf("desktop public metadata = %#v", request.Payload.Public)
			return
		}
		_ = tunnel.WriteJSON(stream, tunnel.NewSuccessResponse(tunnel.NamespaceDesktop, tunnel.TypeDesktopWebSocketOpen, request.ID, &tunnel.StreamResponseData{
			StatusCode: http.StatusSwitchingProtocols,
			Headers:    http.Header{"Sec-WebSocket-Protocol": []string{"bearer.protocol-token"}},
		}))
	})
	waitForDesktopDevice(t, manager, registration.DeviceID)

	client, resp, err := dialDesktopPublicWebSocket(t, ctx, server.URL, registration.PublicHost, "/ws", http.Header{
		"Sec-WebSocket-Protocol": []string{"bearer.protocol-token"},
	})
	if err != nil {
		t.Fatalf("dial subprotocol desktop ws: %v", err)
	}
	defer client.Close()
	if resp == nil || resp.Header.Get("Sec-WebSocket-Protocol") != "bearer.protocol-token" {
		t.Fatalf("subprotocol response = %#v", resp)
	}
}

func TestDesktopPublicWebSocketNoTokenMapsDesktopError(t *testing.T) {
	manager, server, registration := newDesktopRelayIntegrationServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runFakeDesktopBrokerWithHandler(t, ctx, server.URL, defaultDesktopJWT, func(t *testing.T, stream *yamux.Stream, request tunnel.StreamRequest) {
		t.Helper()
		if request.Payload == nil || request.Payload.AuthToken != "" {
			t.Errorf("desktop auth metadata = %#v", request.Payload)
			return
		}
		_ = tunnel.WriteJSON(stream, tunnel.NewErrorResponse(tunnel.NamespaceDesktop, tunnel.TypeDesktopWebSocketOpen, request.ID, http.StatusUnauthorized, "auth failed"))
	})
	waitForDesktopDevice(t, manager, registration.DeviceID)

	client, resp, err := dialDesktopPublicWebSocket(t, ctx, server.URL, registration.PublicHost, "/ws", nil)
	if err == nil {
		_ = client.Close()
		t.Fatal("expected no-token desktop ws dial to fail")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no-token status = %#v, err = %v", resp, err)
	}
}

func mobileWebAppPublicHost(devicePublicHost string, port int) string {
	label, suffix, found := strings.Cut(devicePublicHost, ".")
	if !found {
		return ""
	}
	return fmt.Sprintf("%s-%d.%s", label, port, suffix)
}

func openMobileGatewayCookie(t *testing.T, baseURL, publicHost string) []*http.Cookie {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/mobile-session", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = publicHost
	req.Header.Set("Authorization", "Bearer "+defaultPlatformCredential.Token)
	req.Header.Set("X-Account-Authorization", "Bearer "+defaultDesktopJWT)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("gateway bootstrap status=%d", response.StatusCode)
	}
	cookies := response.Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].Value == defaultPlatformCredential.Token {
		t.Fatal("invalid opaque gateway cookie")
	}
	return cookies
}

func TestDesktopMobileWebAppHTTPIntegration(t *testing.T) {
	manager, server, registration := newDesktopRelayIntegrationServer(t)
	publicHost := mobileWebAppPublicHost(registration.PublicHost, 43210)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runFakeWebAppTunnelClient(t, ctx, server.URL, defaultDesktopJWT, func(t *testing.T, stream *yamux.Stream) {
		t.Helper()
		var request tunnel.StreamRequest
		if err := tunnel.ReadJSON(stream, &request); err != nil {
			t.Errorf("read mobile webapp request: %v", err)
			return
		}
		payload := request.Payload
		if request.NS != tunnel.NamespaceWebApp || request.Type != tunnel.TypeWebAppHTTPRequest || payload == nil {
			t.Errorf("mobile webapp request metadata = %#v", request)
			return
		}
		if payload.Source != "mobile" || payload.AuthToken != defaultPlatformCredential.Token {
			t.Errorf("mobile auth metadata = %#v", payload)
			return
		}
		if payload.Public == nil || payload.Public.Path != "/hello?source=m" {
			t.Errorf("mobile public metadata = %#v", payload.Public)
			return
		}
		if payload.Public.Headers.Get("Authorization") != "" {
			t.Errorf("authorization header leaked to webapp: %q", payload.Public.Headers.Get("Authorization"))
			return
		}
		if strings.Contains(payload.Public.Headers.Get("Cookie"), "example_mobile_session") {
			t.Errorf("mobile session cookie leaked to webapp: %q", payload.Public.Headers.Get("Cookie"))
			return
		}
		if payload.Public.Headers.Get("X-Forwarded-Host") != publicHost ||
			payload.Public.Headers.Get("X-Forwarded-Proto") != "https" ||
			payload.Public.Headers.Get("X-Forwarded-Prefix") != "" {
			t.Errorf("mobile forwarded headers = %#v", payload.Public.Headers)
			return
		}
		if payload.Upstream == nil || payload.Upstream.Host != "127.0.0.1" || payload.Upstream.Port != 43210 {
			t.Errorf("mobile upstream metadata = %#v", payload.Upstream)
			return
		}
		body := []byte("hello mobile webapp")
		if err := tunnel.WriteJSON(stream, tunnel.NewSuccessResponse(tunnel.NamespaceWebApp, tunnel.TypeWebAppHTTPRequest, request.ID, &tunnel.StreamResponseData{
			StatusCode: http.StatusOK,
			BodyLength: tunnel.Int64Ptr(int64(len(body))),
		})); err != nil {
			t.Errorf("write mobile webapp response: %v", err)
			return
		}
		if _, err := stream.Write(body); err != nil {
			t.Errorf("write mobile webapp body: %v", err)
		}
	})
	waitForDesktopDevice(t, manager, registration.DeviceID)

	cookies := openMobileGatewayCookie(t, server.URL, publicHost)
	req, err := http.NewRequest(http.MethodGet, server.URL+"/hello?source=m", nil)
	if err != nil {
		t.Fatalf("new authenticated mobile webapp request: %v", err)
	}
	req.Host = publicHost
	req.AddCookie(cookies[0])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do authenticated mobile webapp request: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read mobile webapp body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "hello mobile webapp" {
		t.Fatalf("mobile webapp response: status=%d body=%q", resp.StatusCode, string(body))
	}
}

func TestDesktopMobileWebAppRequiresToken(t *testing.T) {
	_, server, registration := newDesktopRelayIntegrationServer(t)
	req, err := http.NewRequest(http.MethodGet, server.URL+"/", nil)
	if err != nil {
		t.Fatalf("new mobile webapp request: %v", err)
	}
	req.Host = mobileWebAppPublicHost(registration.PublicHost, 43210)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do mobile webapp request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("mobile webapp status = %d, want %d", resp.StatusCode, http.StatusUnauthorized)
	}
}

func TestDesktopMobileWebAppUnknownLengthAndResponseHeaders(t *testing.T) {
	manager, server, registration := newDesktopRelayIntegrationServer(t)
	publicHost := mobileWebAppPublicHost(registration.PublicHost, 43210)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runFakeWebAppTunnelClient(t, ctx, server.URL, defaultDesktopJWT, func(t *testing.T, stream *yamux.Stream) {
		var request tunnel.StreamRequest
		if err := tunnel.ReadJSON(stream, &request); err != nil {
			t.Errorf("read mobile webapp request: %v", err)
			return
		}
		body := []byte("streamed mobile response")
		if err := tunnel.WriteJSON(stream, tunnel.NewSuccessResponse(tunnel.NamespaceWebApp, tunnel.TypeWebAppHTTPRequest, request.ID, &tunnel.StreamResponseData{
			StatusCode: http.StatusFound,
			Headers: http.Header{
				"Location":   []string{"http://127.0.0.1:43210/login?next=home"},
				"Set-Cookie": []string{"theme=dark; Path=/; HttpOnly"},
			},
			BodyLength: tunnel.Int64Ptr(tunnel.UnknownBodyLength),
		})); err != nil {
			t.Errorf("write mobile webapp response: %v", err)
			return
		}
		if _, err := stream.Write(body); err != nil {
			t.Errorf("write mobile webapp body: %v", err)
		}
	})
	waitForDesktopDevice(t, manager, registration.DeviceID)

	req, err := http.NewRequest(http.MethodGet, server.URL+"/start", nil)
	if err != nil {
		t.Fatalf("new mobile webapp request: %v", err)
	}
	req.Host = publicHost
	req.AddCookie(openMobileGatewayCookie(t, server.URL, publicHost)[0])
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do mobile webapp request: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read mobile webapp response: %v", err)
	}
	wantLocation := "https://" + publicHost + "/login?next=home"
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != wantLocation {
		t.Fatalf("mobile redirect: status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if string(body) != "streamed mobile response" {
		t.Fatalf("mobile streamed body = %q", body)
	}
	if cookie := resp.Header.Get("Set-Cookie"); !strings.Contains(cookie, "Path=/") {
		t.Fatalf("mobile cookie path = %q", cookie)
	}
}

func TestDesktopMobileWebAppWebSocketIntegration(t *testing.T) {
	manager, server, registration := newDesktopRelayIntegrationServer(t)
	publicHost := mobileWebAppPublicHost(registration.PublicHost, 43210)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runFakeWebAppTunnelClient(t, ctx, server.URL, defaultDesktopJWT, func(t *testing.T, stream *yamux.Stream) {
		var request tunnel.StreamRequest
		if err := tunnel.ReadJSON(stream, &request); err != nil {
			t.Errorf("read mobile webapp websocket request: %v", err)
			return
		}
		payload := request.Payload
		if request.Type != tunnel.TypeWebSocketConnect || payload == nil || payload.Source != "mobile" || payload.AuthToken != defaultPlatformCredential.Token {
			t.Errorf("mobile websocket metadata = %#v", request)
			return
		}
		if payload.Public == nil || payload.Public.Path != "/socket?room=1" || payload.Public.Headers.Get("Sec-WebSocket-Protocol") != "" {
			t.Errorf("mobile websocket public metadata = %#v", payload.Public)
			return
		}
		if payload.Upstream == nil || payload.Upstream.Port != 43210 || payload.Upstream.Scheme != "ws" {
			t.Errorf("mobile websocket upstream = %#v", payload.Upstream)
			return
		}
		if err := tunnel.WriteJSON(stream, tunnel.NewSuccessResponse(tunnel.NamespaceWebApp, tunnel.TypeWebSocketConnect, request.ID, &tunnel.StreamResponseData{
			StatusCode: http.StatusSwitchingProtocols,
		})); err != nil {
			t.Errorf("write mobile websocket response: %v", err)
			return
		}
		header, message, err := tunnel.ReadWSFrame(stream)
		if err != nil {
			t.Errorf("read mobile websocket frame: %v", err)
			return
		}
		if err := tunnel.WriteWSFrame(stream, header.Type, []byte("mobile:"+string(message))); err != nil {
			t.Errorf("write mobile websocket frame: %v", err)
		}
	})
	waitForDesktopDevice(t, manager, registration.DeviceID)

	client, _, err := dialDesktopPublicWebSocket(t, ctx, server.URL, publicHost, "/socket?room=1", http.Header{"Cookie": []string{openMobileGatewayCookie(t, server.URL, publicHost)[0].String()}})
	if err != nil {
		t.Fatalf("dial mobile webapp websocket: %v", err)
	}
	defer client.Close()
	if err := client.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatalf("write mobile webapp websocket: %v", err)
	}
	_, message, err := client.ReadMessage()
	if err != nil {
		t.Fatalf("read mobile webapp websocket: %v", err)
	}
	if string(message) != "mobile:ping" {
		t.Fatalf("mobile websocket message = %q", message)
	}
}

func TestDesktopMobileWebAppUnknownHostDoesNotSetSessionCookie(t *testing.T) {
	_, server, _ := newDesktopRelayIntegrationServer(t)
	req, err := http.NewRequest(http.MethodGet, server.URL+"/?token=paired-token", nil)
	if err != nil {
		t.Fatalf("new mobile webapp request: %v", err)
	}
	req.Host = "missing-43210.m.example.test"
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do mobile webapp request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || len(resp.Cookies()) != 0 {
		t.Fatalf("unknown mobile host: status=%d cookies=%#v", resp.StatusCode, resp.Cookies())
	}
}

func newWebAppRegistrationTestRelay(t *testing.T) (*store.DB, *proxy.Manager, *httptest.Server) {
	t.Helper()
	db := openDesktopTestDB(t)
	manager := proxy.NewManager()
	cfg := desktopTestConfig(t)
	relay := proxy.NewRelay(db, manager, nil, "example", cfg.DesktopPublicBaseDomain, cfg.WebAppPublicBaseDomain, 64<<20)
	verifier := desktopTestVerifier(t, cfg)
	relay.SetDesktopIdentityVerifier(verifier, cfg.SSOJWTAllowMissingScope)
	desktopServer, err := NewServer(db, cfg, nil, verifier)
	if err != nil {
		t.Fatalf("new desktop server: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tunnel":
			relay.HandleTunnel(w, r)
		case strings.HasPrefix(r.URL.Path, "/api/desktop"):
			desktopServer.ServeHTTP(w, r)
		default:
			relay.HandlePublic(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return db, manager, server
}

func TestDesktopRegistrationWebAppHTTPIntegration(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/hello?source=wa" {
			http.Error(w, "unexpected upstream path: "+r.URL.RequestURI(), http.StatusBadRequest)
			return
		}
		if r.Header.Get("X-Forwarded-Host") == "" {
			http.Error(w, "missing forwarded host", http.StatusBadRequest)
			return
		}
		w.Header().Set("X-WebApp", "ok")
		_, _ = w.Write([]byte("hello webapp"))
	}))
	defer upstream.Close()

	db, manager, server := newWebAppRegistrationTestRelay(t)

	registration := postRegisterHTTP(t, server.URL, desktopRegisterBody("mac-mini", "", false))
	webApp := postRegisterWebAppHTTP(t, server.URL, "mac-mini", "notes", `{"targetUrl":"`+upstream.URL+`","renew":true}`)

	assertOffline := func() {
		t.Helper()
		waitForDesktopOffline(t, manager)
		request, err := http.NewRequest(http.MethodGet, server.URL+"/hello?source=wa", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Host = webApp.PublicHost
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusBadGateway || strings.TrimSpace(string(body)) != "assigned desktop is offline" {
			t.Fatalf("offline response = %d %q", response.StatusCode, body)
		}
	}
	assertOffline()
	for cycle := 0; cycle < 2; cycle++ {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go runFakeWebAppTunnelClient(t, ctx, server.URL, defaultDesktopJWT, handleFakeWebAppHTTPStream)
		waitForDesktopDevice(t, manager, registration.DeviceID)

		req, err := http.NewRequest(http.MethodGet, server.URL+"/hello?source=wa", nil)
		if err != nil {
			t.Fatalf("new webapp request: %v", err)
		}
		req.Host = webApp.PublicHost
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do webapp request: %v", err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read webapp body: %v", err)
		}
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-WebApp") != "ok" || string(body) != "hello webapp" {
			t.Fatalf("unexpected webapp response: status=%d header=%q body=%q", resp.StatusCode, resp.Header.Get("X-WebApp"), string(body))
		}
		event := waitForTrafficEvent(t, db, "webapp", webApp.PublicHost, "http")
		if event.StatusCode != http.StatusOK || event.RouteID == "" || event.SessionID == "" || event.Path != "/hello?source=wa" || event.BytesIn != 0 || event.BytesOut != int64(len("hello webapp")) {
			t.Fatalf("unexpected http traffic event: %+v", event)
		}

		assertOffline()
	}
	stored, err := db.GetActiveDesktopWebAppRouteByHost(context.Background(), webApp.PublicHost)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Route.ID != webApp.RouteID || stored.Device.DeviceID != registration.DeviceID {
		t.Fatalf("reconnect changed the registered identity: %+v", stored)
	}
}

func TestDesktopRegistrationWebAppWebSocketIntegration(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/socket?room=1" {
			http.Error(w, "unexpected upstream path: "+r.URL.RequestURI(), http.StatusBadRequest)
			return
		}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Fatalf("upgrade upstream: %v", err)
		}
		defer ws.Close()
		messageType, payload, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("read upstream ws: %v", err)
		}
		if err := ws.WriteMessage(messageType, []byte("webapp:"+string(payload))); err != nil {
			t.Fatalf("write upstream ws: %v", err)
		}
	}))
	defer upstream.Close()

	db, manager, server := newWebAppRegistrationTestRelay(t)

	registration := postRegisterHTTP(t, server.URL, desktopRegisterBody("mac-mini", "", false))
	webApp := postRegisterWebAppHTTP(t, server.URL, "mac-mini", "chat", `{"targetUrl":"`+upstream.URL+`","renew":true}`)

	assertOffline := func() {
		t.Helper()
		waitForDesktopOffline(t, manager)
		_, response, err := dialDesktopPublicWebSocket(t, context.Background(), server.URL, webApp.PublicHost, "/socket?room=1", nil)
		if err == nil || response == nil {
			t.Fatalf("expected offline WebSocket rejection, response=%v err=%v", response, err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusBadGateway || strings.TrimSpace(string(body)) != "assigned desktop is offline" {
			t.Fatalf("offline response = %d %q", response.StatusCode, body)
		}
	}
	assertOffline()
	for cycle := 0; cycle < 2; cycle++ {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go runFakeWebAppTunnelClient(t, ctx, server.URL, defaultDesktopJWT, handleFakeWebAppWebSocketStream)
		waitForDesktopDevice(t, manager, registration.DeviceID)

		serverURL, err := url.Parse(server.URL)
		if err != nil {
			t.Fatalf("parse server url: %v", err)
		}
		publicWSURL := "ws://" + webApp.PublicHost + ":" + serverURL.Port() + "/socket?room=1"
		dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, serverURL.Host)
		}}
		client, _, err := dialer.DialContext(ctx, publicWSURL, nil)
		if err != nil {
			t.Fatalf("dial webapp ws: %v", err)
		}
		defer client.Close()
		if err := client.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
			t.Fatalf("write webapp ws: %v", err)
		}
		_, payload, err := client.ReadMessage()
		if err != nil {
			t.Fatalf("read webapp ws: %v", err)
		}
		if string(payload) != "webapp:ping" {
			t.Fatalf("payload = %q", payload)
		}
		if err := client.Close(); err != nil {
			t.Fatalf("close webapp ws: %v", err)
		}
		event := waitForTrafficEvent(t, db, "webapp", webApp.PublicHost, "websocket")
		if event.StatusCode != http.StatusSwitchingProtocols || event.RouteID == "" || event.SessionID == "" || event.Path != "/socket?room=1" || event.BytesIn != int64(len("ping")) || event.BytesOut != int64(len("webapp:ping")) {
			t.Fatalf("unexpected websocket traffic event: %+v", event)
		}

		assertOffline()
	}
	stored, err := db.GetActiveDesktopWebAppRouteByHost(context.Background(), webApp.PublicHost)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Route.ID != webApp.RouteID || stored.Device.DeviceID != registration.DeviceID {
		t.Fatalf("reconnect changed the registered identity: %+v", stored)
	}
}

func runFakeDesktopBroker(t *testing.T, ctx context.Context, relayURL, token string) {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(relayURL, "http")+"/tunnel", nil)
	if err != nil {
		t.Errorf("fake desktop dial: %v", err)
		return
	}
	defer ws.Close()
	open := map[string]any{
		"v": 1, "ns": "d", "frame": "request", "type": "tunnel.open", "id": "tun_test",
		"payload": map[string]any{
			"identityToken": token, "deviceId": "mac-mini", "client": "example-desktop",
			"capabilities":       []string{"desktop.websocket", "webapp.http", "webapp.websocket"},
			"platformCredential": platformFixture("local-mac"),
			"exposureExpiresAt":  time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano),
		},
	}
	if err := ws.WriteJSON(open); err != nil {
		t.Errorf("fake desktop write tunnel.open: %v", err)
		return
	}
	var openResponse tunnel.StreamResponse
	if err := ws.ReadJSON(&openResponse); err != nil {
		t.Errorf("fake desktop read tunnel.open response: %v", err)
		return
	}
	if openResponse.Frame != tunnel.FrameResponse || openResponse.Type != tunnel.TypeTunnelOpen || openResponse.Code != 0 || openResponse.Data == nil || openResponse.Data.Multiplex != "yamux" {
		t.Errorf("fake desktop tunnel.open response = %#v", openResponse)
		return
	}
	session, err := yamux.Client(tunnel.NewWebSocketNetConn(ws))
	if err != nil {
		t.Errorf("fake desktop yamux: %v", err)
		return
	}
	defer session.Close()
	stream, err := session.AcceptStream()
	if err != nil {
		t.Errorf("fake desktop accept stream: %v", err)
		return
	}
	defer stream.Close()
	var request tunnel.StreamRequest
	if err := tunnel.ReadJSON(stream, &request); err != nil {
		t.Errorf("fake desktop read request: %v", err)
		return
	}
	if request.V != tunnel.ProtocolVersion || request.NS != tunnel.NamespaceDesktop || request.Frame != tunnel.FrameRequest || request.Type != tunnel.TypeDesktopWebSocketOpen || request.Payload == nil {
		t.Errorf("desktop request metadata = %#v", request)
		return
	}
	if request.Payload.AuthToken != "desktop-token" || request.Payload.Subprotocol != "bearer.desktop-token" {
		t.Errorf("desktop auth metadata = %#v", request.Payload)
		return
	}
	if request.Payload.Public == nil || request.Payload.Public.Path != "/ws" {
		t.Errorf("request public path = %#v", request.Payload.Public)
		return
	}
	if request.Payload.Public.Headers.Get("Sec-WebSocket-Protocol") != "" {
		t.Errorf("websocket subprotocol header should be stripped, got %q", request.Payload.Public.Headers.Get("Sec-WebSocket-Protocol"))
		return
	}
	if err := tunnel.WriteJSON(stream, tunnel.NewSuccessResponse(tunnel.NamespaceDesktop, tunnel.TypeDesktopWebSocketOpen, request.ID, &tunnel.StreamResponseData{
		StatusCode: http.StatusSwitchingProtocols,
		Headers:    http.Header{"Sec-WebSocket-Protocol": []string{"bearer.desktop-token"}},
	})); err != nil {
		t.Errorf("fake desktop write response: %v", err)
		return
	}
	header, payload, err := tunnel.ReadWSFrame(stream)
	if err != nil {
		t.Errorf("fake desktop read frame: %v", err)
		return
	}
	if err := tunnel.WriteWSFrame(stream, header.Type, []byte("desktop:"+string(payload))); err != nil {
		t.Errorf("fake desktop write frame: %v", err)
	}
}

func runFakeDesktopBrokerWithHandler(t *testing.T, ctx context.Context, relayURL, token string, handler func(*testing.T, *yamux.Stream, tunnel.StreamRequest)) {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(relayURL, "http")+"/tunnel", nil)
	if err != nil {
		t.Errorf("fake desktop dial: %v", err)
		return
	}
	defer ws.Close()
	open := tunnel.NewStreamRequest(tunnel.NamespaceDesktop, tunnel.FrameRequest, tunnel.TypeTunnelOpen, "tun_test", &tunnel.StreamPayload{
		IdentityToken: token,
		DeviceID:      "mac-mini",
		Client:        "example-desktop",
		Capabilities: []string{
			"desktop.websocket",
		},
	})
	if err := ws.WriteJSON(open); err != nil {
		t.Errorf("fake desktop write tunnel.open: %v", err)
		return
	}
	var openResponse tunnel.StreamResponse
	if err := ws.ReadJSON(&openResponse); err != nil {
		t.Errorf("fake desktop read tunnel.open response: %v", err)
		return
	}
	if openResponse.Frame != tunnel.FrameResponse || openResponse.Type != tunnel.TypeTunnelOpen || openResponse.Code != 0 {
		t.Errorf("fake desktop tunnel.open response = %#v", openResponse)
		return
	}
	session, err := yamux.Client(tunnel.NewWebSocketNetConn(ws))
	if err != nil {
		t.Errorf("fake desktop yamux: %v", err)
		return
	}
	defer session.Close()
	stream, err := session.AcceptStream()
	if err != nil {
		t.Errorf("fake desktop accept stream: %v", err)
		return
	}
	defer stream.Close()
	var request tunnel.StreamRequest
	if err := tunnel.ReadJSON(stream, &request); err != nil {
		t.Errorf("fake desktop read request: %v", err)
		return
	}
	if request.V != tunnel.ProtocolVersion || request.NS != tunnel.NamespaceDesktop || request.Frame != tunnel.FrameRequest || request.Type != tunnel.TypeDesktopWebSocketOpen || request.Payload == nil {
		t.Errorf("desktop request metadata = %#v", request)
		return
	}
	handler(t, stream, request)
}

func runFakeWebAppTunnelClient(t *testing.T, ctx context.Context, relayURL, token string, handler func(*testing.T, *yamux.Stream)) {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(relayURL, "http")+"/tunnel", nil)
	if err != nil {
		t.Errorf("fake webapp desktop dial: %v", err)
		return
	}
	defer ws.Close()
	open := tunnel.NewStreamRequest(tunnel.NamespaceDesktop, tunnel.FrameRequest, tunnel.TypeTunnelOpen, "tun_test", &tunnel.StreamPayload{
		IdentityToken:      token,
		PlatformCredential: &defaultPlatformCredential,
		DeviceID:           "mac-mini",
		Client:             "example-desktop",
		Capabilities: []string{
			"webapp.http",
			"webapp.websocket",
		},
	})
	if err := ws.WriteJSON(open); err != nil {
		t.Errorf("fake webapp desktop write tunnel.open: %v", err)
		return
	}
	var openResponse tunnel.StreamResponse
	if err := ws.ReadJSON(&openResponse); err != nil {
		t.Errorf("fake webapp desktop read tunnel.open response: %v", err)
		return
	}
	if openResponse.Frame != tunnel.FrameResponse || openResponse.Type != tunnel.TypeTunnelOpen || openResponse.Code != 0 {
		t.Errorf("fake webapp desktop tunnel.open response = %#v", openResponse)
		return
	}
	session, err := yamux.Client(tunnel.NewWebSocketNetConn(ws))
	if err != nil {
		t.Errorf("fake webapp desktop yamux: %v", err)
		return
	}
	defer session.Close()
	stream, err := session.AcceptStream()
	if err != nil {
		t.Errorf("fake webapp desktop accept stream: %v", err)
		return
	}
	defer stream.Close()
	handler(t, stream)
}

func handleFakeWebAppHTTPStream(t *testing.T, stream *yamux.Stream) {
	t.Helper()
	var request tunnel.StreamRequest
	if err := tunnel.ReadJSON(stream, &request); err != nil {
		t.Errorf("fake webapp read request: %v", err)
		return
	}
	if request.V != tunnel.ProtocolVersion || request.NS != tunnel.NamespaceWebApp || request.Frame != tunnel.FrameRequest || request.Type != tunnel.TypeWebAppHTTPRequest || request.Payload == nil {
		t.Errorf("webapp http request metadata = %#v", request)
		return
	}
	if request.Public != nil || request.Upstream != nil || request.Route != nil {
		t.Errorf("webapp metadata should be nested under payload: %#v", request)
		return
	}
	if request.Payload.Route == nil || request.Payload.Route.PublicHost == "" || request.Payload.Route.ID == "" {
		t.Errorf("missing route metadata = %#v", request.Payload.Route)
		return
	}
	if request.Payload.Upstream == nil || request.Payload.Upstream.Scheme != "http" || request.Payload.Upstream.Port == 0 {
		t.Errorf("unexpected upstream metadata = %#v", request.Payload.Upstream)
		return
	}
	var body io.ReadCloser = http.NoBody
	if request.Payload.BodyLength != nil && *request.Payload.BodyLength > 0 {
		body = io.NopCloser(io.LimitReader(stream, *request.Payload.BodyLength))
	}
	outReq, err := http.NewRequest(request.Payload.Public.Method, fakeUpstreamURL(request.Payload.Upstream, request.Payload.Public.Path), body)
	if err != nil {
		_ = tunnel.WriteJSON(stream, tunnel.NewErrorResponse(tunnel.NamespaceWebApp, request.Type, request.ID, http.StatusBadGateway, err.Error()))
		return
	}
	outReq.Header = tunnel.StripHopHeaders(request.Payload.Public.Headers)
	outReq.Header.Set("X-Forwarded-Host", request.Payload.Public.Host)
	resp, err := http.DefaultClient.Do(outReq)
	if err != nil {
		_ = tunnel.WriteJSON(stream, tunnel.NewErrorResponse(tunnel.NamespaceWebApp, request.Type, request.ID, http.StatusBadGateway, err.Error()))
		return
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		_ = tunnel.WriteJSON(stream, tunnel.NewErrorResponse(tunnel.NamespaceWebApp, request.Type, request.ID, http.StatusBadGateway, err.Error()))
		return
	}
	if err := tunnel.WriteJSON(stream, tunnel.NewSuccessResponse(tunnel.NamespaceWebApp, tunnel.TypeWebAppHTTPRequest, request.ID, &tunnel.StreamResponseData{
		StatusCode: resp.StatusCode,
		Headers:    tunnel.StripHopHeaders(resp.Header),
		BodyLength: tunnel.Int64Ptr(int64(len(responseBody))),
	})); err != nil {
		t.Errorf("fake webapp write response: %v", err)
		return
	}
	if len(responseBody) > 0 {
		if _, err := stream.Write(responseBody); err != nil {
			t.Errorf("fake webapp write body: %v", err)
		}
	}
}

func handleFakeWebAppWebSocketStream(t *testing.T, stream *yamux.Stream) {
	t.Helper()
	var request tunnel.StreamRequest
	if err := tunnel.ReadJSON(stream, &request); err != nil {
		t.Errorf("fake webapp ws read request: %v", err)
		return
	}
	if request.V != tunnel.ProtocolVersion || request.NS != tunnel.NamespaceWebApp || request.Frame != tunnel.FrameRequest || request.Type != tunnel.TypeWebSocketConnect || request.Payload == nil {
		t.Errorf("webapp websocket request metadata = %#v", request)
		return
	}
	if request.Public != nil || request.Upstream != nil || request.Route != nil {
		t.Errorf("webapp websocket metadata should be nested under payload: %#v", request)
		return
	}
	if request.Payload.Upstream == nil || request.Payload.Upstream.Scheme != "ws" || request.Payload.Upstream.Port == 0 {
		t.Errorf("unexpected websocket upstream metadata = %#v", request.Payload.Upstream)
		return
	}
	localWS, _, err := websocket.DefaultDialer.Dial(fakeUpstreamURL(request.Payload.Upstream, request.Payload.Public.Path), tunnel.StripWebSocketDialHeaders(request.Payload.Public.Headers))
	if err != nil {
		_ = tunnel.WriteJSON(stream, tunnel.NewErrorResponse(tunnel.NamespaceWebApp, request.Type, request.ID, http.StatusBadGateway, err.Error()))
		return
	}
	defer localWS.Close()
	if err := tunnel.WriteJSON(stream, tunnel.NewSuccessResponse(tunnel.NamespaceWebApp, tunnel.TypeWebSocketConnect, request.ID, &tunnel.StreamResponseData{
		StatusCode: http.StatusSwitchingProtocols,
	})); err != nil {
		t.Errorf("fake webapp ws write response: %v", err)
		return
	}
	errs := make(chan error, 2)
	go func() { errs <- tunnel.CopyWebSocketToFrames(localWS, stream) }()
	go func() { errs <- tunnel.CopyFramesToWebSocket(stream, localWS) }()
	<-errs
}

func fakeUpstreamURL(upstream *tunnel.UpstreamTarget, publicPath string) string {
	requestURL, err := url.Parse(publicPath)
	if err != nil {
		requestURL = &url.URL{Path: "/"}
	}
	basePath := strings.TrimRight(upstream.BasePath, "/")
	requestPath := "/" + strings.TrimLeft(requestURL.Path, "/")
	if requestPath == "/" {
		requestPath = ""
	}
	target := url.URL{
		Scheme:   upstream.Scheme,
		Host:     net.JoinHostPort(upstream.Host, fmt.Sprintf("%d", upstream.Port)),
		Path:     basePath + requestPath,
		RawQuery: requestURL.RawQuery,
	}
	if target.Path == "" {
		target.Path = "/"
	}
	return target.String()
}

func newDesktopRelayIntegrationServer(t *testing.T) (*proxy.Manager, *httptest.Server, registerResponse) {
	t.Helper()
	db := openDesktopTestDB(t)
	manager := proxy.NewManager()
	cfg := desktopTestConfig(t)
	relay := proxy.NewRelay(db, manager, nil, "example", cfg.DesktopPublicBaseDomain, cfg.WebAppPublicBaseDomain, 64<<20)
	verifier := desktopTestVerifier(t, cfg)
	relay.SetDesktopIdentityVerifier(verifier, cfg.SSOJWTAllowMissingScope)
	desktopServer, err := NewServer(db, cfg, nil, verifier)
	if err != nil {
		t.Fatalf("new desktop server: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tunnel":
			relay.HandleTunnel(w, r)
		case strings.HasPrefix(r.URL.Path, "/api/desktop"):
			desktopServer.ServeHTTP(w, r)
		default:
			relay.HandlePublic(w, r)
		}
	}))
	t.Cleanup(server.Close)
	registration := postRegisterHTTP(t, server.URL, desktopRegisterBody("mac-mini", "", false))
	return manager, server, registration
}

func dialDesktopPublicWebSocket(t *testing.T, ctx context.Context, relayURL, publicHost, path string, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	serverURL, err := url.Parse(relayURL)
	if err != nil {
		t.Fatalf("parse relay url: %v", err)
	}
	if path == "" {
		path = "/ws"
	}
	publicWSURL := "ws://" + publicHost + ":" + serverURL.Port() + path
	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, serverURL.Host)
	}}
	if header == nil {
		header = make(http.Header)
	}
	if _, present := header["X-Account-Authorization"]; !present {
		header.Set("X-Account-Authorization", "Bearer "+defaultDesktopJWT)
	}
	return dialer.DialContext(ctx, publicWSURL, header)
}

func newDesktopTestServer(t *testing.T) (*Server, *store.DB) {
	t.Helper()
	return newDesktopTestServerWithConfig(t, desktopTestConfig(t))
}

func newDesktopTestServerWithConfig(t *testing.T, cfg config.RelayConfig) (*Server, *store.DB) {
	t.Helper()
	db := openDesktopTestDB(t)
	server, err := NewServer(db, cfg, nil, desktopTestVerifier(t, cfg))
	if err != nil {
		t.Fatalf("new desktop server: %v", err)
	}
	server.SetConversationShareRenderer(testConversationShareRenderer{})
	return server, db
}

type testConversationShareRenderer struct{}

func (testConversationShareRenderer) RenderVersion(snapshot []byte, _, _, _, _ string, _ bool) ([]byte, string, error) {
	return append([]byte(nil), snapshot...), "fixture-version", nil
}

func desktopTestVerifier(t *testing.T, cfg config.RelayConfig) *auth.SSOJWTVerifier {
	t.Helper()
	verifier, err := auth.NewSSOJWTVerifier(auth.SSOJWTConfig{
		Issuer: cfg.SSOJWTIssuer, Audience: cfg.SSOJWTAudience, UserIDClaim: cfg.SSOJWTUserIDClaim,
		AllowAnyAudience: cfg.SSOJWTAllowAnyAudience, PublicKeyFile: cfg.SSOJWTPublicKeyFile, PublicKeyPEM: cfg.SSOJWTPublicKeyPEM,
	})
	if err != nil {
		t.Fatalf("new SSO verifier: %v", err)
	}
	return verifier
}

func openDesktopTestDB(t *testing.T) *store.DB {
	t.Helper()
	return dbtest.Open(t)
}

func createDesktopTestAgentToken(t *testing.T, db *store.DB, name string) (string, store.TunnelToken) {
	t.Helper()
	raw := "zt_test_" + name
	token, err := db.CreateToken(context.Background(), name, raw)
	if err != nil {
		t.Fatalf("create agent token: %v", err)
	}
	return raw, token
}

func desktopTestConfig(t *testing.T) config.RelayConfig {
	t.Helper()
	privateKey, publicKeyPEM := testSSOJWTKey(t)
	defaultDesktopPrivateKey = privateKey
	defaultDesktopJWT = signTestSSOJWT(t, privateKey, testSSOJWTClaims{
		Issuer:   "https://official.example.test",
		Audience: "tunnel-hub-server",
		UserID:   "42",
		Email:    "desktop@example.test",
		Role:     "user",
		Scope:    "profile tunnel",
		Expires:  time.Now().Add(time.Hour),
	})
	return config.RelayConfig{
		ShareLimits:                  config.ConversationShareLimits{MaxSnapshotBytes: maxConversationSnapshotBytes, MaxResourceBytes: 1024},
		PublicBaseDomain:             "hub.example.test",
		DesktopPublicBaseDomain:      "m.example.test",
		WebAppPublicBaseDomain:       "example.test",
		SSOJWTIssuer:                 "https://official.example.test",
		SSOJWTPublicKeyPEM:           publicKeyPEM,
		SSOJWTAudience:               "tunnel-hub-server",
		ConversationShareResourceDir: t.TempDir(),
	}
}

func assertDesktopPublicHost(t *testing.T, publicHost, deviceID string) {
	t.Helper()
	assertGeneratedPublicHost(t, publicHost, "m.example.test", deviceID)
}

func assertWebAppPublicHost(t *testing.T, publicHost string) {
	t.Helper()
	suffix := "-wa.example.test"
	if !strings.HasSuffix(publicHost, suffix) {
		t.Fatalf("publicHost = %q, want *%s", publicHost, suffix)
	}
	label := strings.TrimSuffix(publicHost, suffix)
	if len(label) != 13 {
		t.Fatalf("publicHost label = %q, want 13 characters", label)
	}
	if !isLowercaseBase32Label(label) {
		t.Fatalf("publicHost label = %q, want lowercase base32 [a-z2-7]+", label)
	}
}

func assertGeneratedPublicHost(t *testing.T, publicHost, baseDomain, forbiddenFragment string) {
	t.Helper()
	suffix := "." + baseDomain
	if !strings.HasSuffix(publicHost, suffix) {
		t.Fatalf("publicHost = %q, want *%s", publicHost, suffix)
	}
	if forbiddenFragment != "" && strings.Contains(publicHost, forbiddenFragment) {
		t.Fatalf("publicHost %q should not contain %q", publicHost, forbiddenFragment)
	}
	label := strings.TrimSuffix(publicHost, suffix)
	if len(label) != 13 {
		t.Fatalf("publicHost label = %q, want 13 characters", label)
	}
	if !isLowercaseBase32Label(label) {
		t.Fatalf("publicHost label = %q, want lowercase base32 [a-z2-7]+", label)
	}
}

func isLowercaseBase32Label(label string) bool {
	if label == "" {
		return false
	}
	for _, ch := range label {
		if (ch >= 'a' && ch <= 'z') || (ch >= '2' && ch <= '7') {
			continue
		}
		return false
	}
	return true
}

func performRegister(t *testing.T, server *Server, body string, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, registerPath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	return rec
}

func performRegisterWebApp(t *testing.T, server *Server, deviceID, name, body string, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/desktop/devices/"+deviceID+"/webapps/"+name, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	return rec
}

type testSSOJWTClaims struct {
	SessionStartedAtMS int64
	Issuer             string
	Audience           string
	UserID             string
	Email              string
	Role               string
	Scope              string
	Issued             time.Time
	Expires            time.Time
}

func testSSOJWTKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	publicKeyDER, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	publicKeyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "PUBLIC KEY",
		Bytes: publicKeyDER,
	})
	return privateKey, string(publicKeyPEM)
}

func signTestSSOJWT(t *testing.T, privateKey *rsa.PrivateKey, claims testSSOJWTClaims) string {
	t.Helper()
	if claims.Issued.IsZero() {
		claims.Issued = time.Now()
	}
	headerJSON, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": "test-key"})
	payload := map[string]any{
		"session_started_at_ms": claims.SessionStartedAtMS,
		"iss":                   claims.Issuer,
		"sub":                   claims.UserID,
		"aud":                   claims.Audience,
		"iat":                   claims.Issued.Unix(),
		"exp":                   claims.Expires.Unix(),
		"jti":                   "test-jti",
		"user_id":               claims.UserID,
		"email":                 claims.Email,
		"name":                  "Desktop User",
		"role":                  claims.Role,
		"scope":                 claims.Scope,
	}
	if claims.SessionStartedAtMS == 0 {
		delete(payload, "session_started_at_ms")
	}
	claimsJSON, _ := json.Marshal(payload)
	headerPart := base64.RawURLEncoding.EncodeToString(headerJSON)
	payloadPart := base64.RawURLEncoding.EncodeToString(claimsJSON)
	signedValue := headerPart + "." + payloadPart
	digest := sha256.Sum256([]byte(signedValue))
	signature, err := rsa.SignPKCS1v15(rand.Reader, privateKey, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign JWT: %v", err)
	}
	return signedValue + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func postRegisterHTTP(t *testing.T, baseURL, body string) registerResponse {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+registerPath, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+defaultDesktopJWT)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post register: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		t.Fatalf("register status = %d, body = %s", resp.StatusCode, string(payload))
	}
	return decodeRegisterResponse(t, resp.Body)
}

func postRegisterWebAppHTTP(t *testing.T, baseURL, deviceID, name, body string) webAppResponse {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, baseURL+"/api/desktop/devices/"+deviceID+"/webapps/"+name, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new webapp request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+defaultDesktopJWT)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("put webapp: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		t.Fatalf("webapp status = %d, body = %s", resp.StatusCode, string(payload))
	}
	return decodeWebAppResponse(t, resp.Body)
}

func decodeRegisterResponse(t *testing.T, body io.Reader) registerResponse {
	t.Helper()
	var response registerResponse
	if err := json.NewDecoder(body).Decode(&response); err != nil {
		t.Fatalf("decode register response: %v", err)
	}
	return response
}

func decodeWebAppResponse(t *testing.T, body io.Reader) webAppResponse {
	t.Helper()
	var response webAppResponse
	if err := json.NewDecoder(body).Decode(&response); err != nil {
		t.Fatalf("decode webapp response: %v", err)
	}
	return response
}

func desktopRegisterBody(deviceID, targetURL string, rotateToken bool) string {
	return `{"deviceId":"` + deviceID + `","deviceName":"Test Desktop"}`
}

func waitForDesktopDevice(t *testing.T, manager *proxy.Manager, deviceID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, active := range manager.ActiveTunnels() {
			if active.Kind == proxy.ConnectionKindDesktop && active.ConnectionID != "" {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("desktop device %s did not connect", deviceID)
}

func waitForDesktopOffline(t *testing.T, manager *proxy.Manager) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if manager.Metrics().ActiveDesktopCount == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("desktop connection did not go offline")
}

func waitForTrafficEvent(t *testing.T, db *store.DB, objectType, publicHost, kind string) store.TrafficEvent {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		events, err := db.ListTrafficEvents(context.Background(), 20, objectType, publicHost)
		if err != nil {
			t.Fatalf("list traffic events: %v", err)
		}
		for _, event := range events {
			if event.PublicHost == publicHost && event.Kind == kind {
				return event
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("traffic event objectType=%s publicHost=%s kind=%s not recorded", objectType, publicHost, kind)
	return store.TrafficEvent{}
}

func (testConversationShareRenderer) RenderHTMLPreview(_, _ string) ([]byte, error) {
	return []byte(`<script src="/html-preview-bootstrap.js"></script>`), nil
}
