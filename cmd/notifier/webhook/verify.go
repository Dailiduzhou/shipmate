// Package webhook validates signed GitHub CI events before deduplication or dispatch.
package webhook

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/Dailiduzhou/shipmate/internal/schema"
)

const maxBody int64 = 1 << 20

var (
	deliveryID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	headSHA    = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type CIEvent struct {
	RepositoryID int64
	WorkflowID   int64
	RunID        int64
	HeadSHA      string
	HeadBranch   string
	PRNumbers    []int64
}

type Session struct {
	ID           string
	RepositoryID int64
	WorkflowID   int64
	PRNumber     int64
	HeadSHA      string
	Active       bool
}

// Matches must be checked against current session state at dispatch time.
func (e CIEvent) Matches(s Session) bool {
	return s.Active && e.RepositoryID == s.RepositoryID && e.WorkflowID == s.WorkflowID &&
		e.HeadSHA == s.HeadSHA && e.HeadBranch == "agent/"+s.ID && slices.Contains(e.PRNumbers, s.PRNumber)
}

type Delivery struct {
	ID      string
	Failure *CIEvent // nil for an authenticated but irrelevant event
}

type RequestError struct {
	Status int
	Code   string
}

func (e *RequestError) Error() string { return e.Code }

type Verifier struct{ secret []byte }

func NewVerifier(secret []byte) (*Verifier, error) {
	if len(secret) == 0 {
		return nil, fmt.Errorf("webhook secret is required")
	}
	return &Verifier{secret: bytes.Clone(secret)}, nil
}

// Verify accepts the original signed body and emits only the CI dispatch fields.
// GitHub's remaining fields are not part of the dispatch contract.
func (v *Verifier) Verify(r *http.Request) (Delivery, error) {
	if r.Method != http.MethodPost {
		return Delivery{}, &RequestError{http.StatusMethodNotAllowed, "method_not_allowed"}
	}
	body, err := schema.ReadBounded(r.Body, maxBody)
	if err != nil {
		if schema.IsStrictError(err, schema.ReasonSizeLimit) {
			return Delivery{}, &RequestError{http.StatusRequestEntityTooLarge, "body_too_large"}
		}
		return Delivery{}, &RequestError{http.StatusBadRequest, "body_read_failed"}
	}
	if !v.validSignature(body, r.Header.Get("X-Hub-Signature-256")) {
		return Delivery{}, &RequestError{http.StatusUnauthorized, "invalid_signature"}
	}
	id := r.Header.Get("X-GitHub-Delivery")
	if !deliveryID.MatchString(id) {
		return Delivery{}, &RequestError{http.StatusBadRequest, "invalid_delivery_id"}
	}
	result := Delivery{ID: strings.ToLower(id)}
	if r.Header.Get("X-GitHub-Event") != "workflow_run" {
		return result, nil
	}
	raw, err := schema.DecodeStrict[json.RawMessage](bytes.NewReader(body), maxBody, "")
	if err != nil {
		return Delivery{}, &RequestError{http.StatusBadRequest, schema.ErrCodeSchemaStrict}
	}
	var payload struct {
		Action     string `json:"action"`
		Repository struct {
			ID int64 `json:"id"`
		} `json:"repository"`
		Run struct {
			ID           int64  `json:"id"`
			WorkflowID   int64  `json:"workflow_id"`
			HeadSHA      string `json:"head_sha"`
			HeadBranch   string `json:"head_branch"`
			Conclusion   string `json:"conclusion"`
			PullRequests []struct {
				Number int64 `json:"number"`
			} `json:"pull_requests"`
		} `json:"workflow_run"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return Delivery{}, &RequestError{http.StatusBadRequest, "invalid_workflow_run"}
	}
	run := payload.Run
	if payload.Action != "completed" || run.Conclusion != "failure" || !strings.HasPrefix(run.HeadBranch, "agent/") {
		return result, nil
	}
	if payload.Repository.ID <= 0 || run.WorkflowID <= 0 || run.ID <= 0 || !headSHA.MatchString(run.HeadSHA) {
		return Delivery{}, &RequestError{http.StatusBadRequest, "invalid_workflow_run"}
	}
	prs := make([]int64, 0, len(run.PullRequests))
	for _, pr := range run.PullRequests {
		if pr.Number > 0 {
			prs = append(prs, pr.Number)
		}
	}
	result.Failure = &CIEvent{payload.Repository.ID, run.WorkflowID, run.ID, run.HeadSHA, run.HeadBranch, prs}
	return result, nil
}

func (v *Verifier) validSignature(body []byte, header string) bool {
	text, found := strings.CutPrefix(header, "sha256=")
	if !found || len(text) != 2*sha256.Size {
		return false
	}
	provided, err := hex.DecodeString(text)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, v.secret)
	mac.Write(body)
	return hmac.Equal(provided, mac.Sum(nil))
}
