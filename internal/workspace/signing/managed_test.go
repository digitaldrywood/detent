package signing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeGitHubAccount struct {
	user         GitHubUser
	scopes       string
	token        string
	nextKeyID    int64
	keys         []GitHubSigningKey
	listStatus   int
	createStatus int
	deleteStatus int
	createCommit bool
	deleteCommit bool
	deleteCalls  []int64
	createCalls  int
	listCalls    int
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
		perPage := 100
		if raw := r.URL.Query().Get("per_page"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				perPage = n
			}
		}
		page := 1
		if raw := r.URL.Query().Get("page"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				page = n
			}
		}
		start := (page - 1) * perPage
		if start >= len(acc.keys) {
			_ = json.NewEncoder(w).Encode([]GitHubSigningKey{})
			return
		}
		end := min(start+perPage, len(acc.keys))
		if end < len(acc.keys) {
			w.Header().Set("Link", fmt.Sprintf(`<%s/user/ssh_signing_keys?per_page=%d&page=%d>; rel="next"`, f.server.URL, perPage, page+1))
		}
		_ = json.NewEncoder(w).Encode(acc.keys[start:end])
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
		scopes: "repo, admin:ssh_signing_key",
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
		MemberName:        "sprite-alpha",
		HomeDir:           homeA,
		Authority:         fake.authority(accountA.token),
		ExistingOwnership: &resA.Ownership,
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

	t.Run("refuses to overwrite temporarily unavailable manual signer at another path", func(t *testing.T) {
		t.Parallel()
		unavailableHome := t.TempDir()
		missingManualKey := filepath.Join(unavailableHome, ".ssh", "manual_offline_ed25519.pub")
		unavailableGitConfig := filepath.Join(unavailableHome, ".gitconfig")
		for _, pair := range [][2]string{
			{"user.name", "Manual User"},
			{"user.email", "manual@example.invalid"},
			{"gpg.format", "ssh"},
			{"user.signingkey", missingManualKey},
			{"commit.gpgsign", "true"},
		} {
			if _, err := runGitConfig(t.Context(), unavailableGitConfig, pair[0], pair[1]); err != nil {
				t.Fatal(err)
			}
		}
		acc := &fakeGitHubAccount{
			user:   GitHubUser{ID: 704, Login: "manual-user", Name: "Manual User", Email: "manual@example.invalid"},
			scopes: "admin:ssh_signing_key",
			token:  "gho_manual_unavailable",
		}
		fake := newFakeGitHubSigningServer(t, acc)
		recorded := false
		_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
			MemberName:    "sprite-manual-unavailable",
			HomeDir:       unavailableHome,
			GitConfigPath: unavailableGitConfig,
			Authority:     fake.authority(acc.token),
			RecordOwnership: func(context.Context, ManagedKeyOwnership) error {
				recorded = true
				return nil
			},
		})
		if !errors.Is(err, ErrSigningKeyNotOwned) {
			t.Fatalf("SetupManagedSigning with temporarily unavailable manual signer error = %v, want ErrSigningKeyNotOwned", err)
		}
		if recorded || acc.createCalls != 0 || len(acc.deleteCalls) != 0 {
			t.Fatalf("expected no Hub ownership write or GitHub mutation, recorded=%t createCalls=%d deleteCalls=%v", recorded, acc.createCalls, acc.deleteCalls)
		}
		if fileExistsAt(DefaultManagedKeyPath(unavailableHome)) || fileExistsAt(DefaultManagedKeyPath(unavailableHome)+".pub") {
			t.Fatal("managed key files must not be created when manual signing config is unavailable")
		}
		gotKey, err := runGitConfig(t.Context(), unavailableGitConfig, "--get", "user.signingkey")
		if err != nil || strings.TrimSpace(gotKey) != missingManualKey {
			t.Fatalf("manual user.signingkey was overwritten: got %q (err=%v), want %q", gotKey, err, missingManualKey)
		}
		gotSign, err := runGitConfig(t.Context(), unavailableGitConfig, "--bool", "--get", "commit.gpgsign")
		if err != nil || strings.TrimSpace(gotSign) != "true" {
			t.Fatalf("manual commit.gpgsign was modified: got %q (err=%v)", gotSign, err)
		}
	})

	for _, tc := range []struct {
		name    string
		gpgsign string
	}{
		{name: "commit.gpgsign unset", gpgsign: ""},
		{name: "commit.gpgsign false", gpgsign: "false"},
	} {
		t.Run("refuses to overwrite manual user.signingkey with "+tc.name, func(t *testing.T) {
			t.Parallel()
			manualExplicitHome := t.TempDir()
			manualExplicitKey := filepath.Join(manualExplicitHome, ".ssh", "manual_explicit_ed25519")
			if err := os.MkdirAll(filepath.Dir(manualExplicitKey), 0o700); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", manualExplicitKey).CombinedOutput(); err != nil {
				t.Fatalf("ssh-keygen manual explicit key: %v (%s)", err, string(out))
			}
			explicitGitConfig := filepath.Join(manualExplicitHome, ".gitconfig")
			pairs := [][2]string{
				{"user.name", "Manual Explicit"},
				{"user.email", "manual-explicit@example.invalid"},
				{"gpg.format", "ssh"},
				{"user.signingkey", manualExplicitKey + ".pub"},
			}
			if tc.gpgsign != "" {
				pairs = append(pairs, [2]string{"commit.gpgsign", tc.gpgsign})
			}
			for _, pair := range pairs {
				if _, err := runGitConfig(t.Context(), explicitGitConfig, pair[0], pair[1]); err != nil {
					t.Fatal(err)
				}
			}
			acc := &fakeGitHubAccount{
				user:   GitHubUser{ID: 705, Login: "manual-explicit", Name: "Manual Explicit", Email: "manual-explicit@example.invalid"},
				scopes: "admin:ssh_signing_key",
				token:  "gho_manual_explicit",
			}
			fake := newFakeGitHubSigningServer(t, acc)
			recorded := false
			_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
				MemberName:    "sprite-manual-explicit",
				HomeDir:       manualExplicitHome,
				GitConfigPath: explicitGitConfig,
				Authority:     fake.authority(acc.token),
				RecordOwnership: func(context.Context, ManagedKeyOwnership) error {
					recorded = true
					return nil
				},
			})
			if !errors.Is(err, ErrSigningKeyNotOwned) {
				t.Fatalf("SetupManagedSigning with manual user.signingkey (%s) error = %v, want ErrSigningKeyNotOwned", tc.name, err)
			}
			if recorded || acc.createCalls != 0 || len(acc.deleteCalls) != 0 {
				t.Fatalf("expected no Hub ownership write or GitHub mutation, recorded=%t createCalls=%d deleteCalls=%v", recorded, acc.createCalls, acc.deleteCalls)
			}
			if fileExistsAt(DefaultManagedKeyPath(manualExplicitHome)) || fileExistsAt(DefaultManagedKeyPath(manualExplicitHome)+".pub") {
				t.Fatal("managed key files must not be created when manual user.signingkey is configured")
			}
			gotKey, err := runGitConfig(t.Context(), explicitGitConfig, "--get", "user.signingkey")
			if err != nil || strings.TrimSpace(gotKey) != manualExplicitKey+".pub" {
				t.Fatalf("manual user.signingkey was overwritten: got %q (err=%v), want %q", gotKey, err, manualExplicitKey+".pub")
			}
			gotSign, hasSign, err := getGitConfigWithFlags(t.Context(), explicitGitConfig, "--bool", "--get", "commit.gpgsign")
			if err != nil {
				t.Fatalf("read commit.gpgsign: %v", err)
			}
			if tc.gpgsign == "" && hasSign {
				t.Fatalf("commit.gpgsign should remain unset, got %q", gotSign)
			}
			if tc.gpgsign != "" && (!hasSign || gotSign != tc.gpgsign) {
				t.Fatalf("commit.gpgsign = %q (present=%t), want %q", gotSign, hasSign, tc.gpgsign)
			}
		})
	}

	t.Run("preserves manually registered key at default path without prior Detent ownership", func(t *testing.T) {
		t.Parallel()
		defaultHome := t.TempDir()
		defaultKey := DefaultManagedKeyPath(defaultHome)
		if err := os.MkdirAll(filepath.Dir(defaultKey), 0o700); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", defaultKey).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen default manual key: %v (%s)", err, string(out))
		}
		pubBytes, err := os.ReadFile(defaultKey + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		defaultGitConfig := filepath.Join(defaultHome, ".gitconfig")
		for _, pair := range [][2]string{
			{"user.name", "Trial User"},
			{"user.email", "trial@example.invalid"},
			{"gpg.format", "ssh"},
			{"user.signingkey", defaultKey + ".pub"},
			{"commit.gpgsign", "true"},
		} {
			if _, err := runGitConfig(t.Context(), defaultGitConfig, pair[0], pair[1]); err != nil {
				t.Fatal(err)
			}
		}
		acc := &fakeGitHubAccount{
			user:   GitHubUser{ID: 701, Login: "trial-user", Name: "Trial User", Email: "trial@example.invalid"},
			scopes: "admin:ssh_signing_key",
			token:  "gho_trial",
			keys:   []GitHubSigningKey{{ID: 1290086, Title: "Detent sprite-ready-canary signing", Key: normalizePublicKey(string(pubBytes))}},
		}
		fake := newFakeGitHubSigningServer(t, acc)
		recorded := false
		got, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
			MemberName: "sprite-ready-canary",
			HomeDir:    defaultHome,
			Authority:  fake.authority(acc.token),
			RecordOwnership: func(context.Context, ManagedKeyOwnership) error {
				recorded = true
				return nil
			},
		})
		if err != nil {
			t.Fatalf("SetupManagedSigning at default manual path error = %v", err)
		}
		if !got.ReusedManual || got.CreatedKey || got.ReusedKey || got.Ownership.GitHubKeyID != 0 {
			t.Fatalf("expected manual key at default path to be preserved without claiming ownership, got %+v", got)
		}
		if recorded {
			t.Fatal("manual key at default path must not be recorded as Detent ownership")
		}
	})

	t.Run("refuses to adopt pre-existing GitHub key without prior member ownership", func(t *testing.T) {
		t.Parallel()
		unownedHome := t.TempDir()
		unownedKey := DefaultManagedKeyPath(unownedHome)
		if err := os.MkdirAll(filepath.Dir(unownedKey), 0o700); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", unownedKey).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen unowned key: %v (%s)", err, string(out))
		}
		pubBytes, err := os.ReadFile(unownedKey + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		acc := &fakeGitHubAccount{
			user:   GitHubUser{ID: 702, Login: "trial-user", Name: "Trial User", Email: "trial@example.invalid"},
			scopes: "admin:ssh_signing_key",
			token:  "gho_unowned",
			keys:   []GitHubSigningKey{{ID: 1290086, Title: "Pre-existing user key", Key: normalizePublicKey(string(pubBytes))}},
		}
		fake := newFakeGitHubSigningServer(t, acc)
		recorded := false
		_, err = SetupManagedSigning(t.Context(), SetupManagedOptions{
			MemberName: "sprite-unowned",
			HomeDir:    unownedHome,
			Authority:  fake.authority(acc.token),
			RecordOwnership: func(context.Context, ManagedKeyOwnership) error {
				recorded = true
				return nil
			},
		})
		if !errors.Is(err, ErrSigningKeyNotOwned) {
			t.Fatalf("error = %v, want ErrSigningKeyNotOwned", err)
		}
		if recorded || acc.createCalls != 0 || len(acc.deleteCalls) != 0 {
			t.Fatalf("expected no Hub ownership write or GitHub mutation, recorded=%t createCalls=%d deleteCalls=%v", recorded, acc.createCalls, acc.deleteCalls)
		}
	})

	t.Run("refuses to adopt unconfigured keypair at default path and preserves bytes across setup and retirement", func(t *testing.T) {
		t.Parallel()
		userHome := t.TempDir()
		defaultKey := DefaultManagedKeyPath(userHome)
		if err := os.MkdirAll(filepath.Dir(defaultKey), 0o700); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", defaultKey).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen unconfigured key: %v (%s)", err, string(out))
		}
		origPriv, err := os.ReadFile(defaultKey)
		if err != nil {
			t.Fatal(err)
		}
		origPub, err := os.ReadFile(defaultKey + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		acc := &fakeGitHubAccount{
			user:   GitHubUser{ID: 703, Login: "unconfigured-user", Name: "Unconfigured User", Email: "unconfigured@example.invalid"},
			scopes: "admin:ssh_signing_key",
			token:  "gho_unconfigured",
		}
		fake := newFakeGitHubSigningServer(t, acc)
		recorded := false
		_, err = SetupManagedSigning(t.Context(), SetupManagedOptions{
			MemberName: "sprite-unconfigured",
			HomeDir:    userHome,
			Authority:  fake.authority(acc.token),
			RecordOwnership: func(context.Context, ManagedKeyOwnership) error {
				recorded = true
				return nil
			},
		})
		if !errors.Is(err, ErrSigningKeyNotOwned) {
			t.Fatalf("SetupManagedSigning error = %v, want ErrSigningKeyNotOwned", err)
		}
		if recorded || acc.createCalls != 0 || len(acc.deleteCalls) != 0 {
			t.Fatalf("expected no Hub ownership write or GitHub mutation, recorded=%t createCalls=%d deleteCalls=%v", recorded, acc.createCalls, acc.deleteCalls)
		}
		afterSetupPriv, err := os.ReadFile(defaultKey)
		if err != nil {
			t.Fatal(err)
		}
		afterSetupPub, err := os.ReadFile(defaultKey + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		if string(afterSetupPriv) != string(origPriv) || string(afterSetupPub) != string(origPub) {
			t.Fatal("unconfigured local keypair bytes changed during setup")
		}

		// Retirement cleanup with no owned key must leave the unconfigured local keypair untouched.
		cleanRes, cleanErr := CleanupManagedSigning(t.Context(), CleanupManagedOptions{
			HomeDir:   userHome,
			Authority: fake.authority(acc.token),
		})
		if cleanErr != nil || cleanRes.Outcome != CleanupOutcomeNotRequired || cleanRes.LocalRemoved {
			t.Fatalf("unexpected cleanup result for unowned key: res=%+v err=%v", cleanRes, cleanErr)
		}
		afterRetirePriv, err := os.ReadFile(defaultKey)
		if err != nil {
			t.Fatal(err)
		}
		afterRetirePub, err := os.ReadFile(defaultKey + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		if string(afterRetirePriv) != string(origPriv) || string(afterRetirePub) != string(origPub) {
			t.Fatal("unconfigured local keypair bytes changed during retirement")
		}
	})

	t.Run("preserves effective manual signing from XDG and included git configs", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			setup       func(t *testing.T, home string) (explicitGitConfig string)
			wantErr     error
			wantReused  bool
			wantEmail   string
			wantNoFile  bool
			wantCreated bool
		}{
			{
				name: "XDG config with working manual ssh signing",
				setup: func(t *testing.T, home string) string {
					manualKey := filepath.Join(home, ".ssh", "xdg_manual_ed25519")
					if err := os.MkdirAll(filepath.Dir(manualKey), 0o700); err != nil {
						t.Fatal(err)
					}
					if out, err := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", manualKey).CombinedOutput(); err != nil {
						t.Fatalf("ssh-keygen xdg manual key: %v (%s)", err, string(out))
					}
					xdgCfg := filepath.Join(home, ".config", "git", "config")
					if err := os.MkdirAll(filepath.Dir(xdgCfg), 0o755); err != nil {
						t.Fatal(err)
					}
					content := "[user]\n\tname = XDG User\n\temail = xdg@example.invalid\n\tsigningkey = " + manualKey + ".pub\n[gpg]\n\tformat = ssh\n[commit]\n\tgpgsign = true\n"
					if err := os.WriteFile(xdgCfg, []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
					return ""
				},
				wantReused: true,
				wantEmail:  "xdg@example.invalid",
				wantNoFile: true,
			},
			{
				name: "XDG config with manual signingkey and commit.gpgsign unset",
				setup: func(t *testing.T, home string) string {
					xdgCfg := filepath.Join(home, ".config", "git", "config")
					if err := os.MkdirAll(filepath.Dir(xdgCfg), 0o755); err != nil {
						t.Fatal(err)
					}
					content := "[user]\n\tname = XDG User\n\temail = xdg@example.invalid\n\tsigningkey = ~/.ssh/manual_disabled.pub\n"
					if err := os.WriteFile(xdgCfg, []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
					return ""
				},
				wantErr:    ErrSigningKeyNotOwned,
				wantNoFile: true,
			},
			{
				name: "simultaneous XDG manual signing and traditional gitconfig preserves XDG signer",
				setup: func(t *testing.T, home string) string {
					manualKey := filepath.Join(home, ".ssh", "xdg_both_manual_ed25519")
					if err := os.MkdirAll(filepath.Dir(manualKey), 0o700); err != nil {
						t.Fatal(err)
					}
					if out, err := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", manualKey).CombinedOutput(); err != nil {
						t.Fatalf("ssh-keygen xdg both manual key: %v (%s)", err, string(out))
					}
					xdgCfg := filepath.Join(home, ".config", "git", "config")
					if err := os.MkdirAll(filepath.Dir(xdgCfg), 0o755); err != nil {
						t.Fatal(err)
					}
					xdgContent := "[user]\n\tsigningkey = " + manualKey + ".pub\n[gpg]\n\tformat = ssh\n[commit]\n\tgpgsign = true\n"
					if err := os.WriteFile(xdgCfg, []byte(xdgContent), 0o600); err != nil {
						t.Fatal(err)
					}
					mainCfg := filepath.Join(home, ".gitconfig")
					mainContent := "[user]\n\tname = Both User\n\temail = both@example.invalid\n"
					if err := os.WriteFile(mainCfg, []byte(mainContent), 0o600); err != nil {
						t.Fatal(err)
					}
					return ""
				},
				wantReused: true,
				wantEmail:  "both@example.invalid",
			},
			{
				name: "simultaneous XDG manual signingkey without gpgsign and traditional gitconfig fails closed",
				setup: func(t *testing.T, home string) string {
					xdgCfg := filepath.Join(home, ".config", "git", "config")
					if err := os.MkdirAll(filepath.Dir(xdgCfg), 0o755); err != nil {
						t.Fatal(err)
					}
					xdgContent := "[user]\n\tsigningkey = ~/.ssh/xdg_both_disabled.pub\n"
					if err := os.WriteFile(xdgCfg, []byte(xdgContent), 0o600); err != nil {
						t.Fatal(err)
					}
					mainCfg := filepath.Join(home, ".gitconfig")
					mainContent := "[user]\n\tname = Both User\n\temail = both@example.invalid\n"
					if err := os.WriteFile(mainCfg, []byte(mainContent), 0o600); err != nil {
						t.Fatal(err)
					}
					return ""
				},
				wantErr: ErrSigningKeyNotOwned,
			},
			{
				name: "included config from default gitconfig with working manual ssh signing",
				setup: func(t *testing.T, home string) string {
					manualKey := filepath.Join(home, ".ssh", "inc_manual_ed25519")
					if err := os.MkdirAll(filepath.Dir(manualKey), 0o700); err != nil {
						t.Fatal(err)
					}
					if out, err := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", manualKey).CombinedOutput(); err != nil {
						t.Fatalf("ssh-keygen include manual key: %v (%s)", err, string(out))
					}
					incCfg := filepath.Join(home, "manual-signing.gitconfig")
					incContent := "[user]\n\tname = Included User\n\temail = included@example.invalid\n\tsigningkey = " + manualKey + ".pub\n[gpg]\n\tformat = ssh\n[commit]\n\tgpgsign = true\n"
					if err := os.WriteFile(incCfg, []byte(incContent), 0o600); err != nil {
						t.Fatal(err)
					}
					mainCfg := filepath.Join(home, ".gitconfig")
					if err := os.WriteFile(mainCfg, []byte("[include]\n\tpath = ~/manual-signing.gitconfig\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					return ""
				},
				wantReused: true,
				wantEmail:  "included@example.invalid",
			},
			{
				name: "included config from explicit gitconfig with manual signingkey and commit.gpgsign false",
				setup: func(t *testing.T, home string) string {
					incCfg := filepath.Join(home, "extra.gitconfig")
					incContent := "[user]\n\tsigningkey = ~/.ssh/included_disabled.pub\n[commit]\n\tgpgsign = false\n"
					if err := os.WriteFile(incCfg, []byte(incContent), 0o600); err != nil {
						t.Fatal(err)
					}
					explicitCfg := filepath.Join(home, "custom.gitconfig")
					if err := os.WriteFile(explicitCfg, []byte("[include]\n\tpath = extra.gitconfig\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					return explicitCfg
				},
				wantErr: ErrSigningKeyNotOwned,
			},
			{
				name: "XDG config with identity only allows managed signing and preserves XDG identity",
				setup: func(t *testing.T, home string) string {
					xdgCfg := filepath.Join(home, ".config", "git", "config")
					if err := os.MkdirAll(filepath.Dir(xdgCfg), 0o755); err != nil {
						t.Fatal(err)
					}
					content := "[user]\n\tname = XDG Identity\n\temail = xdg-managed@example.invalid\n"
					if err := os.WriteFile(xdgCfg, []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
					return ""
				},
				wantCreated: true,
				wantEmail:   "xdg-managed@example.invalid",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				caseHome := t.TempDir()
				explicitCfg := tc.setup(t, caseHome)
				acc := &fakeGitHubAccount{
					user:   GitHubUser{ID: 710, Login: "xdg-user", Name: "GitHub User", Email: "xdg-managed@example.invalid"},
					scopes: "admin:ssh_signing_key",
					token:  "gho_xdg_case",
				}
				fake := newFakeGitHubSigningServer(t, acc)
				recorded := false
				got, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
					MemberName:    "sprite-xdg",
					HomeDir:       caseHome,
					GitConfigPath: explicitCfg,
					Authority:     fake.authority(acc.token),
					RecordOwnership: func(context.Context, ManagedKeyOwnership) error {
						recorded = true
						return nil
					},
				})
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("SetupManagedSigning() error = %v, want %v", err, tc.wantErr)
					}
					if recorded || acc.createCalls != 0 || len(acc.deleteCalls) != 0 {
						t.Fatalf("expected no Hub/GitHub writes, recorded=%t createCalls=%d deleteCalls=%v", recorded, acc.createCalls, acc.deleteCalls)
					}
					if fileExistsAt(DefaultManagedKeyPath(caseHome)) || fileExistsAt(DefaultManagedKeyPath(caseHome)+".pub") {
						t.Fatal("managed key files must not be created when effective manual signing exists")
					}
				} else if err != nil {
					t.Fatalf("SetupManagedSigning() error = %v", err)
				}
				if tc.wantReused {
					if !got.ReusedManual || got.CreatedKey || got.ReusedKey || got.Ownership.GitHubKeyID != 0 {
						t.Fatalf("expected manual signing preserved, got %+v", got)
					}
					if got.Report.Signing != "ssh" || got.Report.Identity.Email != tc.wantEmail {
						t.Fatalf("unexpected report: %+v", got.Report)
					}
					if recorded || acc.createCalls != 0 {
						t.Fatalf("expected no Hub/GitHub writes, recorded=%t createCalls=%d", recorded, acc.createCalls)
					}
					if fileExistsAt(DefaultManagedKeyPath(caseHome)) {
						t.Fatal("managed key must not be created when manual signing is preserved")
					}
				}
				if tc.wantCreated {
					if !got.CreatedKey || got.ReusedManual || got.Report.Signing != "ssh" || got.Report.Identity.Email != tc.wantEmail {
						t.Fatalf("expected managed signing with XDG identity, got %+v", got)
					}
					if !recorded || acc.createCalls != 1 {
						t.Fatalf("expected one Hub/GitHub write, recorded=%t createCalls=%d", recorded, acc.createCalls)
					}
					_, hasDirectEmail, emailErr := getGitConfig(t.Context(), filepath.Join(caseHome, ".gitconfig"), "user.email")
					if emailErr != nil || hasDirectEmail {
						t.Fatalf("expected user.email to remain in XDG config without duplicating into .gitconfig, hasDirectEmail=%t err=%v", hasDirectEmail, emailErr)
					}
				}
				if tc.wantNoFile && fileExistsAt(filepath.Join(caseHome, ".gitconfig")) {
					t.Fatal("expected ~/.gitconfig not to be created when manual signing lives in XDG config")
				}
			})
		}
	})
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
			name:        "write without admin:ssh_signing_key refused because deletion requires admin scope",
			token:       "gho_write_only",
			scopes:      "read:ssh_signing_key, write:ssh_signing_key",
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
			scopes:       "admin:ssh_signing_key",
			createStatus: http.StatusBadGateway,
			createCommit: true,
			wantCreated:  true,
		},
		{
			name:         "uncertain POST without commit returns uncertain error",
			token:        "gho_uncertain_fail",
			scopes:       "admin:ssh_signing_key",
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

	t.Run("uncertain create keeps fingerprint recoverable when delayed commit appears after empty list", func(t *testing.T) {
		t.Parallel()
		acc := &fakeGitHubAccount{
			user:         GitHubUser{ID: 304, Login: "delayed-user", Name: "Delayed User", Email: "delayed@example.invalid"},
			scopes:       "admin:ssh_signing_key",
			token:        "gho_delayed_commit",
			createStatus: http.StatusBadGateway,
			createCommit: false,
		}
		fake := newFakeGitHubSigningServer(t, acc)
		home := t.TempDir()
		var transitions []ManagedKeyOwnership
		_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
			MemberName: "sprite-delayed",
			HomeDir:    home,
			Authority:  fake.authority(acc.token),
			RecordOwnership: func(_ context.Context, owned ManagedKeyOwnership) error {
				transitions = append(transitions, owned)
				return nil
			},
		})
		if !errors.Is(err, ErrSigningKeyWriteUncertain) {
			t.Fatalf("SetupManagedSigning error = %v, want ErrSigningKeyWriteUncertain", err)
		}
		if len(transitions) != 2 || transitions[0].State != "creating" || transitions[1].State != "cleanup_uncertain" {
			t.Fatalf("expected creating -> cleanup_uncertain transitions (never cleaned), got %+v", transitions)
		}
		retained := transitions[1]
		if retained.GitHubKeyID != 0 || !strings.HasPrefix(retained.Fingerprint, "SHA256:") {
			t.Fatalf("expected recoverable fingerprint with key ID 0, got %+v", retained)
		}

		// Rerunning setup before the delayed create becomes visible must reconcile the outstanding
		// fingerprint first instead of issuing another POST or recording cleaned on a definite rejection.
		acc.createStatus = http.StatusUnprocessableEntity
		priorCreateCalls := acc.createCalls
		var retryTransitions []ManagedKeyOwnership
		_, retryErr := SetupManagedSigning(t.Context(), SetupManagedOptions{
			MemberName:        "sprite-delayed",
			HomeDir:           home,
			Authority:         fake.authority(acc.token),
			ExistingOwnership: &retained,
			RecordOwnership: func(_ context.Context, owned ManagedKeyOwnership) error {
				retryTransitions = append(retryTransitions, owned)
				return nil
			},
		})
		if !errors.Is(retryErr, ErrSigningKeyWriteUncertain) {
			t.Fatalf("repeat SetupManagedSigning error = %v, want ErrSigningKeyWriteUncertain", retryErr)
		}
		if acc.createCalls != priorCreateCalls {
			t.Fatalf("repeat SetupManagedSigning must not issue another CreateSigningKey while uncertain create is unresolved: got %d, want %d", acc.createCalls, priorCreateCalls)
		}
		if len(retryTransitions) != 0 {
			t.Fatalf("repeat SetupManagedSigning must preserve existing uncertain ownership without recording cleaned: got %+v", retryTransitions)
		}

		// Cleanup before the delayed create becomes visible must stay uncertain, not cleaned.
		earlyClean, earlyErr := CleanupManagedSigning(t.Context(), CleanupManagedOptions{
			HomeDir:   home,
			Ownership: retained,
			Authority: fake.authority(acc.token),
		})
		if !errors.Is(earlyErr, ErrSigningKeyWriteUncertain) || earlyClean.Outcome != CleanupOutcomeUncertain {
			t.Fatalf("expected CleanupOutcomeUncertain before delayed commit appears, got res=%+v err=%v", earlyClean, earlyErr)
		}

		// Now the original POST completes on GitHub and the key becomes visible.
		pubBytes, readErr := os.ReadFile(DefaultManagedKeyPath(home) + ".pub")
		if readErr != nil {
			t.Fatal(readErr)
		}
		fake.mu.Lock()
		acc.nextKeyID++
		delayedID := acc.nextKeyID
		acc.keys = append(acc.keys, GitHubSigningKey{
			ID:    delayedID,
			Title: "Detent sprite-delayed signing",
			Key:   normalizePublicKey(string(pubBytes)),
		})
		fake.mu.Unlock()

		// Cleanup reconciles the delayed key by fingerprint, persists its exact ID before deleting,
		// and recovers cleanly even if the DELETE confirmation is lost after GitHub removes the key.
		fake.mu.Lock()
		acc.deleteStatus = http.StatusBadGateway
		acc.deleteCommit = true
		fake.mu.Unlock()
		var persisted ManagedKeyOwnership
		persistedBeforeDelete := false
		lostConfirmRes, lostConfirmErr := CleanupManagedSigning(t.Context(), CleanupManagedOptions{
			HomeDir:   home,
			Ownership: retained,
			Authority: fake.authority(acc.token),
			RecordOwnership: func(_ context.Context, resolved ManagedKeyOwnership) error {
				fake.mu.Lock()
				deleteCallsAtRecord := len(acc.deleteCalls)
				fake.mu.Unlock()
				persistedBeforeDelete = deleteCallsAtRecord == 0
				persisted = resolved
				return nil
			},
		})
		if lostConfirmErr != nil || lostConfirmRes.Outcome != CleanupOutcomeCleaned {
			t.Fatalf("expected CleanupOutcomeCleaned after reconciling uncertain delete, got res=%+v err=%v", lostConfirmRes, lostConfirmErr)
		}
		if !persistedBeforeDelete || persisted.GitHubKeyID != delayedID || persisted.State != "cleanup_pending" || lostConfirmRes.ResolvedKeyID != delayedID {
			t.Fatalf("expected resolved key ID %d persisted before delete, before=%t persisted=%+v res=%+v", delayedID, persistedBeforeDelete, persisted, lostConfirmRes)
		}
		if len(acc.keys) != 0 || len(acc.deleteCalls) != 1 || acc.deleteCalls[0] != delayedID {
			t.Fatalf("expected exact delayed key %d deleted, keys=%+v deleteCalls=%v", delayedID, acc.keys, acc.deleteCalls)
		}

		// Even if the caller crashes before recording Cleaned, retrying with the persisted ID confirms deletion.
		fake.mu.Lock()
		acc.deleteStatus = 0
		acc.deleteCommit = false
		fake.mu.Unlock()
		retryAfterCrash, retryAfterCrashErr := CleanupManagedSigning(t.Context(), CleanupManagedOptions{
			HomeDir:   home,
			Ownership: persisted,
			Authority: fake.authority(acc.token),
		})
		if retryAfterCrashErr != nil || retryAfterCrash.Outcome != CleanupOutcomeCleaned || !retryAfterCrash.AlreadyDeleted {
			t.Fatalf("expected retry with persisted ID %d to confirm already-deleted, got res=%+v err=%v", delayedID, retryAfterCrash, retryAfterCrashErr)
		}
	})
}

