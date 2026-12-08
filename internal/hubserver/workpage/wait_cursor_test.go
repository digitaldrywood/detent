package workpage

import (
	"crypto/sha256"
	"testing"
	"time"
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
	if decoded.Scope == waitCursorScope(caller, "prj_other", []string{"wi_a", "wi_b"}) {
		t.Fatal("scope must bind project_id")
	}
	if decoded.Scope == waitCursorScope(caller, "prj_example", []string{"wi_a"}) {
		t.Fatal("scope must bind work_item_ids")
	}
	if decoded.Scope == waitCursorScope(Caller{Organization: "org_example", CredentialID: "key_2", HostedRole: "member", PrincipalID: "user_1"}, "prj_example", []string{"wi_a", "wi_b"}) {
		t.Fatal("scope must bind credential")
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
}
