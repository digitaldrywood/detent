package apikey

import (
	"strings"
	"testing"
)

func TestGenerateTokenFormatAndChecksum(t *testing.T) {
	t.Parallel()

	token, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken() error = %v", err)
	}
	if len(token) != len(TokenPrefix)+43+6 {
		t.Fatalf("token length = %d, want %d", len(token), len(TokenPrefix)+43+6)
	}
	if err := ValidateTokenFormat(token); err != nil {
		t.Fatalf("ValidateTokenFormat(valid) error = %v", err)
	}
	if strings.Contains(strings.TrimPrefix(token, TokenPrefix), "_") {
		t.Fatalf("token body contains underscore: %q", token)
	}

	replacement := "0"
	if strings.HasSuffix(token, replacement) {
		replacement = "1"
	}
	tampered := token[:len(token)-1] + replacement
	if err := ValidateTokenFormat(tampered); err == nil {
		t.Fatalf("ValidateTokenFormat(tampered) error = nil, want checksum failure")
	}
}

func TestScopeHierarchy(t *testing.T) {
	t.Parallel()

	if !HasScope([]string{"admin"}, ScopeRead) || !HasScope([]string{"admin"}, ScopeWrite) || !HasScope([]string{"admin"}, ScopeAdmin) {
		t.Fatalf("admin should satisfy read, write, and admin")
	}
	if !HasScope([]string{"write"}, ScopeRead) || !HasScope([]string{"write"}, ScopeWrite) || HasScope([]string{"write"}, ScopeAdmin) {
		t.Fatalf("write hierarchy mismatch")
	}
}
