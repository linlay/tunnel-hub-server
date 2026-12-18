package shareassets

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const PublicPathPrefix = "/assets/conversation-export/"
const TemplatePublicPath = PublicPathPrefix + "conversation.template.html"

const snapshotMarker = "__CONVERSATION_EXPORT_SNAPSHOT_JSON_V1__"
const assetOriginMarker = "__CONVERSATION_EXPORT_ASSET_ORIGIN__"
const localBrandIDMarker = "__CONVERSATION_EXPORT_LOCAL_BRAND_ID__"
const styleNonceMarker = "__CONVERSATION_EXPORT_STYLE_NONCE__"
const publicBrandMeta = `<meta name="conversation-export-public-brand" content="" />`
const canReshareMeta = `<meta name="conversation-export-can-reshare" content="" />`

var relativeAssetPath = regexp.MustCompile(`^(?:[A-Za-z0-9._-]+/)*[A-Za-z0-9._-]+$`)
var brandScheme = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
var reservedSchemes = map[string]bool{"http": true, "https": true, "javascript": true, "data": true, "vbscript": true, "file": true, "blob": true}

//go:embed files conversation.template.html conversation-assets.json
var embeddedFiles embed.FS

type assetManifest struct {
	Profile  string       `json:"profile"`
	AssetSet string       `json:"assetSet"`
	Build    *BuildSource `json:"build"`
	Files    []assetFile  `json:"files"`
}

type Bundle struct {
	brandIconPath        string
	brandIconDir         string
	assetPaths           map[string]bool
	managed              *templateStore
	observeResource      func(context.Context, string)
	assetSet             string
	template             []byte
	files                fs.FS
	fileServer           http.Handler
	htmlPreviewIntegrity string
}

func NewBundle() *Bundle {
	b, err := newEmbeddedBundle()
	if err != nil {
		panic(err)
	}
	return b
}

func newEmbeddedBundle() (*Bundle, error) {
	manifestBytes, err := embeddedFiles.ReadFile("conversation-assets.json")
	if err != nil {
		return nil, errors.New("conversation export manifest is unavailable: " + err.Error())
	}
	var manifest assetManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil ||
		manifest.Profile != "conversation-export-assets" ||
		!regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(manifest.AssetSet) ||
		len(manifest.Files) == 0 {
		return nil, errors.New("conversation export manifest is invalid")
	}
	template, err := embeddedFiles.ReadFile("conversation.template.html")
	if err != nil || bytes.Count(template, []byte(snapshotMarker)) != 1 ||
		bytes.Count(template, []byte(assetOriginMarker)) == 0 ||
		bytes.Count(template, []byte(localBrandIDMarker)) != 1 ||
		bytes.Count(template, []byte(canReshareMeta)) != 1 ||
		bytes.Count(template, []byte(styleNonceMarker)) != 2 {
		return nil, errors.New("conversation export template is invalid")
	}
	files, err := fs.Sub(embeddedFiles, "files")
	if err != nil {
		return nil, errors.New("conversation export assets are unavailable: " + err.Error())
	}
	var htmlPreviewIntegrity string
	for _, file := range manifest.Files {
		if !relativeAssetPath.MatchString(file.Path) {
			return nil, errors.New("conversation export manifest contains an invalid asset path")
		}
		info, statErr := fs.Stat(files, path.Join(manifest.AssetSet, file.Path))
		if statErr != nil || !info.Mode().IsRegular() {
			return nil, errors.New("conversation export manifest references a missing asset")
		}
		if file.Path == "html-preview-bootstrap.js" {
			body, readErr := fs.ReadFile(files, path.Join(manifest.AssetSet, file.Path))
			digest := sha512.Sum384(body)
			if readErr != nil || file.Integrity != "sha384-"+base64.StdEncoding.EncodeToString(digest[:]) {
				return nil, errors.New("conversation HTML bootstrap integrity mismatch")
			}
			htmlPreviewIntegrity = file.Integrity
		}
	}
	if htmlPreviewIntegrity == "" {
		return nil, errors.New("conversation HTML bootstrap is missing")
	}
	return &Bundle{
		assetSet:             manifest.AssetSet,
		template:             template,
		files:                files,
		fileServer:           http.StripPrefix(PublicPathPrefix, http.FileServer(http.FS(files))),
		htmlPreviewIntegrity: htmlPreviewIntegrity,
	}, nil
}