func TestSetupManagedSigningPartialRollback(t *testing.T) {
	t.Parallel()

	t.Run("stops before external GitHub write when pre-write Hub ownership recording fails", func(t *testing.T) {
		t.Parallel()
		acc := &fakeGitHubAccount{
			user:   GitHubUser{ID: 400, Login: "prewrite-user", Name: "Prewrite User", Email: "prewrite@example.invalid"},
			scopes: "admin:ssh_signing_key",
			token:  "gho_prewrite_fail",
		}
		fake := newFakeGitHubSigningServer(t, acc)
		recordErr := errors.New("hub persistence unavailable")
		_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
			MemberName: "sprite-prewrite",
			HomeDir:    t.TempDir(),
			Authority:  fake.authority(acc.token),
			RecordOwnership: func(context.Context, ManagedKeyOwnership) error {
				return recordErr
			},
		})
		if !errors.Is(err, recordErr) {
			t.Fatalf("error = %v, want %v", err, recordErr)
		}
		if acc.createCalls != 0 || len(acc.keys) != 0 {
			t.Fatalf("GitHub CreateSigningKey must not be called if pre-write Hub recording fails: createCalls=%d keys=%+v", acc.createCalls, acc.keys)
		}
	})

	t.Run("rolls back created GitHub key when active ownership recording fails", func(t *testing.T) {
		t.Parallel()
		acc := &fakeGitHubAccount{
			user:   GitHubUser{ID: 401, Login: "rollback-user", Name: "Rollback User", Email: "rollback@example.invalid"},
			scopes: "admin:ssh_signing_key",
			token:  "gho_rollback_ok",
		}
		fake := newFakeGitHubSigningServer(t, acc)
		recordErr := errors.New("hub persistence unavailable")
		var states []string
		_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
			MemberName: "sprite-rollback",
			HomeDir:    t.TempDir(),
			Authority:  fake.authority(acc.token),
			RecordOwnership: func(_ context.Context, owned ManagedKeyOwnership) error {
				states = append(states, owned.State)
				if owned.State == "active" {
					return recordErr
				}
				return nil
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
		if len(states) != 3 || states[0] != "creating" || states[1] != "active" || states[2] != "cleaned" {
			t.Fatalf("expected creating -> active -> cleaned ownership transitions, got %v", states)
		}
	})

	t.Run("retains durable pre-write ownership for retirement when active recording and rollback both fail", func(t *testing.T) {
		t.Parallel()
		acc := &fakeGitHubAccount{
			user:         GitHubUser{ID: 402, Login: "rollback-fail", Name: "Rollback Fail", Email: "rollback-fail@example.invalid"},
			scopes:       "admin:ssh_signing_key",
			token:        "gho_rollback_fail",
			deleteStatus: http.StatusInternalServerError,
		}
		fake := newFakeGitHubSigningServer(t, acc)
		recordErr := errors.New("hub persistence unavailable")
		var durableOwnership ManagedKeyOwnership
		_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
			MemberName: "sprite-rollback-fail",
			HomeDir:    t.TempDir(),
			Authority:  fake.authority(acc.token),
			RecordOwnership: func(_ context.Context, owned ManagedKeyOwnership) error {
				if owned.State == "creating" {
					durableOwnership = owned
					return nil
				}
				return recordErr
			},
		})
		if !errors.Is(err, recordErr) || !errors.Is(err, ErrManagedSigningRollbackUncertain) {
			t.Fatalf("expected both recordErr and ErrManagedSigningRollbackUncertain, got %v", err)
		}
		if len(acc.keys) != 1 {
			t.Fatalf("expected uncleaned key to remain visible, got %+v", acc.keys)
		}
		if durableOwnership.State != "creating" || durableOwnership.GitHubAccount != "rollback-fail" || !strings.HasPrefix(durableOwnership.Fingerprint, "SHA256:") {
			t.Fatalf("expected durable pre-write ownership recorded before GitHub write, got %+v", durableOwnership)
		}

		// Later, when GitHub DELETE recovers (even if Sprite disappeared and Hub only has the pre-write record),
		// retirement resolves the exact key by SHA256 fingerprint and deletes it.
		acc.deleteStatus = 0
		cleanupRes, cleanupErr := CleanupManagedSigning(t.Context(), CleanupManagedOptions{
			Ownership: durableOwnership,
			Authority: fake.authority(acc.token),
		})
		if cleanupErr != nil || cleanupRes.Outcome != CleanupOutcomeCleaned {
			t.Fatalf("reconciling pre-write ownership failed: res=%+v err=%v", cleanupRes, cleanupErr)
		}
		if len(acc.keys) != 0 {
			t.Fatalf("expected pre-write key to be reconciled and deleted, keys=%+v", acc.keys)
		}
	})

	t.Run("preserves existing git config when cancellation interrupts config snapshot", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		gitConfig := filepath.Join(home, ".gitconfig")
		for _, pair := range [][2]string{
			{"user.name", "Snapshot User"},
			{"user.email", "snapshot@example.invalid"},
		} {
			if _, err := runGitConfig(t.Context(), gitConfig, pair[0], pair[1]); err != nil {
				t.Fatal(err)
			}
		}
		acc := &fakeGitHubAccount{
			user:   GitHubUser{ID: 403, Login: "snapshot-cancel", Name: "Snapshot User", Email: "snapshot@example.invalid"},
			scopes: "admin:ssh_signing_key",
			token:  "gho_snapshot_cancel",
		}
		fake := newFakeGitHubSigningServer(t, acc)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cancelOnCreate := &hookedSigningAuthority{
			SigningKeyAuthority: fake.authority(acc.token),
			afterCreate: func() {
				cancel()
			},
		}
		_, err := SetupManagedSigning(ctx, SetupManagedOptions{
			MemberName:    "sprite-snapshot-cancel",
			HomeDir:       home,
			GitConfigPath: gitConfig,
			Authority:     cancelOnCreate,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("SetupManagedSigning error = %v, want context.Canceled", err)
		}
		if len(acc.keys) != 0 || len(acc.deleteCalls) != 1 {
			t.Fatalf("expected created GitHub key to be rolled back on snapshot cancellation, keys=%+v deleteCalls=%+v", acc.keys, acc.deleteCalls)
		}
		gotName, err := runGitConfig(t.Context(), gitConfig, "--get", "user.name")
		if err != nil || strings.TrimSpace(gotName) != "Snapshot User" {
			t.Fatalf("pre-existing user.name was lost: got %q (err=%v)", gotName, err)
		}
		gotEmail, err := runGitConfig(t.Context(), gitConfig, "--get", "user.email")
		if err != nil || strings.TrimSpace(gotEmail) != "snapshot@example.invalid" {
			t.Fatalf("pre-existing user.email was lost: got %q (err=%v)", gotEmail, err)
		}
	})

	t.Run("preserves existing git config when git read failure interrupts config snapshot", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		gitConfig := filepath.Join(home, ".gitconfig")
		for _, pair := range [][2]string{
			{"user.name", "Snapshot Readfail"},
			{"user.email", "readfail@example.invalid"},
		} {
			if _, err := runGitConfig(t.Context(), gitConfig, pair[0], pair[1]); err != nil {
				t.Fatal(err)
			}
		}
		acc := &fakeGitHubAccount{
			user:   GitHubUser{ID: 404, Login: "snapshot-readfail", Name: "Snapshot Readfail", Email: "readfail@example.invalid"},
			scopes: "admin:ssh_signing_key",
			token:  "gho_snapshot_readfail",
		}
		fake := newFakeGitHubSigningServer(t, acc)
		corruptContent := "[user]\n\tname = Snapshot Readfail\n\temail = readfail@example.invalid\n[broken\n"
		corruptOnCreate := &hookedSigningAuthority{
			SigningKeyAuthority: fake.authority(acc.token),
			afterCreate: func() {
				if writeErr := os.WriteFile(gitConfig, []byte(corruptContent), 0o600); writeErr != nil {
					t.Errorf("corrupt gitconfig: %v", writeErr)
				}
			},
		}
		_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
			MemberName:    "sprite-snapshot-readfail",
			HomeDir:       home,
			GitConfigPath: gitConfig,
			Authority:     corruptOnCreate,
		})
		if err == nil || !strings.Contains(err.Error(), "snapshot git config") {
			t.Fatalf("SetupManagedSigning error = %v, want snapshot git config error", err)
		}
		if len(acc.keys) != 0 || len(acc.deleteCalls) != 1 {
			t.Fatalf("expected created GitHub key to be rolled back on snapshot read failure, keys=%+v deleteCalls=%+v", acc.keys, acc.deleteCalls)
		}
		rawAfter, readErr := os.ReadFile(gitConfig)
		if readErr != nil {
			t.Fatalf("read gitconfig after failed snapshot: %v", readErr)
		}
		if string(rawAfter) != corruptContent {
			t.Fatalf("gitconfig was unexpectedly modified after snapshot read failure: got %q", string(rawAfter))
		}
	})
}

