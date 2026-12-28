package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"example.invalid/tunnel-hub-server/internal/store"
	"example.invalid/tunnel-hub-server/internal/tunnel"
	"github.com/gorilla/websocket"
)

type transferStore struct {
	mu    sync.Mutex
	items map[string]*transfer
}

type transfer struct {
	ctx                context.Context
	session            *ActiveTunnel
	host, method, path string
	used               bool
	done               chan transferFile
}

type transferFile struct {
	Path, SHA256 string
	SizeBytes    int64
	status       int
	info         resourceReceipt
}

type transferPayload struct {
	ChatID       string               `json:"chatId,omitempty"`
	RequestID    string               `json:"requestId,omitempty"`
	Upload       *desktopUploadTicket `json:"upload,omitempty"`
	File         string               `json:"file,omitempty"`
	PushURL      string               `json:"pushURL,omitempty"`
	Download     bool                 `json:"download,omitempty"`
	MetadataOnly bool                 `json:"metadataOnly,omitempty"`
}

type desktopBusinessRequest struct {
	NS      string          `json:"ns"`
	Frame   string          `json:"frame"`
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Payload transferPayload `json:"payload"`
}

type desktopBusinessResponse struct {
	NS, Frame, Type, ID, Msg string
	Code                     int
	Data                     json.RawMessage
}

func (r *Relay) transferLimit() int64 {
	if n := r.MaxRequestBodyBytes; n > 0 && n < maxAgentPlatformUploadBody {
		return n
	}
	return maxAgentPlatformUploadBody
}

func stageTransfer(src io.Reader) (transferFile, int, string) {
	tmp, err := os.CreateTemp("", "tunnel-hub-transfer-*")
	if err != nil {
		return transferFile{}, 500, "cannot stage file"
	}
	digest := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, digest), src)
	closeErr := tmp.Close()
	if err != nil || closeErr != nil {
		os.Remove(tmp.Name())
		if closeErr != nil {
			return transferFile{}, 500, "cannot close file"
		}
		return transferFile{}, uploadReadErrorStatus(err), "cannot receive file"
	}
	return transferFile{Path: tmp.Name(), SizeBytes: size, SHA256: hex.EncodeToString(digest.Sum(nil))}, 200, ""
}

func (r *Relay) liveTransfer(t *transfer) bool {
	if t == nil || t.ctx.Err() != nil {
		return false
	}
	active, ok := r.Manager.ActiveFor(t.session.Key)
	return ok && active.SessionID == t.session.SessionID
}

func (r *Relay) handleTransfer(w http.ResponseWriter, req *http.Request) {
	store := &r.transfers
	store.mu.Lock()
	t := store.items[req.URL.Query().Get("ticket")]
	if !r.liveTransfer(t) || t.used || t.method != req.Method || t.host != tunnel.NormalizeHost(req.Host) {
		store.mu.Unlock()
		http.NotFound(w, req)
		return
	}
	t.used = true
	store.mu.Unlock()
	controller := http.NewResponseController(w)
	deadline, _ := t.ctx.Deadline()
	_ = controller.SetReadDeadline(deadline)
	_ = controller.SetWriteDeadline(deadline)
	stopped := make(chan struct{})
	stop := context.AfterFunc(t.ctx, func() {
		defer close(stopped)
		_ = controller.SetReadDeadline(time.Now())
		_ = controller.SetWriteDeadline(time.Now())
		req.Body.Close()
	})

	w.Header().Set("Cache-Control", "no-store")
	var file transferFile
	if t.method == "GET" {
		file.status = 502
		src, err := os.Open(t.path)
		if err == nil {
			defer src.Close()
			if info, err := src.Stat(); err == nil {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
				w.WriteHeader(200)
				if _, copyErr := io.CopyN(w, src, info.Size()); copyErr == nil {
					file.status = 200
				}
			}
		}
		if err != nil {
			w.WriteHeader(502)
		}
	} else {
		var status int
		file, status, _ = stageTransfer(http.MaxBytesReader(w, req.Body, r.transferLimit()))
		file.status = status
		if status == 200 {
			status = 204
		}
		w.WriteHeader(status)
	}
	if !stop() {
		<-stopped
	}
	// Ownership of a staged POST moves to the waiter only on successful handoff.
	select {
	case t.done <- file:
	case <-t.ctx.Done():
		if file.Path != "" {
			os.Remove(file.Path)
		}
	}
	if t.method == "GET" && file.status != 200 {
		panic(http.ErrAbortHandler)
	}
}