// RenderHTMLPreview returns only trusted bootstrap markup. User HTML is delivered
// once by the authenticated parent over a document-bound MessagePort.
func (b *Bundle) RenderHTMLPreview(shareOrigin, assetSet string) ([]byte, error) {
	var integrity string
	if assetSet == "" {
		// Existing unversioned runtimes all use the embedded bootstrap protocol.
		// Keep that compatibility shell stable instead of following current.
		assetSet, integrity = b.assetSet, b.htmlPreviewIntegrity
	} else {
		if !assetSetPattern.MatchString(assetSet) {
			return nil, ErrUnavailable
		}
		if b.managed != nil {
			b.managed.mu.RLock()
			version := b.managed.inventory[assetSet]
			stored := b.managed.bundles[assetSet]
			b.managed.mu.RUnlock()
			if version.Error != "" {
				return nil, ErrUnavailable
			}
			if stored != nil {
				integrity = stored.htmlPreviewIntegrity
			}
		}
		if integrity == "" {
			// Embedded historical sets have immutable files but may have no template.
			if b.files == nil {
				return nil, ErrUnavailable
			}
			body, err := fs.ReadFile(b.files, assetSet+"/html-preview-bootstrap.js")
			if err != nil {
				return nil, ErrUnavailable
			}
			integrity = fileIntegrity(body)
		}
	}
	origin, err := normalizedOrigin(shareOrigin)
	if err != nil {
		return nil, err
	}
	if !regexp.MustCompile(`^sha384-[A-Za-z0-9+/]{64}$`).MatchString(integrity) {
		return nil, ErrUnavailable
	}
	scriptURL := origin + PublicPathPrefix + assetSet + "/html-preview-bootstrap.js"
	return []byte(`<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="conversation-share-origin" content="` + html.EscapeString(origin) + `"><script defer src="` + html.EscapeString(scriptURL) + `" crossorigin="anonymous" integrity="` + html.EscapeString(integrity) + `"></script></head><body></body></html>`), nil
}

func NewHandler() http.Handler {
	return NewBundle()
}

func (b *Bundle) RenderVersion(snapshot []byte, assetOrigin, brandID, productName, productDownloadPageURL string, canReshare bool) ([]byte, string, error) {
	active, err := b.selected()
	if err != nil {
		return nil, "", err
	}
	html, err := active.render(snapshot, assetOrigin, brandID, productName, productDownloadPageURL, canReshare)
	return html, active.assetSet, err
}

func (b *Bundle) render(snapshot []byte, assetOrigin, brandID, productName, productDownloadPageURL string, canReshare bool) ([]byte, error) {
	if !json.Valid(snapshot) {
		return nil, errors.New("conversation snapshot is invalid")
	}
	var envelope struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(snapshot, &envelope); err != nil {
		return nil, err
	}
	if envelope.Version != 1 {
		return nil, errors.New("unsupported conversation snapshot version")
	}
	origin, err := normalizedOrigin(assetOrigin)
	if err != nil {
		return nil, err
	}
	var escaped bytes.Buffer
	json.HTMLEscape(&escaped, snapshot)
	template, err := templateWithStyleNonce(b.template)
	if err != nil {
		return nil, err
	}
	htmlBytes := bytes.Replace(template, []byte(snapshotMarker), escaped.Bytes(), 1)
	htmlBytes = bytes.Replace(htmlBytes, []byte(canReshareMeta),
		[]byte(`<meta name="conversation-export-can-reshare" content="`+strconv.FormatBool(canReshare)+`" />`), 1)
	htmlBytes = bytes.ReplaceAll(htmlBytes, []byte(assetOriginMarker), []byte(origin))
	if !validBrandID(brandID) || strings.TrimSpace(productName) == "" {
		return nil, errors.New("public share brand is invalid")
	}
	if bytes.Count(htmlBytes, []byte(publicBrandMeta)) != 1 {
		return nil, errors.New("public share brand placeholder is unavailable")
	}
	downloadPageURL, err := normalizedProductDownloadPageURL(productDownloadPageURL)
	if err != nil {
		return nil, err
	}
	brandJSON, err := json.Marshal(struct {
		ID              string `json:"id"`
		ProductName     string `json:"productName"`
		OpenScheme      string `json:"openScheme"`
		DownloadPageURL string `json:"downloadPageUrl,omitempty"`
	}{brandID, productName, brandID, downloadPageURL})
	if err != nil {
		return nil, err
	}
	brandMeta := `<meta name="conversation-export-public-brand" content="` + html.EscapeString(string(brandJSON)) + `" />`
	htmlBytes = bytes.Replace(htmlBytes, []byte(publicBrandMeta), []byte(brandMeta), 1)
	htmlBytes = bytes.Replace(htmlBytes, []byte(localBrandIDMarker), nil, 1)
	return htmlBytes, nil
}

func normalizedProductDownloadPageURL(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil {
		return "", errors.New("product download page URL is invalid")
	}
	hostname := strings.Trim(strings.ToLower(parsed.Hostname()), "[]")
	loopback := hostname == "localhost" || hostname == "127.0.0.1" || hostname == "::1"
	if parsed.Scheme != "https" && !(loopback && parsed.Scheme == "http") {
		return "", errors.New("product download page URL is invalid")
	}
	return parsed.String(), nil
}

func validBrandID(id string) bool {
	return brandScheme.MatchString(id) && !reservedSchemes[id]
}