type hookedSigningAuthority struct {
	SigningKeyAuthority
	afterCreate func()
}

func (h *hookedSigningAuthority) CreateSigningKey(ctx context.Context, title, publicKey string) (GitHubSigningKey, error) {
	key, err := h.SigningKeyAuthority.CreateSigningKey(ctx, title, publicKey)
	if err == nil && h.afterCreate != nil {
		h.afterCreate()
	}
	return key, err
}

func TestNewGitHubAuthorityRejectsInvalidHost(t *testing.T) {
	t.Parallel()
	for _, host := range []string{
		"evil.example/api",
		"user@evil.example",
		"github.com:8443",
		"github.com;id",
		"$(whoami).example",
	} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			tokenCalled := false
			auth := NewGitHubAuthority(GitHubAuthorityOptions{
				Host: host,
				Token: func(context.Context) (string, error) {
					tokenCalled = true
					return "gho_should_not_be_used", nil
				},
			})
			if auth.baseURL != "" {
				t.Fatalf("expected empty baseURL for invalid host %q, got %q", host, auth.baseURL)
			}
			if cmd := auth.setupCommand(); cmd != SetupSigningCommand {
				t.Fatalf("setupCommand(%q) = %q, want %q without invalid host", host, cmd, SetupSigningCommand)
			}
			if _, err := auth.AuthenticatedUser(t.Context()); err == nil {
				t.Fatalf("AuthenticatedUser(%q) succeeded, want invalid host error", host)
			}
			if tokenCalled {
				t.Fatalf("token resolver must not run for invalid host %q", host)
			}
		})
	}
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
					scopes:       "admin:ssh_signing_key",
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

	t.Run("paginated list detects key still present on page 2 after uncertain delete", func(t *testing.T) {
		t.Parallel()
		keys := make([]GitHubSigningKey, 0, 105)
		for i := 1; i <= 104; i++ {
			keys = append(keys, GitHubSigningKey{ID: int64(i), Title: fmt.Sprintf("other-%d", i), Key: "ssh-ed25519 AAAA"})
		}
		keys = append(keys, GitHubSigningKey{ID: 777, Title: "Detent sprite-page2 signing", Key: "ssh-ed25519 AAAApage2"})
		acc := &fakeGitHubAccount{
			user:         GitHubUser{ID: 502, Login: "owner-user", Name: "Owner", Email: "owner@example.invalid"},
			scopes:       "admin:ssh_signing_key",
			token:        "gho_paginated",
			keys:         keys,
			deleteStatus: http.StatusBadGateway,
			deleteCommit: false,
		}
		fake := newFakeGitHubSigningServer(t, acc)
		res, err := CleanupManagedSigning(t.Context(), CleanupManagedOptions{
			Ownership: ManagedKeyOwnership{
				GitHubHost:    "github.com",
				GitHubAccount: "owner-user",
				GitHubKeyID:   777,
				Fingerprint:   "SHA256:examplepage2",
			},
			Authority: fake.authority(acc.token),
		})
		if res.Outcome != CleanupOutcomePending || !errors.Is(err, ErrSigningKeyWriteUncertain) {
			t.Fatalf("expected CleanupOutcomePending with ErrSigningKeyWriteUncertain when key remains on page 2, got res=%+v err=%v", res, err)
		}
		if acc.listCalls < 2 {
			t.Fatalf("expected paginated list to fetch at least 2 pages, listCalls=%d", acc.listCalls)
		}
	})

	t.Run("unowned invocation without key ID or pending fingerprint leaves local key untouched", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		keyPath := DefaultManagedKeyPath(home)
		pubPath := keyPath + ".pub"
		if _, err := ensureManagedKeyPair(t.Context(), keyPath, pubPath, "manual-member", "manual@example.invalid"); err != nil {
			t.Fatal(err)
		}
		gitCfg := filepath.Join(home, ".gitconfig")
		if err := configureGitSigning(t.Context(), home, gitCfg, gitCfg, GitHubUser{Name: "Manual", Email: "manual@example.invalid"}, pubPath); err != nil {
			t.Fatal(err)
		}
		res, err := CleanupManagedSigning(t.Context(), CleanupManagedOptions{
			HomeDir:       home,
			GitConfigPath: gitCfg,
		})
		if err != nil {
			t.Fatalf("CleanupManagedSigning() error = %v", err)
		}
		if res.Outcome != CleanupOutcomeNotRequired || res.LocalRemoved {
			t.Fatalf("expected not_required with LocalRemoved=false, got %+v", res)
		}
		if _, err := os.Stat(keyPath); err != nil {
			t.Fatalf("private key must not be removed without ownership: %v", err)
		}
		if _, err := os.Stat(pubPath); err != nil {
			t.Fatalf("public key must not be removed without ownership: %v", err)
		}
		gotKey, err := runGitConfig(t.Context(), gitCfg, "--get", "user.signingkey")
		if err != nil || strings.TrimSpace(gotKey) != pubPath {
			t.Fatalf("git user.signingkey must remain intact, got %q err=%v", gotKey, err)
		}
	})

	t.Run("replaced or manual key at default path is preserved when fingerprint does not match ownership", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		keyPath := DefaultManagedKeyPath(home)
		pubPath := keyPath + ".pub"
		if _, err := ensureManagedKeyPair(t.Context(), keyPath, pubPath, "replacement-member", "manual@example.invalid"); err != nil {
			t.Fatal(err)
		}
		gitCfg := filepath.Join(home, ".gitconfig")
		if err := configureGitSigning(t.Context(), home, gitCfg, gitCfg, GitHubUser{Name: "Manual", Email: "manual@example.invalid"}, pubPath); err != nil {
			t.Fatal(err)
		}
		acc := &fakeGitHubAccount{
			user:   GitHubUser{ID: 503, Login: "owner-user", Name: "Owner", Email: "owner@example.invalid"},
			scopes: "admin:ssh_signing_key",
			token:  "gho_replace",
			keys:   []GitHubSigningKey{{ID: 888, Title: "Detent sprite-old signing", Key: "ssh-ed25519 AAAAold"}},
		}
		fake := newFakeGitHubSigningServer(t, acc)
		res, err := CleanupManagedSigning(t.Context(), CleanupManagedOptions{
			HomeDir:       home,
			GitConfigPath: gitCfg,
			Ownership: ManagedKeyOwnership{
				GitHubHost:    "github.com",
				GitHubAccount: "owner-user",
				GitHubKeyID:   888,
				Fingerprint:   "SHA256:differentOwnedFingerprint",
			},
			Authority: fake.authority(acc.token),
		})
		if err != nil {
			t.Fatalf("CleanupManagedSigning() error = %v", err)
		}
		if res.Outcome != CleanupOutcomeCleaned || res.LocalRemoved {
			t.Fatalf("expected remote key cleaned and local replaced key preserved, got %+v", res)
		}
		if _, err := os.Stat(keyPath); err != nil {
			t.Fatalf("replaced private key must be preserved: %v", err)
		}
		if _, err := os.Stat(pubPath); err != nil {
			t.Fatalf("replaced public key must be preserved: %v", err)
		}
		gotKey, err := runGitConfig(t.Context(), gitCfg, "--get", "user.signingkey")
		if err != nil || strings.TrimSpace(gotKey) != pubPath {
			t.Fatalf("git user.signingkey for replaced key must be preserved, got %q err=%v", gotKey, err)
		}
	})

	t.Run("replacement private key beside original managed pub file survives cleanup", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		keyPath := DefaultManagedKeyPath(home)
		pubPath := keyPath + ".pub"
		if _, err := ensureManagedKeyPair(t.Context(), keyPath, pubPath, "original-member", "original@example.invalid"); err != nil {
			t.Fatal(err)
		}
		origPub, err := os.ReadFile(pubPath)
		if err != nil {
			t.Fatal(err)
		}
		origFP, ok := publicKeySHA256Fingerprint(string(origPub))
		if !ok {
			t.Fatalf("failed to fingerprint original managed pub key")
		}

		replacementDir := t.TempDir()
		replacementKey := filepath.Join(replacementDir, "replacement_ed25519")
		if _, err := ensureManagedKeyPair(t.Context(), replacementKey, replacementKey+".pub", "user-replacement", "user@example.invalid"); err != nil {
			t.Fatal(err)
		}
		replacementPrivBytes, err := os.ReadFile(replacementKey)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyPath, replacementPrivBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		acc := &fakeGitHubAccount{
			user:   GitHubUser{ID: 504, Login: "owner-user", Name: "Owner", Email: "owner@example.invalid"},
			scopes: "admin:ssh_signing_key",
			token:  "gho_replace_priv_only",
			keys:   []GitHubSigningKey{{ID: 889, Title: "Detent sprite-old signing", Key: normalizePublicKey(string(origPub))}},
		}
		fake := newFakeGitHubSigningServer(t, acc)
		res, err := CleanupManagedSigning(t.Context(), CleanupManagedOptions{
			HomeDir: home,
			Ownership: ManagedKeyOwnership{
				GitHubHost:    "github.com",
				GitHubAccount: "owner-user",
				GitHubKeyID:   889,
				Fingerprint:   origFP,
			},
			Authority: fake.authority(acc.token),
		})
		if err != nil {
			t.Fatalf("CleanupManagedSigning() error = %v", err)
		}
		if res.Outcome != CleanupOutcomeCleaned {
			t.Fatalf("expected remote key cleaned, got %+v", res)
		}
		gotPrivBytes, err := os.ReadFile(keyPath)
		if err != nil {
			t.Fatalf("replacement private key must survive cleanup when old .pub remains: %v", err)
		}
		if string(gotPrivBytes) != string(replacementPrivBytes) {
			t.Fatal("replacement private key bytes were modified during cleanup")
		}
		if _, err := os.Stat(pubPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("original managed .pub file should be removed, stat err = %v", err)
		}
	})
}

