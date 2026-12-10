package signing

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type fakeGitHubAccount struct {
	user          GitHubUser
	scopes        string
	token         string
	nextKeyID     int64
	keys          []GitHubSigningKey
	listStatus    int
	createStatus  int
	deleteStatus  int
	createCommit  bool
	deleteCommit  bool
	deleteCalls   []int64
	createCalls   int
	listCalls     int
}

type fakeGitHubSigningServer struct {
	mu       sync.Mutex
	accounts map[string]*fakeGitHubAccount
	server   *httptest.Server
}

func newFakeGitHubSigningServer(t *testing.T, accounts ...*fakeGitHubAccount) *fakeGitHubSigningServer {
	t.Helper()
	fake := &fakeGitHubSigningServer{accounts: make(map[string]*fakeGitHubAccount, len(accounts))}
	for _, acc := range accounts {
		if acc.nextKeyID == 0 {
			acc.nextKeyID = 100
		}
		fake.accounts[acc.token] = acc
	}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeGitHubSigningServer) authority(token string) *GitHubAuthority {
	return NewGitHubAuthority(GitHubAuthorityOptions{
		Host:       "github.com",
		BaseURL:    f.server.URL,
		Token:      func(context.Context) (string, error) { return token, nil },
		HTTPClient: f.server.Client(),
	})
}