// SetBrandIcon binds one public URL to the deployment's icon directory before serving.
func (b *Bundle) SetBrandIcon(brandID, resourceDir string) {
	if validBrandID(brandID) && filepath.IsAbs(resourceDir) {
		b.brandIconPath = PublicPathPrefix + "brand/" + brandID + "/icon.png"
		b.brandIconDir = filepath.Join(resourceDir, "brand-assets")
	}
}

func (b *Bundle) BrandIconURL() string {
	if b.brandIconDir == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(b.brandIconDir, "icon.png")); os.IsNotExist(err) {
		return ""
	}
	return b.brandIconPath
}

func (b *Bundle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if b.brandIconPath != "" && r.URL.EscapedPath() == b.brandIconPath {
		file, err := os.OpenInRoot(b.brandIconDir, "icon.png")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		// Last-Modified alone cannot distinguish replacements within one second.
		hash := sha512.New384()
		if _, err := io.Copy(hash, io.NewSectionReader(file, 0, info.Size())); err != nil {
			http.Error(w, "icon unavailable", http.StatusInternalServerError)
			return
		}
		setAssetHeaders(w.Header(), "image/png", "no-cache")
		w.Header().Set("ETag", `"`+base64.RawURLEncoding.EncodeToString(hash.Sum(nil))+`"`)
		http.ServeContent(w, r, "icon.png", info.ModTime(), file)
		return
	}
	if r.URL.Path == TemplatePublicPath {
		active, err := b.selected()
		if err != nil {
			http.Error(w, "conversation export template is unavailable", http.StatusServiceUnavailable)
			return
		}
		serveTemplate(w, r, active.template)
		return
	}
	relativePath := strings.TrimPrefix(r.URL.Path, PublicPathPrefix)
	assetSet, assetPath, found := strings.Cut(relativePath, "/")
	if relativePath == r.URL.Path || !found ||
		!assetSetPattern.MatchString(assetSet) ||
		assetPath != path.Clean(assetPath) || !relativeAssetPath.MatchString(assetPath) {
		http.NotFound(w, r)
		return
	}
	files, fileServer := b.files, b.fileServer
	var stored *Bundle
	if b.managed != nil {
		b.managed.mu.RLock()
		version, known := b.managed.inventory[assetSet]
		stored = b.managed.bundles[assetSet]
		b.managed.mu.RUnlock()
		if known && version.Error != "" {
			http.NotFound(w, r)
			return
		}
		if stored != nil {
			files, fileServer = stored.files, stored.fileServer
		}
	}
	if files == nil {
		http.NotFound(w, r)
		return
	}
	info, err := fs.Stat(files, relativePath)
	if err != nil || !info.Mode().IsRegular() {
		// A missing requested name is a normal 404; only a declared resource
		// missing from a managed package invalidates that version.
		if stored != nil && stored.assetPaths[assetPath] {
			s := b.managed
			s.mu.Lock()
			v := s.inventory[assetSet]
			v.CanActivate = false
			v.Error = "published resource unavailable"
			s.inventory[assetSet] = v
			delete(s.bundles, assetSet)
			if s.current == assetSet {
				s.active = nil
				s.err = ErrUnavailable
			}
			s.mu.Unlock()
		}
		http.NotFound(w, r)
		return
	}

	setAssetHeaders(w.Header(), assetContentType(relativePath), "public, max-age=31536000, immutable")
	response := &assetResponseWriter{ResponseWriter: w}
	fileServer.ServeHTTP(response, r)
	if r.Method == http.MethodGet && b.observeResource != nil && !response.failed &&
		(response.status == http.StatusOK || response.status == http.StatusPartialContent || response.status == http.StatusNotModified) {
		b.observeResource(r.Context(), assetSet)
	}
}

func setAssetHeaders(header http.Header, contentType, cacheControl string) {
	header.Set("Cache-Control", cacheControl)
	header.Set("Access-Control-Allow-Origin", "*")
	header.Set("Cross-Origin-Resource-Policy", "cross-origin")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Type", contentType)
}

func serveTemplate(w http.ResponseWriter, r *http.Request, template []byte) {
	template, err := templateWithStyleNonce(template)
	if err != nil {
		http.Error(w, "conversation export template is unavailable", http.StatusInternalServerError)
		return
	}
	setAssetHeaders(w.Header(), "text/html; charset=utf-8", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(template)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(template)
	}
}

func templateWithStyleNonce(template []byte) ([]byte, error) {
	if bytes.Count(template, []byte(styleNonceMarker)) != 2 {
		return nil, errors.New("conversation export style nonce placeholders are invalid")
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	nonce := base64.RawURLEncoding.EncodeToString(random[:])
	return bytes.ReplaceAll(template, []byte(styleNonceMarker), []byte(nonce)), nil
}

func normalizedOrigin(value string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil ||
		(parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Path != "" ||
		parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("conversation asset origin is invalid")
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

func assetContentType(filename string) string {
	switch strings.ToLower(path.Ext(filename)) {
	case ".js":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	case ".ttf":
		return "font/ttf"
	case ".txt":
		return "text/plain; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	default:
		return "application/octet-stream"
	}
}
