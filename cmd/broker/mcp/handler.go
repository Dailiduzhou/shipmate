// Package mcp serves the stage-one repo.read tool over stateless Streamable HTTP.
// Mount the handler behind auth.NewServerTLSConfig.
package mcp

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Dailiduzhou/shipmate/internal/audit"
	"github.com/Dailiduzhou/shipmate/internal/auth"
	"github.com/Dailiduzhou/shipmate/internal/cifilter"
	"github.com/Dailiduzhou/shipmate/internal/gitops"
	"github.com/Dailiduzhou/shipmate/internal/policy"
	"github.com/Dailiduzhou/shipmate/internal/redact"
	"github.com/Dailiduzhou/shipmate/internal/schema"
)

const (
	readTool       = "repo.read"
	proposalTool   = "proposal.submit"
	buildTool      = "sandbox.build"
	ciTool         = "ci.read"
	version        = "2025-06-18"
	initialVersion = "2025-03-26"
)

type Reader interface {
	ReadText(ctx context.Context, commit string, paths []string) ([][]byte, error)
}

type ProposalSubmitter interface {
	Submit(ctx context.Context, req gitops.SubmitRequest) (gitops.SubmitResult, error)
}

// BuildCheck 是 sandbox.build 的单项链路检查结论。
type BuildCheck struct {
	Check      string `json:"check"`
	Passed     bool   `json:"passed"`
	Expected   string `json:"expected"`
	Actual     string `json:"actual"`
	DurationMS int64  `json:"duration_ms"`
}

// BuildOutcome 是 sandbox.build 的终态结论（LogTail 未经净化）。
type BuildOutcome struct {
	JobID    string
	Status   string
	ExitCode int
	ErrCode  string
	Checks   []BuildCheck
	LogTail  string
}

// BuildRejection 是受信接线对 buildexecd 错误的类型化映射（状态码 + 错误码）。
type BuildRejection struct {
	Status int
	Code   string
}

func (e *BuildRejection) Error() string { return e.Code }

// BuildRequests 是 sandbox.build 的执行端口（生产接线为 buildexecd 客户端）。
type BuildRequests interface {
	Build(ctx context.Context, sessionID, snapshotID, preset, idempotencyKey string) (BuildOutcome, error)
}

// CIReader 是 ci.read 的读取端口（生产接线为 gitops.CIReader）。
type CIReader interface {
	ReadRun(ctx context.Context, q gitops.CIQuery) (gitops.CIResult, error)
}

type Handler struct {
	sessions  *auth.Registry
	audit     *audit.Ledger
	reader    Reader
	proposals ProposalSubmitter
	builds    BuildRequests
	ci        CIReader
	workflows []string
	filter    *cifilter.Filter
}

// NewHandler preserves the stage-one read-only wiring used by existing
// integrators. Production uses NewHandlerWithActions.
func NewHandler(sessions *auth.Registry, ledger *audit.Ledger, reader Reader) *Handler {
	return &Handler{sessions: sessions, audit: ledger, reader: reader,
		filter: cifilter.New(cifilter.DefaultRedactor, cifilter.DefaultMaxBytes)}
}

// NewHandlerWithProposal 只装配 repo.read + proposal.submit（保留旧接线）。
func NewHandlerWithProposal(sessions *auth.Registry, ledger *audit.Ledger, reader Reader, proposals ProposalSubmitter) *Handler {
	h := NewHandler(sessions, ledger, reader)
	h.proposals = proposals
	return h
}

