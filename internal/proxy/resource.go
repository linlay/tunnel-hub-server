package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"

	"example.invalid/tunnel-hub-server/internal/store"
	"example.invalid/tunnel-hub-server/internal/tunnel"
)

type resourceReceipt struct {
	File, MimeType, ContentDisposition, DocumentKind, Revision, SHA256 string
	SizeBytes                                                          *int64
	Status                                                             int
}

func (p transferPayload) resourceInfo(data json.RawMessage) (resourceReceipt, bool) {
	var info resourceReceipt
	if json.Unmarshal(data, &info) != nil || info.File != p.File || info.SizeBytes == nil || *info.SizeBytes < 0 || info.DocumentKind == "" || info.Revision == "" {
		return info, false
	}
	if _, _, err := mime.ParseMediaType(info.MimeType); err != nil {
		return info, false
	}
	if info.ContentDisposition != "" || p.Download {
		kind, _, err := mime.ParseMediaType(info.ContentDisposition)
		if err != nil || p.Download && kind != "attachment" {
			return info, false
		}
	}
	return info, p.MetadataOnly || info.Status == 204 && len(info.SHA256) == 64
}

func (r *Relay) HandleResource(w http.ResponseWriter, req *http.Request) {
	if !isHostUnderBaseDomain(req.Host, r.DesktopBaseDomain) {
		http.NotFound(w, req)
		return
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		writeUploadError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	authToken := bearerToken(req.Header.Get("Authorization"))
	if authToken == "" {
		writeUploadError(w, http.StatusUnauthorized, "desktop token required")
		return
	}
	filePath, status, message := resourceFile(req)
	if status != http.StatusOK {
		writeUploadError(w, status, message)
		return
	}

	device, err := r.DB.GetDesktopDeviceByPublicHost(req.Context(), tunnel.NormalizeHost(req.Host))
	if errors.Is(err, store.ErrNotFound) {
		writeUploadError(w, http.StatusNotFound, "desktop not found")
		return
	}
	if err != nil {
		r.writeGatewayError(w, "desktop lookup failed", err)
		return
	}
	if _, ok := r.authorizeMobileAccount(w, req, device); !ok {
		return
	}
	req.Header.Del("X-Account-Authorization")

	payload := transferPayload{File: filePath, MetadataOnly: req.Method == "HEAD"}
	if req.URL.Query().Has("download") {
		payload.Download, err = strconv.ParseBool(req.URL.Query().Get("download"))
		if err != nil {
			writeUploadError(w, 400, "invalid download")
			return
		}
	}
	_, file, status, message := r.desktopTransfer(req, device, authToken, requestID(), payload, "")
	if status != 200 {
		writeUploadError(w, status, message)
		return
	}
	info := file.info
	var src *os.File
	if !payload.MetadataOnly {
		defer os.Remove(file.Path)
		src, err = os.Open(file.Path)
		if err != nil {
			writeUploadError(w, 502, "resource unavailable")
			return
		}
		defer src.Close()
		w.Header().Set("X-Content-SHA256", file.SHA256)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", info.MimeType)
	w.Header().Set("Content-Length", strconv.FormatInt(*info.SizeBytes, 10))
	w.Header().Set("X-Document-Kind", info.DocumentKind)
	w.Header().Set("X-Document-Revision", info.Revision)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	if info.ContentDisposition != "" {
		w.Header().Set("Content-Disposition", info.ContentDisposition)
	}
	w.WriteHeader(200)
	if src != nil {
		if _, err = io.CopyN(w, src, file.SizeBytes); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
}

func resourceFile(req *http.Request) (string, int, string) {
	values, ok := req.URL.Query()["file"]
	if !ok || len(values) != 1 {
		return "", http.StatusBadRequest, "file is required"
	}
	value := strings.TrimSpace(values[0])
	if value == "" {
		return "", http.StatusBadRequest, "file is required"
	}
	if strings.ContainsAny(value, "\x00\\") || path.IsAbs(value) {
		return "", http.StatusBadRequest, "file must be a safe relative path"
	}
	cleaned := path.Clean(value)
	if cleaned != value || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || !strings.Contains(cleaned, "/") {
		return "", http.StatusBadRequest, "file must be a chat-relative path"
	}
	return cleaned, http.StatusOK, ""
}