type blockingRollbackAuthority struct {
	user         GitHubUser
	createdKey   GitHubSigningKey
	deleteCalled chan struct{}
	deleteDone   chan error
}

func (b *blockingRollbackAuthority) Host() string { return DefaultGitHubHost }
func (b *blockingRollbackAuthority) AuthenticatedUser(context.Context) (GitHubUser, error) {
	return b.user, nil
}
func (b *blockingRollbackAuthority) ListSigningKeys(ctx context.Context) ([]GitHubSigningKey, error) {
	select {
	case <-b.deleteCalled:
		<-ctx.Done()
		return nil, ctx.Err()
	default:
		return nil, nil
	}
}
func (b *blockingRollbackAuthority) CreateSigningKey(_ context.Context, title, publicKey string) (GitHubSigningKey, error) {
	b.createdKey = GitHubSigningKey{ID: 777, Title: title, Key: publicKey}
	return b.createdKey, nil
}
func (b *blockingRollbackAuthority) DeleteSigningKey(ctx context.Context, _ int64) error {
	close(b.deleteCalled)
	<-ctx.Done()
	err := ctx.Err()
	b.deleteDone <- err
	return err
}

func TestSetupManagedSigningRollbackBoundedTimeoutPreservesOwnership(t *testing.T) {
	t.Parallel()

	defaultAuth := NewGitHubAuthority(GitHubAuthorityOptions{
		Token: func(context.Context) (string, error) { return "gho_test", nil },
	})
	if defaultAuth.client == nil || defaultAuth.client.Timeout != DefaultGitHubHTTPTimeout {
		t.Fatalf("default GitHubAuthority HTTP client timeout = %v, want %v", defaultAuth.client.Timeout, DefaultGitHubHTTPTimeout)
	}

	home := t.TempDir()
	// Use a directory path as git config to force configureGitSigning to fail after CreateSigningKey succeeds.
	badGitConfig := filepath.Join(home, "git-config-is-dir")
	if err := os.MkdirAll(badGitConfig, 0o700); err != nil {
		t.Fatal(err)
	}
	auth := &blockingRollbackAuthority{
		user:         GitHubUser{ID: 99, Login: "timeout-user", Name: "Timeout User", Email: "timeout@example.invalid"},
		deleteCalled: make(chan struct{}),
		deleteDone:   make(chan error, 1),
	}
	var (
		mu          sync.Mutex
		transitions []ManagedKeyOwnership
	)
	_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
		MemberName:      "sprite-rollback-timeout",
		HomeDir:         home,
		GitConfigPath:   badGitConfig,
		Authority:       auth,
		RollbackTimeout: 50 * time.Millisecond,
		RecordOwnership: func(ctx context.Context, owned ManagedKeyOwnership) error {
			if _, hasDeadline := ctx.Deadline(); owned.State == "cleanup_uncertain" && !hasDeadline {
				return errors.New("rollback RecordOwnership context must have a deadline")
			}
			mu.Lock()
			transitions = append(transitions, owned)
			mu.Unlock()
			return nil
		},
	})
	if !errors.Is(err, ErrManagedSigningRollbackUncertain) {
		t.Fatalf("SetupManagedSigning() error = %v, want ErrManagedSigningRollbackUncertain", err)
	}
	select {
	case delErr := <-auth.deleteDone:
		if !errors.Is(delErr, context.DeadlineExceeded) {
			t.Fatalf("DeleteSigningKey rollback err = %v, want context.DeadlineExceeded", delErr)
		}
	default:
		t.Fatal("DeleteSigningKey was not cancelled by bounded rollback timeout")
	}
	mu.Lock()
	gotTransitions := append([]ManagedKeyOwnership(nil), transitions...)
	mu.Unlock()
	if len(gotTransitions) != 2 || gotTransitions[0].State != "creating" || gotTransitions[1].State != "cleanup_uncertain" || gotTransitions[1].GitHubKeyID != 777 {
		t.Fatalf("expected creating -> cleanup_uncertain (key 777) transitions after rollback timeout, got %+v", gotTransitions)
	}
}

