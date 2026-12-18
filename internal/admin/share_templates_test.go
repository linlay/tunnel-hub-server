package admin

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.invalid/tunnel-hub-server/internal/shareassets"
)

func TestShareTemplateAPIAuthReadOnlyAndUnknownUsage(t *testing.T) {
	server, db := newAdminTestServer(t)
	bundle := shareassets.NewManagedBundle(t.TempDir())
	server.SetShareTemplates(bundle)
	current := bundle.CurrentAssetSet()
	versions, _ := bundle.Versions()
	if err := db.StartShareTemplateObservation(t.Context(), []string{current}, time.Now().Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	latest := versions[len(versions)-1].AssetSet // Highest hash must still sort before current.
	if err := db.StartShareTemplateObservation(t.Context(), []string{latest}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/admin/share-templates", "/api/admin/share-templates/" + current + "/shares"} {
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthorized=%d", rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, authedAdminRequest(http.MethodGet, "/api/admin/share-templates?days=7", ""))
	var response struct {
		Items []shareTemplateItem `json:"items"`
		Days  int                 `json:"days"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || response.Days != 7 || len(response.Items) != len(versions) || response.Items[0].AssetSet != latest || response.Items[1].AssetSet != current || response.Items[0].Usage == nil || response.Items[0].Usage.RenderCount != 0 || response.Items[2].Usage != nil || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("response=%s", rec.Body.String())
	}
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"POST", "/api/admin/share-templates", 405},
		{"DELETE", "/api/admin/share-templates/" + current, 405},
		{"GET", "/api/admin/share-templates?days=0", 400},
		{"GET", "/api/admin/share-templates?days=7&days=30", 400},
		{"GET", "/api/admin/share-templates?other=true", 400},
		{"GET", "/api/admin/share-templates/unknown/shares", 404},
		{"GET", "/api/admin/share-templates/" + current + "/shares", 200},
	} {
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, authedAdminRequest(tc.method, tc.path, ""))
		if rec.Code != tc.status {
			t.Fatalf("%s %s = %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, authedAdminRequest(http.MethodGet, "/api/admin/share-templates", ""))
	if rec.Code != 500 {
		t.Fatal("storage failure was represented as zero usage")
	}
}

func TestShareTemplatePageShellAndLocalSession(t *testing.T) {
	server, db := newAdminTestServer(t)
	server.Config.BrandID = "sample-a"
	server.SetShareTemplates(shareassets.NewManagedBundle(t.TempDir()))
	server.shareTemplates.SetBrandIcon(server.Config.BrandID, t.TempDir())
	for _, path := range []string{"/api/admin/share-templates/view", "/api/admin/share-templates/view/app.js", "/api/admin/share-templates/view/style.css"} {
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("shell=%d", rec.Code)
		}
		if strings.HasSuffix(path, "/view") && (!strings.Contains(rec.Body.String(), `id="upload-icon"`) ||
			!strings.Contains(rec.Header().Get("Content-Security-Policy"), "img-src 'self'")) {
			t.Fatal("missing icon upload or same-origin preview")
		}
	}
	if _, _, err := db.EnsureAdminUser(t.Context(), "admin", "secret"); err != nil {
		t.Fatal(err)
	}
	login := httptest.NewRecorder()
	server.ServeHTTP(login, httptest.NewRequest(http.MethodPost, "/api/admin/login", strings.NewReader(`{"username":"admin","password":"secret"}`)))
	if login.Code != 200 {
		t.Fatal(login.Body.String())
	}
	req := httptest.NewRequest(http.MethodGet, "/api/admin/share-templates", nil)
	req.AddCookie(login.Result().Cookies()[0])
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	var list struct{ BrandID, BrandIconURL string }
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &list) != nil || list.BrandID != server.Config.BrandID || list.BrandIconURL != "" {
		t.Fatalf("existing cookie auth failed: %s", rec.Body.String())
	}
	req = iconRequest(testIconPNG(t, 256, 256))
	req.Header.Del("Authorization")
	req.AddCookie(login.Result().Cookies()[0])
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"brandIconUrl":"/assets/conversation-export/brand/sample-a/icon.png"`) {
		t.Fatalf("icon upload with local session: %d %s", rec.Code, rec.Body.String())
	}
}

func testIconPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, image.NewRGBA(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func iconRequest(data []byte) *http.Request {
	req := templateWriteRequest("/api/admin/share-templates/brand-icon", data)
	req.Header.Set("Content-Type", "image/png")
	req.Header.Set("Origin", "http://"+req.Host)
	return req
}
