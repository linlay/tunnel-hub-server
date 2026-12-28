package proxy

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"example.invalid/tunnel-hub-server/internal/store"
	"example.invalid/tunnel-hub-server/internal/tunnel"
)

const (
	maxAgentPlatformUploadBody = 100 << 20
	maxUploadFieldBytes        = 64 << 10
)

type parsedUploadRequest struct {
	ChatID    string
	RequestID string
	FileName  string
	MimeType  string
	SizeBytes int64
	SHA256    string
	Path      string
}

type desktopUploadTicket struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Name      string `json:"name"`
	MimeType  string `json:"mimeType"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256"`
	URL       string `json:"url"`
}

func (r *Relay) HandleUpload(w http.ResponseWriter, req *http.Request) {
	if !isHostUnderBaseDomain(req.Host, r.DesktopBaseDomain) {
		http.NotFound(w, req)
		return
	}
	if req.Method != http.MethodPost {
		writeUploadError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	authToken := bearerToken(req.Header.Get("Authorization"))
	if authToken == "" {
		writeUploadError(w, http.StatusUnauthorized, "desktop token required")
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

	parsed, status, message := r.parseUploadMultipart(w, req)
	if parsed.Path != "" {
		defer os.Remove(parsed.Path)
	}
	if status != http.StatusOK {
		writeUploadError(w, status, message)
		return
	}

	uploadID, err := randomUploadToken("hub_upload_")
	if err != nil {
		r.writeGatewayError(w, "create upload id failed", err)
		return
	}
	if parsed.RequestID == "" {
		parsed.RequestID = uploadID
	}
	payload := transferPayload{ChatID: parsed.ChatID, RequestID: parsed.RequestID, Upload: &desktopUploadTicket{
		ID: uploadID, Type: "file", Name: parsed.FileName, MimeType: parsed.MimeType, SizeBytes: parsed.SizeBytes, SHA256: parsed.SHA256,
	}}
	data, _, status, message := r.desktopTransfer(req, device, authToken, parsed.RequestID, payload, parsed.Path)
	if status != 200 {
		writeUploadError(w, status, message)
		return
	}
	writeUploadRawJSON(w, 200, data)
}

func (p transferPayload) validUpload(data json.RawMessage) bool {
	var result struct {
		RequestID, ChatID string
		Upload            struct {
			ID, Name, URL, SHA256 string
			SizeBytes             *int64
		}
	}
	if json.Unmarshal(data, &result) != nil || result.RequestID != p.RequestID || result.ChatID != p.ChatID {
		return false
	}
	u := result.Upload
	return u.ID != "" && u.Name == p.Upload.Name && validUploadAlias(u.URL, u.Name) && u.SizeBytes != nil && *u.SizeBytes == p.Upload.SizeBytes && strings.EqualFold(u.SHA256, p.Upload.SHA256)
}

func validUploadAlias(alias, name string) bool {
	if alias == "@chat/"+name {
		return true
	}
	parts := strings.Split(alias, "/")
	return len(parts) == 4 && parts[0] == "@chat" && parts[1] == "references" && parts[3] == name && len(parts[2]) == 34 && strings.HasPrefix(parts[2], "u-") && strings.Trim(parts[2][2:], "0123456789abcdef") == ""
}

func (r *Relay) parseUploadMultipart(w http.ResponseWriter, req *http.Request) (parsedUploadRequest, int, string) {
	req.Body = http.MaxBytesReader(w, req.Body, r.transferLimit())
	reader, err := req.MultipartReader()
	if err != nil {
		return parsedUploadRequest{}, http.StatusBadRequest, "invalid multipart form"
	}

	var out parsedUploadRequest
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, uploadReadErrorStatus(err), "invalid multipart form"
		}
		name := part.FormName()
		switch name {
		case "chatId":
			value, status, message := readUploadField(part)
			if status != http.StatusOK {
				_ = part.Close()
				return out, status, message
			}
			out.ChatID = value
		case "requestId":
			value, status, message := readUploadField(part)
			if status != http.StatusOK {
				_ = part.Close()
				return out, status, message
			}
			out.RequestID = value
		case "publicHost":
			_ = part.Close()
			return out, http.StatusBadRequest, "publicHost form field is not allowed"
		case "file":
			if out.Path != "" {
				_ = part.Close()
				return out, http.StatusBadRequest, "only one file is supported"
			}
			name := sanitizeUploadFileName(part.FileName())
			if name == "" {
				part.Close()
				return out, 400, "file name is required"
			}
			file, status, message := stageTransfer(part)
			_ = part.Close()
			if status != http.StatusOK {
				return out, status, message
			}
			out.FileName = name
			out.MimeType = strings.TrimSpace(part.Header.Get("Content-Type"))
			if out.MimeType == "" {
				out.MimeType = detectUploadMimeType(file.Path)
			}
			out.SizeBytes = file.SizeBytes
			out.SHA256 = file.SHA256
			out.Path = file.Path
		default:
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
		}
	}
	out.ChatID = strings.TrimSpace(out.ChatID)
	out.RequestID = strings.TrimSpace(out.RequestID)
	if out.ChatID == "" {
		return out, http.StatusBadRequest, "chatId is required"
	}
	if out.Path == "" {
		return out, http.StatusBadRequest, "file is required"
	}
	return out, http.StatusOK, ""
}

func readUploadField(part *multipart.Part) (string, int, string) {
	data, err := io.ReadAll(io.LimitReader(part, maxUploadFieldBytes+1))
	if err != nil {
		return "", uploadReadErrorStatus(err), "read form field failed"
	}
	if len(data) > maxUploadFieldBytes {
		return "", http.StatusBadRequest, "form field too large"
	}
	return strings.TrimSpace(string(data)), http.StatusOK, ""
}

func detectUploadMimeType(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return "application/octet-stream"
	}
	defer file.Close()
	var head [512]byte
	n, _ := file.Read(head[:])
	if n > 0 {
		return http.DetectContentType(head[:n])
	}
	return "application/octet-stream"
}

func sanitizeUploadFileName(value string) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\\", "/"))
	if value == "" {
		return ""
	}
	value = filepath.Base(value)
	value = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, value)
	value = strings.TrimSpace(value)
	if value == "." || value == ".." {
		return ""
	}
	return value
}

func randomUploadToken(prefix string) (string, error) {
	raw := make([]byte, 18)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

func uploadFrameStatus(code int) int {
	if code >= http.StatusBadRequest && code <= 599 {
		return code
	}
	return http.StatusBadGateway
}

func uploadReadErrorStatus(err error) int {
	if err != nil && strings.Contains(err.Error(), "http: request body too large") {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

func writeUploadRawJSON(w http.ResponseWriter, status int, data json.RawMessage) {
	if len(data) == 0 {
		data = json.RawMessage(`{}`)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeUploadError(w http.ResponseWriter, status int, message string) {
	writeUploadJSON(w, status, map[string]string{"error": messageOr(message, http.StatusText(status))})
}

func writeUploadJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func messageOr(value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	return value
}