func TestCleanupManagedSigningPinsCredentialAcrossAccountSwitch(t *testing.T) {
	t.Parallel()

	accA := &fakeGitHubAccount{
		user:   GitHubUser{ID: 601, Login: "account-a", Name: "Account A", Email: "a@example.invalid"},
		scopes: "admin:ssh_signing_key",
		token:  "gho_account_a",
		keys:   []GitHubSigningKey{{ID: 777, Title: "Detent sprite-a signing", Key: "ssh-ed25519 AAAAaccountA"}},
	}
	accB := &fakeGitHubAccount{
		user:   GitHubUser{ID: 602, Login: "account-b", Name: "Account B", Email: "b@example.invalid"},
		scopes: "admin:ssh_signing_key",
		token:  "gho_account_b",
		keys:   nil,
	}
	fake := newFakeGitHubSigningServer(t, accA, accB)

	var (
		mu          sync.Mutex
		activeToken = accA.token
		tokenCalls  int
	)
	baseClient := fake.server.Client()
	switchedClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := baseClient.Transport.RoundTrip(req)
			if req.Method == http.MethodGet && req.URL.Path == "/user" {
				mu.Lock()
				activeToken = accB.token
				mu.Unlock()
			}
			return resp, err
		}),
	}
	authority := NewGitHubAuthority(GitHubAuthorityOptions{
		Host:       DefaultGitHubHost,
		BaseURL:    fake.server.URL,
		HTTPClient: switchedClient,
		Token: func(context.Context) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			tokenCalls++
			return activeToken, nil
		},
	})

	res, err := CleanupManagedSigning(t.Context(), CleanupManagedOptions{
		Ownership: ManagedKeyOwnership{
			GitHubHost:    DefaultGitHubHost,
			GitHubAccount: "account-a",
			GitHubKeyID:   777,
			Fingerprint:   "SHA256:example",
		},
		Authority: authority,
	})
	if err != nil {
		t.Fatalf("CleanupManagedSigning() error = %v", err)
	}
	if res.Outcome != CleanupOutcomeCleaned || res.AlreadyDeleted {
		t.Fatalf("expected direct deletion of account-a key 777, got %+v", res)
	}
	mu.Lock()
	gotTokenCalls := tokenCalls
	mu.Unlock()
	if gotTokenCalls != 1 {
		t.Fatalf("token resolver called %d times during cleanup, want 1", gotTokenCalls)
	}
	fake.mu.Lock()
	remainingA := len(accA.keys)
	fake.mu.Unlock()
	if remainingA != 0 {
		t.Fatalf("account-a key 777 was not deleted; remaining keys=%d", remainingA)
	}

	// A subsequent operation on the same authority resolves the newly active credential.
	userAfter, err := authority.AuthenticatedUser(t.Context())
	if err != nil {
		t.Fatalf("AuthenticatedUser after switch error = %v", err)
	}
	if userAfter.Login != "account-b" {
		t.Fatalf("subsequent operation user = %q, want account-b", userAfter.Login)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSetupManagedSigningReconcilesUncertainPreCreateReservation(t *testing.T) {
	t.Parallel()

	acc := &fakeGitHubAccount{
		user:   GitHubUser{ID: 701, Login: "reconcile-user", Name: "Reconcile User", Email: "reconcile@example.invalid"},
		scopes: "admin:ssh_signing_key",
		token:  "gho_reconcile",
	}
	fake := newFakeGitHubSigningServer(t, acc)
	home := t.TempDir()

	var (
		mu          sync.Mutex
		persisted   *ManagedKeyOwnership
		transitions []ManagedKeyOwnership
		failFirst   = true
	)
	recordOwnership := func(_ context.Context, owned ManagedKeyOwnership) error {
		mu.Lock()
		defer mu.Unlock()
		copyOwned := owned
		persisted = &copyOwned
		transitions = append(transitions, owned)
		if owned.State == "creating" && failFirst {
			failFirst = false
			return errors.New("connection reset by peer after commit")
		}
		return nil
	}

	_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
		MemberName:      "sprite-uncertain-precreate",
		HomeDir:         home,
		Authority:       fake.authority(acc.token),
		RecordOwnership: recordOwnership,
	})
	if err == nil {
		t.Fatal("expected transport error from lost pre-create acknowledgment")
	}

	fake.mu.Lock()
	keysAfterFail := len(acc.keys)
	fake.mu.Unlock()
	if keysAfterFail != 0 {
		t.Fatalf("expected 0 GitHub keys created when pre-create ack failed, got %d", keysAfterFail)
	}

	mu.Lock()
	gotTransitions := append([]ManagedKeyOwnership(nil), transitions...)
	gotPersisted := persisted
	mu.Unlock()
	if len(gotTransitions) != 2 || gotTransitions[0].State != "creating" || gotTransitions[1].State != "cleaned" {
		t.Fatalf("expected creating -> cleaned reconciliation transitions, got %+v", gotTransitions)
	}
	if gotTransitions[0].Fingerprint == "" || gotTransitions[0].Fingerprint != gotTransitions[1].Fingerprint {
		t.Fatalf("reconciliation must target exact reservation fingerprint, got %+v", gotTransitions)
	}
	if gotPersisted == nil || gotPersisted.State != "cleaned" {
		t.Fatalf("persisted ownership after reconciliation = %+v, want cleaned", gotPersisted)
	}
	keyPath := DefaultManagedKeyPath(home)
	if fileExistsAt(keyPath) || fileExistsAt(keyPath+".pub") {
		t.Fatal("fresh local key pair should be removed after reservation reconciliation")
	}

	// Retry using the reconciled ownership succeeds without blocking on ErrSigningKeyWriteUncertain.
	res, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
		MemberName:        "sprite-uncertain-precreate",
		HomeDir:           home,
		Authority:         fake.authority(acc.token),
		ExistingOwnership: gotPersisted,
		RecordOwnership:   recordOwnership,
	})
	if err != nil {
		t.Fatalf("retry SetupManagedSigning() error = %v", err)
	}
	if res.Ownership.State != "active" || res.Ownership.GitHubKeyID <= 0 {
		t.Fatalf("expected active ownership after retry, got %+v", res.Ownership)
	}
}

