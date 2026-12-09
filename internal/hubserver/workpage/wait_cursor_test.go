package workpage

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestWaitCursorEncodeVerifyAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	svc := New(Deps{Now: func() time.Time { return now }})
	key := sha256.Sum256([]byte("test-wait-cursor-key"))
	caller := Caller{Organization: "org_example", CredentialID: "key_1", HostedRole: "member", PrincipalID: "user_1"}

	cursor := svc.NewWaitCursor(caller, "prj_example", []string{"wi_b", "wi_a"}, 42, "grant_v1")
	encoded, err := EncodeWaitCursor(cursor, key[:])
	if err != nil {
		t.Fatalf("EncodeWaitCursor() error = %v", err)
	}

	decoded, err := verifySignedWaitCursor(encoded, key[:])
	if err != nil {
		t.Fatalf("verifySignedWaitCursor() error = %v", err)
	}
	if decoded.Sequence != 42 || decoded.GrantVersion != "grant_v1" {
		t.Fatalf("decoded = %+v, want sequence=42 grant=grant_v1", decoded)
	}
	if decoded.Scope != waitCursorScope(caller, "prj_example", []string{"wi_a", "wi_b"}) {
		t.Fatalf("scope order mismatch: got %q", decoded.Scope)
	}
	if decoded.Scope != waitCursorScope(Caller{Organization: "org_example", CredentialID: "key_1", HostedRole: "admin", PrincipalID: "user_1"}, "prj_example", []string{"wi_a", "wi_b"}) {
		t.Fatal("scope must remain stable across role changes so grant-version check can trigger permissions_changed")
	}
	if decoded.Scope == waitCursorScope(caller, "prj_other", []string{"wi_a", "wi_b"}) {
		t.Fatal("scope must bind project_id")
	}
	if decoded.Scope == waitCursorScope(caller, "prj_example", []string{"wi_a"}) {
		t.Fatal("scope must bind work_item_ids")
	}
	if decoded.Scope == waitCursorScope(Caller{Organization: "org_example", CredentialID: "key_2", HostedRole: "member", PrincipalID: "user_1"}, "prj_example", []string{"wi_a", "wi_b"}) {
		t.Fatal("scope must bind credential")
	}
	if decoded.Scope == waitCursorScope(Caller{Organization: "org_example", CredentialID: "key_1", HostedRole: "member", PrincipalID: "user_2"}, "prj_example", []string{"wi_a", "wi_b"}) {
		t.Fatal("scope must bind principal")
	}
	if decoded.Scope == waitCursorScope(Caller{Organization: "org_other", CredentialID: "key_1", HostedRole: "member", PrincipalID: "user_1"}, "prj_example", []string{"wi_a", "wi_b"}) {
		t.Fatal("scope must bind organization")
	}
	hostedA := Caller{Organization: "org_example", CredentialID: "key_1", HostedRole: "member", PrincipalID: "user_1", Hosted: true, SessionID: "sess_1"}
	hostedB := Caller{Organization: "org_example", CredentialID: "key_1", HostedRole: "member", PrincipalID: "user_1", Hosted: true, SessionID: "sess_2"}
	if waitCursorScope(hostedA, "prj_example", []string{"wi_a"}) == waitCursorScope(hostedB, "prj_example", []string{"wi_a"}) {
		t.Fatal("scope must bind hosted session")
	}

	otherKey := sha256.Sum256([]byte("other-org-key"))
	if _, err := verifySignedWaitCursor(encoded, otherKey[:]); err == nil {
		t.Fatal("verifySignedWaitCursor() with wrong key succeeded, want error")
	}
	if _, err := verifySignedWaitCursor(encoded+"tamper", key[:]); err == nil {
		t.Fatal("verifySignedWaitCursor() with tampered signature succeeded, want error")
	}
	if decoded.Expires != now.Add(WaitCursorTTL).Unix() {
		t.Fatalf("expires = %d, want %d", decoded.Expires, now.Add(WaitCursorTTL).Unix())
	}

	// Advertised maximum input bounds: 32 distinct 256-byte work_item_ids and 256-byte project_id must round-trip under 4096 bytes.
	maxProject := tracker.ProjectID("prj_" + strings.Repeat("p", 252))
	maxIDs := make([]string, 32)
	for i := range maxIDs {
		prefix := fmt.Sprintf("wi_%02d_", i)
		maxIDs[i] = prefix + strings.Repeat("x", 256-len(prefix))
	}
	maxCursor := svc.NewWaitCursor(caller, maxProject, maxIDs, 99, strings.Repeat("g", 64))
	maxEncoded, err := EncodeWaitCursor(maxCursor, key[:])
	if err != nil {
		t.Fatalf("EncodeWaitCursor(max bounds) error = %v", err)
	}
	if len(maxEncoded) > 4096 {
		t.Fatalf("max-bound encoded cursor length = %d, want <= 4096", len(maxEncoded))
	}
	maxDecoded, err := verifySignedWaitCursor(maxEncoded, key[:])
	if err != nil {
		t.Fatalf("verifySignedWaitCursor(max bounds) error = %v", err)
	}
	if maxDecoded.Scope != waitCursorScope(caller, maxProject, maxIDs) || maxDecoded.Sequence != 99 {
		t.Fatalf("maxDecoded = %+v, want matching scope and sequence 99", maxDecoded)
	}
}
