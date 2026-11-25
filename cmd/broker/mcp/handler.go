// Package mcp serves the stage-one repo.read tool over stateless Streamable HTTP.
// Mount the handler behind auth.NewServerTLSConfig.
package mcp

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/audit"
	"github.com/Dailiduzhou/shipmate/internal/auth"
	"github.com/Dailiduzhou/shipmate/internal/gitops"
	"github.com/Dailiduzhou/shipmate/internal/policy"
	"github.com/Dailiduzhou/shipmate/internal/redact"
	"github.com/Dailiduzhou/shipmate/internal/schema"
)

const (
	readTool       = "repo.read"
	version        = "2025-06-18"
	initialVersion = "2025-03-26"
)

type Reader interface {
	ReadText(ctx context.Context, commit string, paths []string) ([][]byte, error)
}

type Handler struct {
	sessions *auth.Registry
	audit    *audit.Ledger
	reader   Reader
}

func NewHandler(sessions *auth.Registry, ledger *audit.Ledger, reader Reader) *Handler {
	return &Handler{sessions: sessions, audit: ledger, reader: reader}
}

type file struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/mcp" || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	// Only the trusted native adapter uses this listener; browser origins are not allowed.
	if len(r.Header.Values("Origin")) != 0 || r.TLS == nil || r.TLS.Version != tls.VersionTLS13 {
		h.reject(w, "", http.StatusForbidden, auth.ErrCodeAuthInvalid, nil)
		return
	}
	identity, authErr := auth.IdentityFromState(*r.TLS)
	if authErr != nil {
		h.reject(w, "", authErr.Status, authErr.ErrCode, nil)
		return
	}
	var token string
	if values := r.Header.Values("Authorization"); len(values) == 1 {
		if value, ok := strings.CutPrefix(values[0], "Bearer "); ok {
			token = value
		}
	}
	session, authErr := h.sessions.Authorize(identity, token)
	if authErr != nil {
		h.reject(w, "", authErr.Status, authErr.ErrCode, nil)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed) // No server-initiated SSE channel or session deletion.
		return
	}
	versions := r.Header.Values("MCP-Protocol-Version")
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" || len(versions) > 1 || (len(versions) == 1 && !supports(versions[0])) {
		h.reject(w, session.SessionID, http.StatusBadRequest, schema.ErrCodeSchemaStrict, nil)
		return
	}
	request, protocolErr := decodeRequest(r.Body)
	if protocolErr != nil {
		h.reject(w, session.SessionID, http.StatusBadRequest, schema.ErrCodeSchemaStrict, protocolErr)
		return
	}
	if request.id == nil {
		w.WriteHeader(http.StatusAccepted) // This read-only server has no notification side effects.
		return
	}
	switch request.method {
	case "initialize":
		var requested string
		if json.Unmarshal(request.params["protocolVersion"], &requested) != nil || requested == "" {
			h.badParams(w, session.SessionID, request.id)
			return
		}
		if !supports(requested) {
			requested = version
		}
		respond(w, request.id, map[string]any{
			"protocolVersion": requested,
			"capabilities":    map[string]any{"tools": struct{}{}},
			"serverInfo":      map[string]string{"name": "shipmate-broker", "version": "0.1.0"},
		})
	case "ping":
		respond(w, request.id, struct{}{})
	case "tools/list":
		inputSchema, _ := schema.Raw(schema.NameMCPRepoRead)
		respond(w, request.id, map[string]any{"tools": []map[string]any{{
			"name": readTool, "description": "Read UTF-8 files from the session's immutable student-app commit.",
			"inputSchema": json.RawMessage(inputSchema),
			"annotations": map[string]bool{"readOnlyHint": true},
		}}})
	case "tools/call":
		for key := range request.params {
			if key != "name" && key != "arguments" && key != "_meta" {
				h.badParams(w, session.SessionID, request.id)
				return
			}
		}
		var name string
		if json.Unmarshal(request.params["name"], &name) != nil || name != readTool {
			h.badParams(w, session.SessionID, request.id)
			return
		}
		h.read(w, r, session, request)
	default:
		h.reject(w, session.SessionID, http.StatusOK, "ERR_MCP_METHOD_NOT_FOUND", &rpcError{
			id: request.id, number: -32601, message: "Method not found",
		})
	}
}

func supports(v string) bool { return v == version || v == initialVersion }

func (h *Handler) read(w http.ResponseWriter, r *http.Request, session *auth.Session, request rpcRequest) {
	in, err := schema.DecodeStrict[schema.MCPRepoReadInput](bytes.NewReader(request.params["arguments"]), schema.DefaultMaxBytes, schema.NameMCPRepoRead)
	if err != nil {
		h.badParams(w, session.SessionID, request.id)
		return
	}
	for _, p := range in.Paths {
		if strings.HasSuffix(p, "/") { // Directory listing is not part of the stage-one slice.
			h.badParams(w, session.SessionID, request.id)
			return
		}
	}
	if _, err := h.audit.AppendIntent("broker", session.SessionID, readTool, nil); err != nil {
		writeError(w, http.StatusServiceUnavailable, audit.ErrCodeAuditUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	data, err := h.reader.ReadText(ctx, session.BaseSHA, in.Paths)
	if err != nil || len(data) != len(in.Paths) {
		h.readFailed(w, session.SessionID, request.id)
		return
	}
	files := make([]file, 0, len(in.Paths))
	size := 0
	for i, b := range data {
		if len(b) > gitops.MaxReadFile || policy.CheckTextContent(b) != nil {
			h.readFailed(w, session.SessionID, request.id)
			return
		}
		content := redact.RedactString(string(b))
		size += len(content)
		if size > gitops.MaxReadTotal {
			h.readFailed(w, session.SessionID, request.id)
			return
		}
		files = append(files, file{Path: in.Paths[i], Content: content})
	}
	if _, err := h.audit.AppendResult("broker", session.SessionID, readTool, nil); err != nil {
		writeError(w, http.StatusServiceUnavailable, audit.ErrCodeAuditUnavailable)
		return
	}
	result := struct {
		Files []file `json:"files"`
	}{files}
	text, _ := json.Marshal(result) // Also include text for clients predating structuredContent.
	respond(w, request.id, map[string]any{
		"structuredContent": result,
		"content":           []map[string]string{{"type": "text", "text": string(text)}},
	})
}

func (h *Handler) badParams(w http.ResponseWriter, session string, id json.RawMessage) {
	h.reject(w, session, http.StatusBadRequest, schema.ErrCodeSchemaStrict,
		&rpcError{id: id, number: -32602, message: "Invalid params"})
}

func (h *Handler) readFailed(w http.ResponseWriter, session string, id json.RawMessage) {
	h.reject(w, session, http.StatusBadGateway, "ERR_REPO_READ_FAILED",
		&rpcError{id: id, number: -32000, message: "Repository read failed"})
}

func (h *Handler) reject(w http.ResponseWriter, session string, status int, code string, rpc *rpcError) {
	if _, err := h.audit.AppendRejected("broker", session, readTool, nil); err != nil {
		writeError(w, http.StatusServiceUnavailable, audit.ErrCodeAuditUnavailable)
		return
	}
	if rpc == nil {
		writeError(w, status, code)
		return
	}
	writeJSON(w, status, map[string]any{"jsonrpc": "2.0", "id": rpc.id, "error": map[string]any{
		"code": rpc.number, "message": rpc.message, "data": map[string]string{"code": code},
	}})
}

func respond(w http.ResponseWriter, id json.RawMessage, body any) {
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "result": body})
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"code": code})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(body)
}