type uncertainCreateFailedListAuthority struct {
	mu          sync.Mutex
	host        string
	user        GitHubUser
	keys        map[int64]GitHubSigningKey
	nextID      int64
	failList    bool
	deleteCalls []int64
}

func (a *uncertainCreateFailedListAuthority) Host() string { return a.host }

func (a *uncertainCreateFailedListAuthority) AuthenticatedUser(context.Context) (GitHubUser, error) {
	return a.user, nil
}

func (a *uncertainCreateFailedListAuthority) ListSigningKeys(context.Context) ([]GitHubSigningKey, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failList {
		return nil, ErrSigningKeyAuthorityUnavailable
	}
	out := make([]GitHubSigningKey, 0, len(a.keys))
	for _, k := range a.keys {
		out = append(out, k)
	}
	return out, nil
}

func (a *uncertainCreateFailedListAuthority) CreateSigningKey(_ context.Context, title, publicKey string) (GitHubSigningKey, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.nextID++
	if a.keys == nil {
		a.keys = make(map[int64]GitHubSigningKey)
	}
	a.keys[a.nextID] = GitHubSigningKey{ID: a.nextID, Title: title, Key: publicKey}
	a.failList = true
	return GitHubSigningKey{}, ErrSigningKeyWriteUncertain
}

