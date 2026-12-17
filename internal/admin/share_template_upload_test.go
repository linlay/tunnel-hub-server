package admin

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"example.invalid/tunnel-hub-server/internal/shareassets"
)

func templateUploadFixture(t *testing.T, root, change, commit string) ([]byte, string) {
	t.Helper()
	selected, err := os.ReadFile(filepath.Join(root, "current"))
	if err != nil {
		t.Fatal(err)
	}
	old := strings.TrimSpace(string(selected))
	base := filepath.Join(root, old)
	raw, err := os.ReadFile(filepath.Join(base, "conversation-assets.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err = json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	html, err := os.ReadFile(filepath.Join(base, "conversation.template.html"))
	if err != nil {
		t.Fatal(err)
	}
	normalized := strings.ReplaceAll(string(html), old, "__CONVERSATION_EXPORT_ASSET_SET__") + change
	digest := sha256.Sum256([]byte(normalized))
	records := []string{"conversation.template.html\x00" + hex.EncodeToString(digest[:]) + "\n"}
	for _, item := range manifest["files"].([]any) {
		f := item.(map[string]any)
		records = append(records, "assets/"+f["path"].(string)+"\x00"+f["sha256"].(string)+"\n")
	}
	sort.Strings(records)
	digest = sha256.Sum256([]byte("conversation-export-package\x00" + strings.Join(records, "")))
	id := hex.EncodeToString(digest[:])
	manifest["assetSet"] = id
	if commit != "" {
		manifest["build"] = map[string]any{"commit": commit, "dirty": true}
	}
	raw, _ = json.Marshal(manifest)
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	write := func(name string, data []byte) {
		w, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	write("conversation-assets.json", raw)
	write("conversation.template.html", []byte(strings.ReplaceAll(normalized, "__CONVERSATION_EXPORT_ASSET_SET__", id)))
	for _, item := range manifest["files"].([]any) {
		name := item.(map[string]any)["path"].(string)
		data, err := os.ReadFile(filepath.Join(base, "assets", old, name))
		if err != nil {
			t.Fatal(err)
		}
		write("assets/"+id+"/"+name, data)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), id
}
func templateWriteRequest(path string, data []byte) *http.Request {
	r := authedAdminRequest("POST", path, "")
	r.Body = io.NopCloser(bytes.NewReader(data))
	r.ContentLength = int64(len(data))
	r.Header.Set("Content-Type", "application/zip")
	r.Header.Set("X-Template-Action", "1")
	return r
}
func TestTemplateUploadActivateAndRecovery(t *testing.T) {
	server, _ := newAdminTestServer(t)
	resources := t.TempDir()
	root := filepath.Join(resources, "templates")
	bundle := shareassets.NewManagedBundle(root)
	bundle.SetBrandIcon("sample-a", resources)
	server.SetShareTemplates(bundle)
	initial := bundle.CurrentAssetSet()
	icon := testIconPNG(t, 128, 128)
	var etag, modified string
	for _, data := range [][]byte{testIconPNG(t, 32, 32), icon} {
		w := httptest.NewRecorder()
		server.ServeHTTP(w, iconRequest(data))
		if w.Code != 200 || bundle.CurrentAssetSet() != initial {
			t.Fatal(w.Code, w.Body.String())
		}
		req := httptest.NewRequest("GET", bundle.BrandIconURL(), nil)
		req.Header.Set("If-None-Match", etag)
		req.Header.Set("If-Modified-Since", modified)
		w = httptest.NewRecorder()
		bundle.ServeHTTP(w, req)
		etag, modified = w.Header().Get("ETag"), w.Header().Get("Last-Modified")
		if w.Code != 200 || etag == "" || modified == "" || !bytes.Equal(w.Body.Bytes(), data) {
			t.Fatal("replacement did not return the latest icon")
		}
	}
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	data, id := templateUploadFixture(t, root, "<!--new HTML-->", strings.Repeat("a", 40))
	w := httptest.NewRecorder()
	server.ServeHTTP(w, templateWriteRequest("/api/admin/share-templates/upload", data))
	if w.Code != 200 || bundle.CurrentAssetSet() != initial || !strings.Contains(w.Body.String(), id) {
		t.Fatal(w.Code, w.Body.String())
	}
	list := httptest.NewRecorder()
	server.ServeHTTP(list, authedAdminRequest("GET", "/api/admin/share-templates", ""))
	var response struct {
		Items []shareTemplateItem `json:"items"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if list.Code != 200 || len(response.Items) == 0 || response.Items[0].AssetSet != id || response.Items[0].Usage == nil || response.Items[0].Usage.ObservedSince == nil || response.Items[0].Current {
		t.Fatal("new upload must precede the active version using existing observation time", list.Body.String())
	}
	// Re-upload same bytes with different provenance, retaining the first record.
	second, same := templateUploadFixture(t, root, "<!--new HTML-->", strings.Repeat("b", 40))
	if same != id {
		t.Fatal("source changed identity")
	}
	w = httptest.NewRecorder()
	server.ServeHTTP(w, templateWriteRequest("/api/admin/share-templates/upload", second))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"alreadyExists":true`) {
		t.Fatal(w.Code, w.Body.String())
	}
	versions, _ := bundle.Versions()
	for _, v := range versions {
		if v.AssetSet == id && (v.Build == nil || v.Build.Commit == nil || *v.Build.Commit != strings.Repeat("a", 40)) {
			t.Fatal("lost first source")
		}
	}
	w = httptest.NewRecorder()
	server.ServeHTTP(w, templateWriteRequest("/api/admin/share-templates/"+id+"/activate", nil))
	if w.Code != 200 || bundle.CurrentAssetSet() != id {
		t.Fatal(w.Code, w.Body.String())
	}
	if err := os.WriteFile(filepath.Join(root, id, "conversation.template.html"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	bundle = shareassets.NewManagedBundle(root)
	bundle.SetBrandIcon("sample-a", resources)
	server.SetShareTemplates(bundle)
	w = httptest.NewRecorder()
	server.ServeHTTP(w, authedAdminRequest("GET", "/api/admin/share-templates", ""))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"error"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	server.ServeHTTP(w, templateWriteRequest("/api/admin/share-templates/"+initial+"/activate", nil))
	if w.Code != 200 || bundle.CurrentAssetSet() != initial {
		t.Fatal(w.Code, w.Body.String())
	}
	req := httptest.NewRequest("GET", bundle.BrandIconURL(), nil)
	req.Header.Set("If-None-Match", etag)
	w = httptest.NewRecorder()
	bundle.ServeHTTP(w, req)
	if w.Code != 304 || w.Body.Len() != 0 {
		t.Fatal("unchanged icon should survive template switch and reopen without retransmission")
	}
	if entries, err := os.ReadDir(filepath.Join(resources, "brand-assets")); err != nil || len(entries) != 1 || entries[0].Name() != "icon.png" {
		t.Fatal("unexpected icon directory", entries, err)
	}
	if entries, err := os.ReadDir(temp); err != nil || len(entries) != 0 {
		t.Fatal("temporary ZIP leak", entries, err)
	}
}
func TestTemplateWriteBoundaries(t *testing.T) {
	server, _ := newAdminTestServer(t)
	checkUpload := func(t *testing.T, r *http.Request, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: got %d, want %d: %s", r.URL.Path, w.Code, status, w.Body.String())
		}
	}
	root := t.TempDir()
	bundle := shareassets.NewManagedBundle(root)
	assets := t.TempDir()
	bundle.SetBrandIcon("sample-a", assets)
	icon := testIconPNG(t, 32, 32)
	server.SetShareTemplates(bundle)
	checkUpload(t, iconRequest(icon), 200)
	initial := bundle.CurrentAssetSet()
	for _, tc := range []struct {
		name   string
		status int
		mutate func(*http.Request)
	}{
		{"anonymous", 401, func(r *http.Request) { r.Header.Del("Authorization") }},
		{"missing-action", 403, func(r *http.Request) { r.Header.Del("X-Template-Action") }},
		{"cross-origin", 403, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }},
		{"forwarded-origin", 403, func(r *http.Request) {
			r.Header.Set("Origin", "https://evil.example")
			r.Header.Set("X-Forwarded-Host", "evil.example")
			r.Header.Set("X-Forwarded-Proto", "https")
		}},
		{"method", 405, func(r *http.Request) { r.Method = "GET" }},
		{"media", 415, func(r *http.Request) { r.Header.Set("Content-Type", "application/json") }},
		{"size", 413, func(r *http.Request) { r.ContentLength = shareassets.MaxUploadBytes + 1 }},
		{"query", 400, func(r *http.Request) { r.URL.RawQuery = "assetSet=other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, r := range []*http.Request{templateWriteRequest("/api/admin/share-templates/upload", nil), iconRequest(icon)} {
				tc.mutate(r)
				checkUpload(t, r, tc.status)
			}
		})
	}
	checkUpload(t, templateWriteRequest("/api/admin/share-templates/upload", []byte("bad")), 400)
	for _, bad := range [][]byte{[]byte("<svg/>"), icon[:len(icon)-5], append(bytes.Clone(icon), 0), testIconPNG(t, 1025, 1), testIconPNG(t, 1, 1025)} {
		checkUpload(t, iconRequest(bad), 400)
	}
	large := iconRequest(make([]byte, shareassets.MaxBrandIconBytes+1))
	large.ContentLength = -1
	checkUpload(t, large, 413)
	for _, id := range []string{strings.Repeat("f", 64), "bad"} {
		w := httptest.NewRecorder()
		server.ServeHTTP(w, templateWriteRequest("/api/admin/share-templates/"+id+"/activate", nil))
		if w.Code != 404 && w.Code != 405 {
			t.Fatal(w.Code)
		}
	}
	// Unknown-length bodies are limited during streaming too.
	r := templateWriteRequest("/api/admin/share-templates/upload", nil)
	r.ContentLength = -1
	r.Body = io.NopCloser(io.LimitReader(zeroReader{}, shareassets.MaxUploadBytes+1))
	checkUpload(t, r, 413)
	if bundle.CurrentAssetSet() != initial {
		t.Fatal("rejected request changed current")
	}
	if err := os.Chmod(root, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(root, 0700)
	if bundle.UploadEnabled() {
		t.Fatal("read-only root enabled")
	}
	valid, _ := templateUploadFixture(t, root, "", "")
	checkUpload(t, templateWriteRequest("/api/admin/share-templates/upload", valid), 503)
	dir, other := filepath.Join(assets, "brand-assets"), t.TempDir()
	if err := os.Symlink(dir, filepath.Join(other, "brand-assets")); err != nil {
		t.Fatal(err)
	}
	bundle.SetBrandIcon("sample-a", other)
	replacement := testIconPNG(t, 64, 64)
	checkUpload(t, iconRequest(replacement), 503)
	bundle.SetBrandIcon("sample-a", assets)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	checkUpload(t, iconRequest(replacement), 503)
	w := httptest.NewRecorder()
	bundle.ServeHTTP(w, httptest.NewRequest("GET", bundle.BrandIconURL(), nil))
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), icon) {
		t.Fatal("rejected upload changed existing icon")
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }
