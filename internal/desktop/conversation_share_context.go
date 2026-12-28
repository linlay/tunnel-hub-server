package desktop

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"example.invalid/tunnel-hub-server/internal/store"
)

type contextMessage struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

func (s *Server) handleConversationShareContext(w http.ResponseWriter, r *http.Request) {
	setPublicConversationShareHeaders(w.Header())
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	id, ok := conversationShareIDFromPath(strings.TrimSuffix(r.URL.Path, "/context"), publicConversationSharePagePath)
	if !ok {
		writeError(w, http.StatusNotFound, "share_unavailable")
		return
	}
	data, err := s.DB.ReadPublicConversationShareSnapshot(r.Context(), id, s.now().UTC())
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "share_unavailable")
		return
	}
	var snapshot struct {
		Title       string
		Attachments []struct{}
		Turns       []struct {
			Nodes []struct {
				Kind, Role, Text, TaskID string
				Origin                   struct{ Type string }
			}
		}
	}
	if err != nil || json.Unmarshal(data, &snapshot) != nil {
		writeError(w, http.StatusInternalServerError, "share_read_failed")
		return
	}
	turns := make([][]contextMessage, 0, len(snapshot.Turns))
	for _, turn := range snapshot.Turns {
		var messages []contextMessage
		for _, node := range turn.Nodes {
			if node.TaskID != "" || (node.Origin.Type != "" && node.Origin.Type != "user") || strings.TrimSpace(node.Text) == "" {
				continue
			}
			if node.Kind == "content" && node.Role == "" {
				node.Role = "assistant"
			}
			if (node.Kind == "message" && node.Role == "user") ||
				((node.Kind == "message" || node.Kind == "content") && node.Role == "assistant") {
				messages = append(messages, contextMessage{node.Role, node.Text})
			}
		}
		if len(messages) > 0 {
			turns = append(turns, messages)
		}
	}
	body, _ := json.Marshal(map[string]any{"title": snapshot.Title, "turns": turns, "hasAttachments": len(snapshot.Attachments) > 0})
	if len(body) > 1<<20 {
		writeError(w, http.StatusRequestEntityTooLarge, "context_too_large")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}