func (a *uncertainCreateFailedListAuthority) DeleteSigningKey(_ context.Context, keyID int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deleteCalls = append(a.deleteCalls, keyID)
	if _, ok := a.keys[keyID]; !ok {
		return ErrSigningKeyNotFound
	}
	delete(a.keys, keyID)
	return nil
}

func TestSetupManagedSigningUncertainCreateFailedListPersistsRecoverableUncertainty(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	auth := &uncertainCreateFailedListAuthority{
		host:   "github.com",
		user:   GitHubUser{ID: 801, Login: "uncertain-owner", Name: "Uncertain Owner", Email: "uncertain@example.invalid"},
		nextID: 5000,
		keys: map[int64]GitHubSigningKey{
			9999: {ID: 9999, Title: "Detent sprite-uncertain signing", Key: "ssh-ed25519 AAAAunrelated"},
		},
	}
	var (
		mu          sync.Mutex
		transitions []ManagedKeyOwnership
		persisted   ManagedKeyOwnership
	)
	_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
		MemberName: "sprite-uncertain",
		HomeDir:    home,
		Authority:  auth,
		RecordOwnership: func(_ context.Context, owned ManagedKeyOwnership) error {
			mu.Lock()
			defer mu.Unlock()
			transitions = append(transitions, owned)
			persisted = owned
			return nil
		},
	})
	if !errors.Is(err, ErrSigningKeyWriteUncertain) {
		t.Fatalf("SetupManagedSigning error = %v, want ErrSigningKeyWriteUncertain", err)
	}
	mu.Lock()
	gotTransitions := append([]ManagedKeyOwnership(nil), transitions...)
	gotPersisted := persisted
	mu.Unlock()
	if len(gotTransitions) != 2 || gotTransitions[0].State != "creating" || gotTransitions[1].State != "cleanup_uncertain" {
		t.Fatalf("expected creating -> cleanup_uncertain transitions, got %+v", gotTransitions)
	}
	if gotPersisted.GitHubKeyID != 0 || gotPersisted.Fingerprint == "" || gotPersisted.State != "cleanup_uncertain" {
		t.Fatalf("persisted ownership = %+v, want keyID=0 non-empty fingerprint state=cleanup_uncertain", gotPersisted)
	}

	// Once GitHub recovers, cleanup finds and deletes the exact committed key by fingerprint.
	auth.mu.Lock()
	auth.failList = false
	auth.mu.Unlock()

	cleanupRes, err := CleanupManagedSigning(t.Context(), CleanupManagedOptions{
		HomeDir:   home,
		Ownership: gotPersisted,
		Authority: auth,
	})
	if err != nil {
		t.Fatalf("CleanupManagedSigning after recovery error = %v", err)
	}
	if cleanupRes.Outcome != CleanupOutcomeCleaned {
		t.Fatalf("cleanup outcome = %q, want %q", cleanupRes.Outcome, CleanupOutcomeCleaned)
	}
	auth.mu.Lock()
	gotDeletes := append([]int64(nil), auth.deleteCalls...)
	_, unrelatedKept := auth.keys[9999]
	remaining := len(auth.keys)
	auth.mu.Unlock()
	if len(gotDeletes) != 1 || gotDeletes[0] != 5001 || !unrelatedKept || remaining != 1 {
		t.Fatalf("expected exact committed key 5001 deleted and unrelated 9999 kept, deletes=%v unrelatedKept=%t remaining=%d", gotDeletes, unrelatedKept, remaining)
	}
}

