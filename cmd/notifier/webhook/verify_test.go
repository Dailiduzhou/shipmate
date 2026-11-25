package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	fixtureKey = "unit-test-only-webhook-key"
	fixtureID  = "ABCD1234-0000-4000-8000-1234567890AB"
	fixtureSHA = "1111111111111111111111111111111111111111"
	payload    = `{"action":"completed","repository":{"id":101,"name":"student-app"},"workflow_run":{"id":42,"workflow_id":77,"head_sha":"` + fixtureSHA + `","head_branch":"agent/s1","conclusion":"failure","pull_requests":[{"number":12}]}}`
)

func signed(body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	mac := hmac.New(sha256.New, []byte(fixtureKey))
	mac.Write([]byte(body))
	r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	r.Header.Set("X-GitHub-Delivery", fixtureID)
	r.Header.Set("X-GitHub-Event", "workflow_run")
	return r
}

func verifier(t *testing.T) *Verifier {
	t.Helper()
	v, err := NewVerifier([]byte(fixtureKey))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestVerifiedFailureMatchesOnlyCurrentSession(t *testing.T) {
	result, err := verifier(t).Verify(signed(payload))
	if err != nil || result.ID != strings.ToLower(fixtureID) || result.Failure == nil || result.Failure.RunID != 42 {
		t.Fatalf("unexpected delivery: %+v %v", result, err)
	}
	s := Session{ID: "s1", RepositoryID: 101, WorkflowID: 77, PRNumber: 12, HeadSHA: fixtureSHA, Active: true}
	if !result.Failure.Matches(s) {
		t.Fatal("expected current session to match")
	}
	for _, alter := range []func(*Session){
		func(s *Session) { s.HeadSHA = strings.Repeat("f", 40) },
		func(s *Session) { s.Active = false },
		func(s *Session) { s.WorkflowID++ },
		func(s *Session) { s.RepositoryID++ },
		func(s *Session) { s.PRNumber++ },
		func(s *Session) { s.ID = "s2" },
	} {
		bad := s
		alter(&bad)
		if result.Failure.Matches(bad) {
			t.Fatalf("unexpected dispatch match: %+v", bad)
		}
	}
}

func TestInvalidDeliveriesAreRejected(t *testing.T) {
	v := verifier(t)
	unsigned := signed(payload)
	unsigned.Header.Del("X-Hub-Signature-256")
	forged := signed(payload)
	forged.Header.Set("X-Hub-Signature-256", "sha256="+strings.Repeat("f", 64))
	badID := signed(payload)
	badID.Header.Set("X-GitHub-Delivery", "invalid")
	duplicate := signed(strings.Replace(payload, `"id":42,`, `"id":42,"id":43,`, 1))
	for _, tc := range []struct {
		name   string
		r      *http.Request
		status int
	}{
		{"unsigned", unsigned, http.StatusUnauthorized},
		{"forged", forged, http.StatusUnauthorized},
		{"bad ID", badID, http.StatusBadRequest},
		{"duplicate key", duplicate, http.StatusBadRequest},
		{"too large", signed(strings.Repeat("a", int(maxBody)+1)), http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := v.Verify(tc.r)
			var problem *RequestError
			if !errors.As(err, &problem) || problem.Status != tc.status || d.Failure != nil {
				t.Fatalf("wanted rejection %d, got %+v, %v", tc.status, d, err)
			}
		})
	}
}

func TestIrrelevantEventsNeverProduceFailure(t *testing.T) {
	v := verifier(t)
	ping := signed(`{}`)
	ping.Header.Set("X-GitHub-Event", "ping")
	for _, r := range []*http.Request{
		ping, signed(strings.Replace(payload, `"failure"`, `"success"`, 1)),
		signed(strings.Replace(payload, `"agent/s1"`, `"main"`, 1)),
	} {
		d, err := v.Verify(r)
		if err != nil || d.Failure != nil || d.ID == "" {
			t.Fatalf("authenticated event must be ignored: %+v %v", d, err)
		}
	}
}