func (f *fakeGitHubSigningServer) handle(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	defer f.mu.Unlock()
	acc, ok := f.accounts[token]
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if acc.scopes != "" {
		w.Header().Set("X-OAuth-Scopes", acc.scopes)
	}
	w.Header().Set("Content-Type", "application/json")

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/user":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    acc.user.ID,
			"login": acc.user.Login,
			"name":  acc.user.Name,
			"email": acc.user.Email,
		})
	case r.Method == http.MethodGet && r.URL.Path == "/user/emails":
		_ = json.NewEncoder(w).Encode([]map[string]any{})
	case r.Method == http.MethodGet && r.URL.Path == "/user/ssh_signing_keys":
		acc.listCalls++
		if acc.listStatus != 0 && acc.listStatus != http.StatusOK {
			w.WriteHeader(acc.listStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(acc.keys)
	case r.Method == http.MethodPost && r.URL.Path == "/user/ssh_signing_keys":
		acc.createCalls++
		var req struct {
			Title string `json:"title"`
			Key   string `json:"key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if acc.createCommit {
			acc.nextKeyID++
			acc.keys = append(acc.keys, GitHubSigningKey{ID: acc.nextKeyID, Title: req.Title, Key: req.Key})
		}
		if acc.createStatus != 0 && acc.createStatus != http.StatusCreated {
			w.WriteHeader(acc.createStatus)
			return
		}
		acc.nextKeyID++
		created := GitHubSigningKey{ID: acc.nextKeyID, Title: req.Title, Key: req.Key}
		acc.keys = append(acc.keys, created)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(created)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/user/ssh_signing_keys/"):
		idStr := strings.TrimPrefix(r.URL.Path, "/user/ssh_signing_keys/")
		keyID, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		acc.deleteCalls = append(acc.deleteCalls, keyID)
		if acc.deleteCommit {
			acc.removeKey(keyID)
		}
		if acc.deleteStatus != 0 && acc.deleteStatus != http.StatusNoContent {
			w.WriteHeader(acc.deleteStatus)
			return
		}
		if !acc.removeKey(keyID) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (a *fakeGitHubAccount) removeKey(id int64) bool {
	for i, key := range a.keys {
		if key.ID == id {
			a.keys = append(a.keys[:i], a.keys[i+1:]...)
			return true
		}
	}
	return false
}

func TestSetupManagedSigningEndToEndAndMultiAccountIsolation(t *testing.T) {
	t.Parallel()

	accountA := &fakeGitHubAccount{
		user:   GitHubUser{ID: 101, Login: "alice-example", Name: "Alice Example", Email: "alice@example.invalid"},
		scopes: "repo, read:ssh_signing_key, write:ssh_signing_key",
		token:  "gho_alice_token",
		keys: []GitHubSigningKey{
			{ID: 50, Title: "Detent sprite-alpha signing", Key: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIUnrelatedExistingKey"},
		},
	}
	accountB := &fakeGitHubAccount{
		user:   GitHubUser{ID: 202, Login: "bob-example", Name: "Bob Example", Email: "bob@example.invalid"},
		scopes: "repo, admin:ssh_signing_key",
		token:  "gho_bob_token",
	}
	fake := newFakeGitHubSigningServer(t, accountA, accountB)

	homeA := t.TempDir()
	homeB := t.TempDir()

	resA, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
		MemberName: "sprite-alpha",
		HomeDir:    homeA,
		Authority:  fake.authority(accountA.token),
	})
	if err != nil {
		t.Fatalf("SetupManagedSigning(A) error = %v", err)
	}
	if !resA.CreatedKey || resA.ReusedKey || resA.ReusedManual {
		t.Fatalf("unexpected setup flags for A: %+v", resA)
	}
	if resA.Ownership.GitHubAccount != "alice-example" || resA.Ownership.GitHubKeyID <= 100 || !strings.HasPrefix(resA.Ownership.Fingerprint, "SHA256:") {
		t.Fatalf("unexpected ownership for A: %+v", resA.Ownership)
	}
	if resA.Report.Signing != "ssh" || resA.Report.Identity.Email != "alice@example.invalid" {
		t.Fatalf("unexpected commit report for A: %+v", resA.Report)
	}

	resB, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
		MemberName: "sprite-beta",
		HomeDir:    homeB,
		Authority:  fake.authority(accountB.token),
	})
	if err != nil {
		t.Fatalf("SetupManagedSigning(B) error = %v", err)
	}
	if resB.Ownership.GitHubAccount != "bob-example" || resB.Ownership.Fingerprint == resA.Ownership.Fingerprint {
		t.Fatalf("expected independent key for B, got A=%+v B=%+v", resA.Ownership, resB.Ownership)
	}

	repeatA, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
		MemberName: "sprite-alpha",
		HomeDir:    homeA,
		Authority:  fake.authority(accountA.token),
	})
	if err != nil {
		t.Fatalf("repeat SetupManagedSigning(A) error = %v", err)
	}
	if !repeatA.ReusedKey || repeatA.CreatedKey {
		t.Fatalf("repeat setup should reuse owned key, got %+v", repeatA)
	}
	if repeatA.Ownership.GitHubKeyID != resA.Ownership.GitHubKeyID || repeatA.Ownership.Fingerprint != resA.Ownership.Fingerprint {
		t.Fatalf("repeat setup changed key identity: first=%+v repeat=%+v", resA.Ownership, repeatA.Ownership)
	}
	if accountA.createCalls != 1 || len(accountA.keys) != 2 {
		t.Fatalf("expected 1 create call and 2 keys (1 unrelated + 1 owned), got createCalls=%d keys=%d", accountA.createCalls, len(accountA.keys))
	}

	cleanupRes, err := CleanupManagedSigning(t.Context(), CleanupManagedOptions{
		HomeDir:   homeA,
		Ownership: resA.Ownership,
		Authority: fake.authority(accountA.token),
	})
	if err != nil {
		t.Fatalf("CleanupManagedSigning(A) error = %v", err)
	}
	if cleanupRes.Outcome != CleanupOutcomeCleaned || !cleanupRes.LocalRemoved {
		t.Fatalf("unexpected cleanup result: %+v", cleanupRes)
	}
	if len(accountA.keys) != 1 || accountA.keys[0].ID != 50 {
		t.Fatalf("expected unrelated key with same title (ID 50) to stay untouched, got %+v", accountA.keys)
	}
	if len(accountB.keys) != 1 || accountB.keys[0].ID != resB.Ownership.GitHubKeyID {
		t.Fatalf("expected account B key to remain untouched, got %+v", accountB.keys)
	}
	if _, err := os.Stat(DefaultManagedKeyPath(homeA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected managed private key to be removed, stat err = %v", err)
	}
}

func TestSetupManagedSigningPreservesManualKey(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	manualKey := filepath.Join(home, ".ssh", "manual_ed25519")
	if err := os.MkdirAll(filepath.Dir(manualKey), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", manualKey).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen manual key: %v (%s)", err, string(out))
	}
	gitConfig := filepath.Join(home, ".gitconfig")
	for _, pair := range [][2]string{
		{"user.name", "Manual User"},
		{"user.email", "manual@example.invalid"},
		{"gpg.format", "ssh"},
		{"user.signingkey", manualKey + ".pub"},
		{"commit.gpgsign", "true"},
	} {
		if _, err := runGitConfig(t.Context(), gitConfig, pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}

	res, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
		MemberName: "sprite-manual",
		HomeDir:    home,
		Authority:  nil,
	})
	if err != nil {
		t.Fatalf("SetupManagedSigning with manual key error = %v", err)
	}
	if !res.ReusedManual || res.CreatedKey {
		t.Fatalf("expected manual signing config to be preserved, got %+v", res)
	}
	if res.Report.Signing != "ssh" || res.Report.Identity.Email != "manual@example.invalid" {
		t.Fatalf("unexpected report: %+v", res.Report)
	}
	if _, err := os.Stat(DefaultManagedKeyPath(home)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed key should not have been created when manual key works, err = %v", err)
	}
}

func TestSetupManagedSigningPermissionsAndUncertainOutcomes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		token        string
		scopes       string
		listStatus   int
		createStatus int
		createCommit bool
		wantErr      error
		wantCreated  bool
		wantCommand  string
	}{
		{
			name:        "repo-only OAuth scopes refused with setup command",
			token:       "gho_repo_only",
			scopes:      "repo, read:org, gist, workflow",
			wantErr:     ErrInsufficientSigningPermissions,
			wantCommand: SetupSigningCommand,
		},
		{
			name:        "GitHub App installation token refused",
			token:       "ghs_installation_token",
			scopes:      "",
			wantErr:     ErrInsufficientSigningPermissions,
			wantCommand: SetupSigningCommand,
		},
		{
			name:        "forbidden signing key endpoint refused",
			token:       "github_pat_repo_only",
			scopes:      "",
			listStatus:  http.StatusForbidden,
			wantErr:     ErrInsufficientSigningPermissions,
			wantCommand: SetupSigningCommand,
		},
		{
			name:         "uncertain POST reconciled when key committed",
			token:        "gho_uncertain_ok",
			scopes:       "read:ssh_signing_key, write:ssh_signing_key",
			createStatus: http.StatusBadGateway,
			createCommit: true,
			wantCreated:  true,
		},
		{
			name:         "uncertain POST without commit returns uncertain error",
			token:        "gho_uncertain_fail",
			scopes:       "read:ssh_signing_key, write:ssh_signing_key",
			createStatus: http.StatusBadGateway,
			createCommit: false,
			wantErr:      ErrSigningKeyWriteUncertain,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			acc := &fakeGitHubAccount{
				user:         GitHubUser{ID: 303, Login: "perm-user", Name: "Perm User", Email: "perm@example.invalid"},
				scopes:       tc.scopes,
				token:        tc.token,
				listStatus:   tc.listStatus,
				createStatus: tc.createStatus,
				createCommit: tc.createCommit,
			}
			fake := newFakeGitHubSigningServer(t, acc)
			home := t.TempDir()
			res, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
				MemberName: "sprite-perm",
				HomeDir:    home,
				Authority:  fake.authority(tc.token),
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("error = %v, want %v", err, tc.wantErr)
				}
				if tc.wantCommand != "" && !strings.Contains(err.Error(), tc.wantCommand) {
					t.Fatalf("error %q missing supported setup command %q", err.Error(), tc.wantCommand)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error = %v", err)
			}
			if res.CreatedKey != tc.wantCreated || res.Ownership.GitHubKeyID <= 0 {
				t.Fatalf("unexpected result: %+v", res)
			}
		})
	}
}

func TestSetupManagedSigningPartialRollback(t *testing.T) {
	t.Parallel()

	t.Run("rolls back created GitHub key when ownership recording fails", func(t *testing.T) {
		t.Parallel()
		acc := &fakeGitHubAccount{
			user:   GitHubUser{ID: 401, Login: "rollback-user", Name: "Rollback User", Email: "rollback@example.invalid"},
			scopes: "read:ssh_signing_key, write:ssh_signing_key",
			token:  "gho_rollback_ok",
		}
		fake := newFakeGitHubSigningServer(t, acc)
		recordErr := errors.New("hub persistence unavailable")
		_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
			MemberName: "sprite-rollback",
			HomeDir:    t.TempDir(),
			Authority:  fake.authority(acc.token),
			RecordOwnership: func(context.Context, ManagedKeyOwnership) error {
				return recordErr
			},
		})
		if !errors.Is(err, recordErr) {
			t.Fatalf("error = %v, want %v", err, recordErr)
		}
		if errors.Is(err, ErrManagedSigningRollbackUncertain) {
			t.Fatalf("expected clean rollback, got %v", err)
		}
		if len(acc.keys) != 0 || len(acc.deleteCalls) != 1 {
			t.Fatalf("expected created key to be rolled back, keys=%+v deleteCalls=%+v", acc.keys, acc.deleteCalls)
		}
	})

	t.Run("reports uncertain rollback when rollback delete fails", func(t *testing.T) {
		t.Parallel()
		acc := &fakeGitHubAccount{
			user:         GitHubUser{ID: 402, Login: "rollback-fail", Name: "Rollback Fail", Email: "rollback-fail@example.invalid"},
			scopes:       "read:ssh_signing_key, write:ssh_signing_key",
			token:        "gho_rollback_fail",
			deleteStatus: http.StatusInternalServerError,
		}
		fake := newFakeGitHubSigningServer(t, acc)
		recordErr := errors.New("hub persistence unavailable")
		_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
			MemberName: "sprite-rollback-fail",
			HomeDir:    t.TempDir(),
			Authority:  fake.authority(acc.token),
			RecordOwnership: func(context.Context, ManagedKeyOwnership) error {
				return recordErr
			},
		})
		if !errors.Is(err, recordErr) || !errors.Is(err, ErrManagedSigningRollbackUncertain) {
			t.Fatalf("expected both recordErr and ErrManagedSigningRollbackUncertain, got %v", err)
		}
		if len(acc.keys) != 1 {
			t.Fatalf("expected uncleaned key to remain visible, got %+v", acc.keys)
		}
	})
}

func TestCleanupManagedSigningTruthfulOutcomes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		initialKeys    []GitHubSigningKey
		accountLogin   string
		deleteStatus   int
		deleteCommit   bool
		listStatus     int
		nilAuthority   bool
		wantOutcome    CleanupOutcome
		wantAlreadyDel bool
		wantErr        error
	}{
		{
			name:           "already deleted key verified absent via list",
			accountLogin:   "owner-user",
			deleteStatus:   http.StatusNotFound,
			listStatus:     http.StatusOK,
			wantOutcome:    CleanupOutcomeCleaned,
			wantAlreadyDel: true,
		},
		{
			name:         "404 delete with 403 list does not falsely claim cleaned",
			accountLogin: "owner-user",
			deleteStatus: http.StatusNotFound,
			listStatus:   http.StatusForbidden,
			wantOutcome:  CleanupOutcomePending,
			wantErr:      ErrInsufficientSigningPermissions,
		},
		{
			name:           "uncertain delete reconciled as gone",
			accountLogin:   "owner-user",
			initialKeys:    []GitHubSigningKey{{ID: 777, Title: "Detent sprite-1 signing", Key: "ssh-ed25519 AAAA"}},
			deleteStatus:   http.StatusBadGateway,
			deleteCommit:   true,
			wantOutcome:    CleanupOutcomeCleaned,
			wantAlreadyDel: true,
		},
		{
			name:         "uncertain delete still present remains pending",
			accountLogin: "owner-user",
			initialKeys:  []GitHubSigningKey{{ID: 777, Title: "Detent sprite-1 signing", Key: "ssh-ed25519 AAAA"}},
			deleteStatus: http.StatusBadGateway,
			deleteCommit: false,
			wantOutcome:  CleanupOutcomePending,
			wantErr:      ErrSigningKeyWriteUncertain,
		},
		{
			name:         "uncertain delete with failed list stays uncertain",
			accountLogin: "owner-user",
			initialKeys:  []GitHubSigningKey{{ID: 777, Title: "Detent sprite-1 signing", Key: "ssh-ed25519 AAAA"}},
			deleteStatus: http.StatusBadGateway,
			listStatus:   http.StatusBadGateway,
			wantOutcome:  CleanupOutcomeUncertain,
			wantErr:      ErrSigningKeyWriteUncertain,
		},
		{
			name:         "account mismatch refuses deletion",
			accountLogin: "different-user",
			initialKeys:  []GitHubSigningKey{{ID: 777, Title: "Detent sprite-1 signing", Key: "ssh-ed25519 AAAA"}},
			wantOutcome:  CleanupOutcomePending,
			wantErr:      ErrSigningKeyAccountMismatch,
		},
		{
			name:         "unavailable authority stays pending",
			nilAuthority: true,
			wantOutcome:  CleanupOutcomePending,
			wantErr:      ErrSigningKeyAuthorityUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var authority SigningKeyAuthority
			if !tc.nilAuthority {
				acc := &fakeGitHubAccount{
					user:         GitHubUser{ID: 501, Login: tc.accountLogin, Name: "Owner", Email: "owner@example.invalid"},
					scopes:       "read:ssh_signing_key, write:ssh_signing_key",
					token:        "gho_cleanup",
					keys:         tc.initialKeys,
					deleteStatus: tc.deleteStatus,
					deleteCommit: tc.deleteCommit,
					listStatus:   tc.listStatus,
				}
				fake := newFakeGitHubSigningServer(t, acc)
				authority = fake.authority(acc.token)
			}
			res, err := CleanupManagedSigning(t.Context(), CleanupManagedOptions{
				Ownership: ManagedKeyOwnership{
					GitHubHost:    "github.com",
					GitHubAccount: "owner-user",
					GitHubKeyID:   777,
					Fingerprint:   "SHA256:example",
				},
				Authority: authority,
			})
			if res.Outcome != tc.wantOutcome {
				t.Fatalf("outcome = %q, want %q (err=%v)", res.Outcome, tc.wantOutcome, err)
			}
			if res.AlreadyDeleted != tc.wantAlreadyDel {
				t.Fatalf("AlreadyDeleted = %t, want %t", res.AlreadyDeleted, tc.wantAlreadyDel)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("error = %v, want %v", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("unexpected error = %v", err)
			}
		})
	}
}
