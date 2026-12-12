package auth

import (
	"strings"
	"testing"
	"time"
)

// RenewToken 续签后旧令牌失效、新令牌可用，已登记的受管提案保留；过期或不存在的会话不能续签。
func TestRenewTokenKeepsManagedProposalAndInvalidatesOldToken(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	r := NewRegistry(Defaults{SessionTTL: time.Hour, TokenTTL: 10 * time.Minute})
	r.SetClock(func() time.Time { return now })
	id := Identity{CommonName: "adapter-a"}
	head := strings.Repeat("b", 40)
	session, old, err := r.Register(SessionSpec{SessionID: "sess-r", ClientIdentity: id.Key(),
		BaseSHA: strings.Repeat("a", 40)})
	if err != nil {
		t.Fatal(err)
	}
	if aerr := r.RecordProposal("sess-r", session.ManagedBranch, head, 7, "https://example.invalid/7"); aerr != nil {
		t.Fatal(aerr)
	}

	_, renewed, err := r.RenewToken("sess-r")
	if err != nil {
		t.Fatal(err)
	}
	if renewed == old {
		t.Fatal("renewal must issue a different token")
	}
	if _, aerr := r.Authorize(id, old); aerr == nil {
		t.Fatal("the superseded token is still authorized")
	}
	got, aerr := r.Authorize(id, renewed)
	if aerr != nil {
		t.Fatalf("renewed token rejected: %v", aerr)
	}
	if got.ManagedHeadSHA != head || got.ManagedPRNumber != 7 {
		t.Fatalf("managed proposal lost on renewal: %+v", got)
	}

	now = now.Add(2 * time.Hour)
	if _, _, err := r.RenewToken("sess-r"); err == nil {
		t.Fatal("an expired session must not be renewed")
	}
	if _, _, err := r.RenewToken("sess-absent"); err == nil {
		t.Fatal("an unknown session must not be renewed")
	}
}
