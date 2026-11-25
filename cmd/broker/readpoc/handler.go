// Package readpoc exposes the repo.read slice for the local F02 transport check.
// It is not an MCP server. The listener must use auth.NewServerTLSConfig.
package readpoc

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Dailiduzhou/shipmate/internal/audit"
	"github.com/Dailiduzhou/shipmate/internal/auth"
	"github.com/Dailiduzhou/shipmate/internal/policy"
	"github.com/Dailiduzhou/shipmate/internal/redact"
	"github.com/Dailiduzhou/shipmate/internal/schema"
)

const (
	action     = "repo.read"
	endpoint   = "/v1/" + action
	repository = "student-app"
	maxFile    = 128 << 10
	maxTotal   = 1 << 20
)

type Reader interface {
	ReadText(ctx context.Context, repo, commit, path string) ([]byte, error)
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
	if r.URL.Path != endpoint || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		h.reject(w, "", http.StatusMethodNotAllowed, "ERR_METHOD_NOT_ALLOWED")
		return
	}
	if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 {
		h.reject(w, "", http.StatusForbidden, auth.ErrCodeAuthInvalid)
		return
	}
	identity, authErr := auth.IdentityFromState(*r.TLS)
	if authErr != nil {
		h.reject(w, "", authErr.Status, authErr.ErrCode)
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
		h.reject(w, "", authErr.Status, authErr.ErrCode)
		return
	}
	in, err := schema.DecodeStrict[schema.MCPRepoReadInput](r.Body, schema.DefaultMaxBytes, schema.NameMCPRepoRead)
	if err != nil {
		h.reject(w, session.SessionID, http.StatusBadRequest, schema.ErrCodeSchemaStrict)
		return
	}
	for _, path := range in.Paths {
		// The PoC reads regular files; directory listing is not mounted here.
		if strings.HasSuffix(path, "/") {
			h.reject(w, session.SessionID, http.StatusBadRequest, schema.ErrCodeSchemaStrict)
			return
		}
	}
	if _, err := h.audit.AppendIntent("broker", session.SessionID, action, nil); err != nil {
		writeError(w, http.StatusServiceUnavailable, audit.ErrCodeAuditUnavailable)
		return
	}
	files := make([]file, 0, len(in.Paths))
	size := 0
	for _, path := range in.Paths {
		data, err := h.reader.ReadText(r.Context(), repository, session.BaseSHA, path)
		if err != nil || len(data) > maxFile || policy.CheckTextContent(data) != nil {
			h.reject(w, session.SessionID, http.StatusBadGateway, "ERR_REPO_READ_FAILED")
			return
		}
		content := redact.RedactString(string(data))
		size += len(content)
		if size > maxTotal {
			h.reject(w, session.SessionID, http.StatusBadGateway, "ERR_REPO_READ_FAILED")
			return
		}
		files = append(files, file{Path: path, Content: content})
	}
	if _, err := h.audit.AppendResult("broker", session.SessionID, action, nil); err != nil {
		writeError(w, http.StatusServiceUnavailable, audit.ErrCodeAuditUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Files []file `json:"files"`
	}{files})
}

func (h *Handler) reject(w http.ResponseWriter, sessionID string, status int, code string) {
	if _, err := h.audit.AppendRejected("broker", sessionID, action, nil); err != nil {
		writeError(w, http.StatusServiceUnavailable, audit.ErrCodeAuditUnavailable)
		return
	}
	writeError(w, status, code)
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, struct {
		Code string `json:"code"`
	}{code})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