func (r *Relay) desktopTransfer(req *http.Request, device store.DesktopDevice, token, id string, p transferPayload, uploadPath string) (json.RawMessage, transferFile, int, string) {
	ctx, cancel := context.WithTimeout(req.Context(), 2*time.Minute)
	defer cancel()
	stream, session, err := r.Manager.openStream(ctx, DesktopConnectionKey(device.DeviceKey))
	if err != nil {
		return nil, transferFile{}, 502, "desktop offline"
	}
	defer r.Manager.StreamClosed()
	defer stream.Close()
	if session.OwnerUserID != device.OwnerUserID || session.DesktopID != device.DeviceID {
		return nil, transferFile{}, 403, "desktop identity changed"
	}
	open := tunnel.NewStreamRequest(tunnel.NamespaceDesktop, tunnel.FrameRequest, tunnel.TypeDesktopWebSocketOpen, requestID(), &tunnel.StreamPayload{
		AuthToken: token, Source: "tunnel-hub", Public: publicRequest(req, http.Header{}),
	})
	var reply tunnel.StreamResponse
	if tunnel.WriteJSON(stream, open) != nil || tunnel.ReadJSON(stream, &reply) != nil || reply.ID != open.ID {
		return nil, transferFile{}, 502, "desktop connection failed"
	}
	if !standardResponseOK(reply, tunnel.NamespaceDesktop, tunnel.TypeDesktopWebSocketOpen) {
		return nil, transferFile{}, standardStreamStatus(reply, 502), messageOr(reply.Msg, "desktop rejected connection")
	}
	op := "/api/resource"
	t := &transfer{ctx: ctx, session: session, host: tunnel.NormalizeHost(device.PublicHost), method: "POST", path: uploadPath}
	if !p.MetadataOnly {
		key, err := randomUploadToken("")
		if err != nil {
			return nil, transferFile{}, 500, "ticket unavailable"
		}
		callback := "https://" + t.host + "/transfer?ticket=" + key
		if p.Upload != nil {
			op, t.method, p.Upload.URL = "/api/upload", "GET", callback
		} else {
			p.PushURL = callback
		}
		t.done = make(chan transferFile)
		store := &r.transfers
		store.mu.Lock()
		store.items[key] = t
		store.mu.Unlock()
		defer func() { store.mu.Lock(); delete(store.items, key); store.mu.Unlock() }()
	}
	data, err := json.Marshal(desktopBusinessRequest{"ap", "request", op, id, p})
	if err != nil || tunnel.WriteWSFrame(stream, websocket.TextMessage, data) != nil {
		return nil, transferFile{}, 502, "desktop request failed"
	}
	replies := make(chan desktopBusinessResponse, 1)
	go func() { replies <- readTransferReceipt(stream, id) }()
	var file transferFile
	defer func() {
		if file.Path != "" {
			os.Remove(file.Path)
		}
	}()
	var info resourceReceipt
	var receipt json.RawMessage
	done := t.done
	for done != nil || replies != nil {
		select {
		case <-ctx.Done():
			return nil, transferFile{}, 504, "transfer timed out"
		case <-session.Yamux.CloseChan():
			return nil, transferFile{}, 502, "desktop disconnected"
		case file = <-done:
			if file.status != 200 {
				return nil, transferFile{}, file.status, "file transfer failed"
			}
			done = nil
		case f := <-replies:
			if ctx.Err() != nil && f.Frame == "" {
				return nil, transferFile{}, 504, "transfer timed out"
			}
			if f.Frame == "error" || f.Code != 0 {
				return nil, transferFile{}, uploadFrameStatus(f.Code), messageOr(f.Msg, "desktop transfer failed")
			}
			if f.Frame != "response" || f.Type != op || f.NS != "ap" {
				return nil, transferFile{}, 502, "invalid response"
			}
			receipt = f.Data
			if p.Upload != nil {
				if !p.validUpload(receipt) {
					return nil, transferFile{}, 502, "invalid upload receipt"
				}
			} else {
				var ok bool
				info, ok = p.resourceInfo(receipt)
				if !ok {
					return nil, transferFile{}, 502, "invalid resource receipt"
				}
				if *info.SizeBytes > r.transferLimit() {
					return nil, transferFile{}, 413, "resource too large"
				}
			}
			replies = nil
		}
	}
	if !r.liveTransfer(t) {
		return nil, transferFile{}, 502, "desktop disconnected"
	}
	if p.Upload == nil && !p.MetadataOnly && (file.SizeBytes != *info.SizeBytes || !strings.EqualFold(file.SHA256, info.SHA256)) {
		return nil, transferFile{}, 502, "resource mismatch"
	}
	file.info = info
	result := file
	file.Path = ""
	return receipt, result, 200, ""
}

func readTransferReceipt(r io.Reader, id string) desktopBusinessResponse {
	for {
		header, payload, err := tunnel.ReadWSFrame(r)
		if err != nil {
			return desktopBusinessResponse{}
		}
		if header.Type != websocket.TextMessage {
			continue
		}
		var f desktopBusinessResponse
		if json.Unmarshal(payload, &f) != nil {
			return desktopBusinessResponse{}
		}
		if f.ID == id {
			return f
		}
	}
}