func TestSetupManagedSigningRejectsPreconfiguredDifferentEmail(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	gitConfig := filepath.Join(home, ".gitconfig")
	for _, pair := range [][2]string{
		{"user.name", "Other User"},
		{"user.email", "other@example.invalid"},
	} {
		if _, err := runGitConfig(t.Context(), gitConfig, pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}

	acc := &fakeGitHubAccount{
		user:   GitHubUser{ID: 802, Login: "alice-example", Name: "Alice Example", Email: "alice@example.invalid"},
		scopes: "admin:ssh_signing_key",
		token:  "gho_alice_conflict",
	}
	fake := newFakeGitHubSigningServer(t, acc)

	_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
		MemberName:    "sprite-email-conflict",
		HomeDir:       home,
		GitConfigPath: gitConfig,
		Authority:     fake.authority(acc.token),
	})
	if !errors.Is(err, ErrSigningKeyAccountMismatch) {
		t.Fatalf("SetupManagedSigning with conflicting git user.email error = %v, want ErrSigningKeyAccountMismatch", err)
	}

	fake.mu.Lock()
	createdKeys := len(acc.keys)
	fake.mu.Unlock()
	if createdKeys != 0 {
		t.Fatalf("expected 0 GitHub keys created on email conflict, got %d", createdKeys)
	}
	if fileExistsAt(DefaultManagedKeyPath(home)) || fileExistsAt(DefaultManagedKeyPath(home)+".pub") {
		t.Fatal("managed key files must not be generated on email conflict")
	}
	gotEmail, err := runGitConfig(t.Context(), gitConfig, "--get", "user.email")
	if err != nil || strings.TrimSpace(gotEmail) != "other@example.invalid" {
		t.Fatalf("existing git user.email was modified: got %q (err=%v)", gotEmail, err)
	}
	gotName, err := runGitConfig(t.Context(), gitConfig, "--get", "user.name")
	if err != nil || strings.TrimSpace(gotName) != "Other User" {
		t.Fatalf("existing git user.name was modified: got %q (err=%v)", gotName, err)
	}
	if _, err := runGitConfig(t.Context(), gitConfig, "--get", "commit.gpgsign"); err == nil {
		t.Fatal("commit.gpgsign must remain unset on email conflict")
	}
}

type fakeDuplicateRejectionAuthority struct {
	mu          sync.Mutex
	host        string
	user        GitHubUser
	keys        []GitHubSigningKey
	deleteCalls []int64
}

func (f *fakeDuplicateRejectionAuthority) Host() string { return f.host }

func (f *fakeDuplicateRejectionAuthority) AuthenticatedUser(context.Context) (GitHubUser, error) {
	return f.user, nil
}

func (f *fakeDuplicateRejectionAuthority) ListSigningKeys(context.Context) ([]GitHubSigningKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]GitHubSigningKey(nil), f.keys...), nil
}

func (f *fakeDuplicateRejectionAuthority) CreateSigningKey(_ context.Context, _ string, publicKey string) (GitHubSigningKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = append(f.keys, GitHubSigningKey{
		ID:    8801,
		Title: "Pre-existing user key",
		Key:   publicKey,
	})
	return GitHubSigningKey{}, ErrSigningKeyAlreadyRegistered
}

func (f *fakeDuplicateRejectionAuthority) DeleteSigningKey(_ context.Context, keyID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls = append(f.deleteCalls, keyID)
	return nil
}

func TestSetupManagedSigningDuplicateRejectionNeverClaimsUnownedKey(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	gitConfig := filepath.Join(home, ".gitconfig")
	auth := &fakeDuplicateRejectionAuthority{
		host: DefaultGitHubHost,
		user: GitHubUser{ID: 803, Login: "alice-example", Name: "Alice Example", Email: "alice@example.invalid"},
	}

	var recorded []ManagedKeyOwnership
	_, err := SetupManagedSigning(t.Context(), SetupManagedOptions{
		MemberName:    "sprite-dup-reject",
		HomeDir:       home,
		GitConfigPath: gitConfig,
		Authority:     auth,
		RecordOwnership: func(_ context.Context, owned ManagedKeyOwnership) error {
			recorded = append(recorded, owned)
			return nil
		},
	})
	if !errors.Is(err, ErrSigningKeyNotOwned) {
		t.Fatalf("SetupManagedSigning on duplicate-registration rejection error = %v, want ErrSigningKeyNotOwned", err)
	}
	for _, r := range recorded {
		if r.State == "active" || r.GitHubKeyID == 8801 {
			t.Fatalf("duplicate-registration rejection must never persist unowned key as owned: %+v", recorded)
		}
	}
	if len(recorded) == 0 || recorded[len(recorded)-1].State != "cleaned" {
		t.Fatalf("expected pre-create reservation cleared to cleaned, recorded=%+v", recorded)
	}
	if fileExistsAt(DefaultManagedKeyPath(home)) || fileExistsAt(DefaultManagedKeyPath(home)+".pub") {
		t.Fatal("freshly generated key files must be removed after duplicate-registration rejection")
	}
	auth.mu.Lock()
	deletes := append([]int64(nil), auth.deleteCalls...)
	keyCount := len(auth.keys)
	auth.mu.Unlock()
	if len(deletes) != 0 || keyCount != 1 {
		t.Fatalf("unowned key 8801 must remain untouched, deletes=%v keyCount=%d", deletes, keyCount)
	}
}