// NewHandlerWithActions 装配完整四动作面；builds/ci 为 nil 时对应工具不暴露。
func NewHandlerWithActions(sessions *auth.Registry, ledger *audit.Ledger, reader Reader,
	proposals ProposalSubmitter, builds BuildRequests, ci CIReader, workflows []string) *Handler {
	h := NewHandlerWithProposal(sessions, ledger, reader, proposals)
	h.builds = builds
	h.ci = ci
	h.workflows = append([]string(nil), workflows...)
	return h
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
		readSchema, _ := schema.Raw(schema.NameMCPRepoRead)
		tools := []map[string]any{{
			"name": readTool, "description": "Read base files or preview the managed Go workspace without writing Git objects.",
			"inputSchema": json.RawMessage(readSchema),
			"annotations": map[string]bool{"readOnlyHint": true},
		}}
		if h.proposals != nil {
			proposalSchema, _ := schema.Raw(schema.NameMCPProposalSub)
			tools = append(tools, map[string]any{
				"name": proposalTool, "description": "Apply a UTF-8 unified diff to the session's managed branch and pull request.",
				"inputSchema": json.RawMessage(proposalSchema),
				"annotations": map[string]bool{"readOnlyHint": false, "destructiveHint": false},
			})
		}
		if h.builds != nil {
			buildSchema, _ := schema.Raw(schema.NameMCPSandboxBuild)
			tools = append(tools, map[string]any{
				"name": buildTool, "description": "Build an immutable workspace snapshot in the isolated build executor and return contract checks.",
				"inputSchema": json.RawMessage(buildSchema),
				"annotations": map[string]bool{"readOnlyHint": false, "idempotentHint": true},
			})
		}
		if h.ci != nil {
			ciSchema, _ := schema.Raw(schema.NameMCPCIRead)
			tools = append(tools, map[string]any{
				"name": ciTool, "description": "Read the managed PR's CI run, failed steps and sanitized logs.",
				"inputSchema": json.RawMessage(ciSchema),
				"annotations": map[string]bool{"readOnlyHint": true},
			})
		}
		respond(w, request.id, map[string]any{"tools": tools})
	case "tools/call":
		for key := range request.params {
			if key != "name" && key != "arguments" && key != "_meta" {
				h.badParams(w, session.SessionID, request.id)
				return
			}
		}
		var name string
		if json.Unmarshal(request.params["name"], &name) != nil {
			h.badParams(w, session.SessionID, request.id)
			return
		}
		switch name {
		case readTool:
			h.read(w, r, session, request)
		case proposalTool:
			if h.proposals == nil {
				h.badParamsAction(w, session.SessionID, request.id, proposalTool)
				return
			}
			h.submit(w, r, session, request)
		case buildTool:
			if h.builds == nil {
				h.rejectAction(w, session.SessionID, http.StatusServiceUnavailable, "ERR_BUILDEXECD_UNAVAILABLE", buildTool,
					&rpcError{id: request.id, number: -32000, message: "Build executor unavailable"})
				return
			}
			h.sandboxBuild(w, r, session, request)
		case ciTool:
			if h.ci == nil {
				h.badParamsAction(w, session.SessionID, request.id, ciTool)
				return
			}
			h.ciRead(w, r, session, request)
		default:
			h.badParams(w, session.SessionID, request.id)
		}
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
	var data [][]byte
	if in.WorkspaceDiff != nil {
		source, ok := h.proposals.(interface {
			Workspace(context.Context, string, string) (map[string][]byte, error)
		})
		if !ok {
			h.readFailed(w, session.SessionID, request.id)
			return
		}
		head := session.ManagedHeadSHA
		if head == "" {
			head = session.BaseSHA
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		files, readErr := source.Workspace(ctx, head, *in.WorkspaceDiff)
		if readErr != nil {
			var pe *policy.Error
			if errors.As(readErr, &pe) {
				h.reject(w, session.SessionID, pe.Status, pe.ErrCode, &rpcError{id: request.id, number: -32602, message: "Workspace patch rejected"})
			} else {
				h.readFailed(w, session.SessionID, request.id)
			}
			return
		}
		for name := range files {
			in.Paths = append(in.Paths, name)
		}
		sort.Strings(in.Paths)
		for _, name := range in.Paths {
			data = append(data, files[name])
		}
	} else {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		data, err = h.reader.ReadText(ctx, session.BaseSHA, in.Paths)
	}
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
		content := string(b)
		if in.WorkspaceDiff == nil {
			content = redact.RedactString(content)
		}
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

type proposalResult struct {
	Branch          string `json:"branch"`
	HeadSHA         string `json:"head_sha"`
	PreviousHeadSHA string `json:"previous_head_sha"`
	ParentSHA       string `json:"parent_sha"`
	PRNumber        int64  `json:"pr_number"`
	PRURL           string `json:"pr_url"`
}

func (h *Handler) submit(w http.ResponseWriter, r *http.Request, session *auth.Session, request rpcRequest) {
	in, err := schema.DecodeStrict[schema.MCPProposalSubmitInput](
		bytes.NewReader(request.params["arguments"]), schema.DefaultMaxBytes, schema.NameMCPProposalSub)
	if err != nil {
		h.badParamsAction(w, session.SessionID, request.id, proposalTool)
		return
	}
	if in.BaseSha != session.BaseSHA {
		h.rejectAction(w, session.SessionID, http.StatusBadRequest, policy.ErrCodeRequestInvalid, proposalTool,
			&rpcError{id: request.id, number: -32602, message: "Invalid params"})
		return
	}
	if _, err := h.audit.AppendIntent("broker", session.SessionID, proposalTool, nil); err != nil {
		writeError(w, http.StatusServiceUnavailable, audit.ErrCodeAuditUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	result, err := h.proposals.Submit(ctx, gitops.SubmitRequest{
		SessionID: session.SessionID, BaseSHA: session.BaseSHA, ExpectedHeadSHA: in.ExpectedHeadSha,
		Title: in.Title, Body: in.Body, UnifiedDiff: in.UnifiedDiff,
	})
	if err != nil {
		h.submitFailed(w, session.SessionID, request.id, err)
		return
	}
	if authErr := h.sessions.RecordProposal(session.SessionID, result.Branch, result.HeadSHA, result.PRNumber, result.PRURL); authErr != nil {
		h.rejectAction(w, session.SessionID, authErr.Status, authErr.ErrCode, proposalTool,
			&rpcError{id: request.id, number: -32000, message: "Proposal submit failed"})
		return
	}
	if _, err := h.audit.AppendResult("broker", session.SessionID, proposalTool, nil); err != nil {
		writeError(w, http.StatusServiceUnavailable, audit.ErrCodeAuditUnavailable)
		return
	}
	out := proposalResult{
		Branch: result.Branch, HeadSHA: result.HeadSHA, PreviousHeadSHA: result.PreviousHeadSHA,
		ParentSHA: result.ParentSHA, PRNumber: result.PRNumber, PRURL: redact.RedactString(result.PRURL),
	}
	text, _ := json.Marshal(out)
	respond(w, request.id, map[string]any{
		"structuredContent": out,
		"content":           []map[string]string{{"type": "text", "text": string(text)}},
	})
}

// sandboxBuild 执行 sandbox.build：会话快照归属 → 审计 intent → 预算扣减 →
// buildexecd 作业 → 终态结论。预算在副作用前扣减且失败不退还。
func (h *Handler) sandboxBuild(w http.ResponseWriter, r *http.Request, session *auth.Session, request rpcRequest) {
	in, err := schema.DecodeStrict[schema.MCPSandboxBuildInput](
		bytes.NewReader(request.params["arguments"]), schema.DefaultMaxBytes, schema.NameMCPSandboxBuild)
	if err != nil {
		h.badParamsAction(w, session.SessionID, request.id, buildTool)
		return
	}
	if !session.OwnsSnapshot(in.SnapshotID) {
		h.rejectAction(w, session.SessionID, http.StatusForbidden, auth.ErrCodeAuthInvalid, buildTool,
			&rpcError{id: request.id, number: -32000, message: "Snapshot does not belong to session"})
		return
	}
	if _, err := h.audit.AppendIntent("broker", session.SessionID, buildTool, nil); err != nil {
		writeError(w, http.StatusServiceUnavailable, audit.ErrCodeAuditUnavailable)
		return
	}
	remaining, authErr := h.sessions.ConsumeBuildBudget(session.SessionID)
	if authErr != nil {
		h.rejectAction(w, session.SessionID, authErr.Status, authErr.ErrCode, buildTool,
			&rpcError{id: request.id, number: -32000, message: "Build quota exceeded"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 32*time.Minute)
	defer cancel()
	out, err := h.builds.Build(ctx, session.SessionID, in.SnapshotID, in.Preset, in.IdempotencyKey)
	if err != nil {
		status, code := http.StatusBadGateway, "ERR_BUILD_FAILED"
		var rejection *BuildRejection
		if errors.As(err, &rejection) {
			status, code = rejection.Status, rejection.Code
		}
		h.rejectAction(w, session.SessionID, status, code, buildTool,
			&rpcError{id: request.id, number: -32000, message: "Build failed"})
		return
	}
	logs := h.filter.Clean(out.LogTail)
	for i := range out.Checks {
		out.Checks[i].Expected = h.filter.Clean(out.Checks[i].Expected).Text
		out.Checks[i].Actual = h.filter.Clean(out.Checks[i].Actual).Text
	}
	result := struct {
		JobID           string       `json:"job_id"`
		Status          string       `json:"status"`
		ExitCode        int          `json:"exit_code"`
		ErrCode         string       `json:"err_code"`
		Checks          []BuildCheck `json:"checks"`
		LogTail         string       `json:"log_tail"`
		BuildsRemaining int          `json:"builds_remaining"`
	}{out.JobID, out.Status, out.ExitCode, out.ErrCode, out.Checks, logs.Text, remaining}
	if out.Status == "failed" || out.Status == "canceled" {
		code := "ERR_BUILD_FAILED"
		if out.Status == "canceled" {
			code = "ERR_BUILD_CANCELED"
		}
		if _, err := h.audit.AppendRejected("broker", session.SessionID, buildTool, nil); err != nil {
			writeError(w, http.StatusServiceUnavailable, audit.ErrCodeAuditUnavailable)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"jsonrpc": "2.0", "id": request.id, "error": map[string]any{
			"code": -32000, "message": "Build did not succeed", "data": map[string]any{"code": code, "build": result},
		}})
		return
	}
	if _, err := h.audit.AppendResult("broker", session.SessionID, buildTool, nil); err != nil {
		writeError(w, http.StatusServiceUnavailable, audit.ErrCodeAuditUnavailable)
		return
	}
	text, _ := json.Marshal(result)
	respond(w, request.id, map[string]any{
		"structuredContent": result,
		"content":           []map[string]string{{"type": "text", "text": string(text)}},
	})
}

// ciRead 读取当前会话受管 PR 的 CI 运行、失败步骤与净化日志。
func (h *Handler) ciRead(w http.ResponseWriter, r *http.Request, session *auth.Session, request rpcRequest) {
	in, err := schema.DecodeStrict[schema.MCPCIReadInput](
		bytes.NewReader(request.params["arguments"]), schema.DefaultMaxBytes, schema.NameMCPCIRead)
	if err != nil {
		h.badParamsAction(w, session.SessionID, request.id, ciTool)
		return
	}
	var runID int64
	if in.RunID != "" {
		parsed, perr := strconv.ParseInt(in.RunID, 10, 64)
		if perr != nil || parsed <= 0 {
			h.badParamsAction(w, session.SessionID, request.id, ciTool)
			return
		}
		runID = parsed
	}
	if session.ManagedHeadSHA == "" {
		h.rejectAction(w, session.SessionID, http.StatusBadRequest, policy.ErrCodeRequestInvalid, ciTool,
			&rpcError{id: request.id, number: -32602, message: "Session has no managed PR"})
		return
	}
	if _, err := h.audit.AppendIntent("broker", session.SessionID, ciTool, nil); err != nil {
		writeError(w, http.StatusServiceUnavailable, audit.ErrCodeAuditUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	res, err := h.ci.ReadRun(ctx, gitops.CIQuery{
		HeadSHA: session.ManagedHeadSHA, RunID: runID, AllowedWorkflows: h.workflows,
	})
	if err != nil {
		status, code := http.StatusBadGateway, gitops.ErrCodeUpstream
		var gitErr *gitops.Error
		if errors.As(err, &gitErr) {
			status, code = gitErr.Status, gitErr.ErrCode
		}
		h.rejectAction(w, session.SessionID, status, code, ciTool,
			&rpcError{id: request.id, number: -32000, message: "CI read failed"})
		return
	}
	if _, err := h.audit.AppendResult("broker", session.SessionID, ciTool, nil); err != nil {
		writeError(w, http.StatusServiceUnavailable, audit.ErrCodeAuditUnavailable)
		return
	}
	logs := h.filter.Clean(res.RawLog)
	type failedStep struct {
		JobName    string `json:"job_name"`
		StepName   string `json:"step_name"`
		StepNumber int64  `json:"step_number"`
		Conclusion string `json:"conclusion"`
	}
	steps := make([]failedStep, 0, len(res.FailedSteps))
	for _, s := range res.FailedSteps {
		steps = append(steps, failedStep{s.JobName, s.StepName, s.StepNumber, s.Conclusion})
	}
	result := struct {
		RunID       int64        `json:"run_id"`
		Workflow    string       `json:"workflow"`
		Status      string       `json:"status"`
		Conclusion  string       `json:"conclusion"`
		HeadSHA     string       `json:"head_sha"`
		FailedSteps []failedStep `json:"failed_steps"`
		Logs        string       `json:"logs"`
	}{res.RunID, res.Workflow, res.Status, res.Conclusion, res.HeadSHA, steps, logs.Text}
	text, _ := json.Marshal(result)
	respond(w, request.id, map[string]any{
		"structuredContent": result,
		"content":           []map[string]string{{"type": "text", "text": string(text)}},
	})
}

func (h *Handler) submitFailed(w http.ResponseWriter, session string, id json.RawMessage, err error) {
	status, code := http.StatusBadGateway, gitops.ErrCodeSubmitFailed
	var policyErr *policy.Error
	var submitErr *gitops.SubmitError
	switch {
	case errors.As(err, &policyErr):
		status, code = policyErr.Status, policyErr.ErrCode
	case errors.As(err, &submitErr):
		status, code = submitErr.Status, submitErr.ErrCode
	}
	h.rejectAction(w, session, status, code, proposalTool,
		&rpcError{id: id, number: -32000, message: "Proposal submit failed"})
}

func (h *Handler) badParams(w http.ResponseWriter, session string, id json.RawMessage) {
	h.badParamsAction(w, session, id, readTool)
}

func (h *Handler) badParamsAction(w http.ResponseWriter, session string, id json.RawMessage, action string) {
	h.rejectAction(w, session, http.StatusBadRequest, schema.ErrCodeSchemaStrict, action,
		&rpcError{id: id, number: -32602, message: "Invalid params"})
}

func (h *Handler) readFailed(w http.ResponseWriter, session string, id json.RawMessage) {
	h.reject(w, session, http.StatusBadGateway, "ERR_REPO_READ_FAILED",
		&rpcError{id: id, number: -32000, message: "Repository read failed"})
}

func (h *Handler) reject(w http.ResponseWriter, session string, status int, code string, rpc *rpcError) {
	h.rejectAction(w, session, status, code, readTool, rpc)
}

func (h *Handler) rejectAction(w http.ResponseWriter, session string, status int, code, action string, rpc *rpcError) {
	if _, err := h.audit.AppendRejected("broker", session, action, nil); err != nil {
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
