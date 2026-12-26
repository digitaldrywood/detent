package runnersigning

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/signing"
)

func TestMain(m *testing.M) {
	if err := testenv.ClearGitEnvironment(); err != nil {
		panic(err)
	}
	for key, value := range map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1"} {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

type cliFakeSigningAuthority struct {
	mu           sync.Mutex
	host         string
	user         signing.GitHubUser
	hasScopes    bool
	nextID       int64
	keys         []signing.GitHubSigningKey
	deletedIDs   []int64
	createCalled int
}

func (f *cliFakeSigningAuthority) Host() string { return f.host }

func (f *cliFakeSigningAuthority) AuthenticatedUser(context.Context) (signing.GitHubUser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.hasScopes {
		return signing.GitHubUser{}, &signing.InsufficientPermissionsError{Host: f.host, Command: signing.SetupSigningCommand}
	}
	return f.user, nil
}

func (f *cliFakeSigningAuthority) ListSigningKeys(context.Context) ([]signing.GitHubSigningKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.hasScopes {
		return nil, &signing.InsufficientPermissionsError{Host: f.host, Command: signing.SetupSigningCommand}
	}
	out := make([]signing.GitHubSigningKey, len(f.keys))
	copy(out, f.keys)
	return out, nil
}

func (f *cliFakeSigningAuthority) CreateSigningKey(_ context.Context, title, publicKey string) (signing.GitHubSigningKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalled++
	f.nextID++
	created := signing.GitHubSigningKey{ID: f.nextID, Title: title, Key: publicKey}
	f.keys = append(f.keys, created)
	return created, nil
}

func (f *cliFakeSigningAuthority) DeleteSigningKey(_ context.Context, keyID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedIDs = append(f.deletedIDs, keyID)
	for i, key := range f.keys {
		if key.ID == keyID {
			f.keys = append(f.keys[:i], f.keys[i+1:]...)
			return nil
		}
	}
	return signing.ErrSigningKeyNotFound
}

func TestHubRunnerSigningCommands(t *testing.T) {
	t.Parallel()

	t.Run("non-interactive setup reports supported command when scopes are missing", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		auth := &cliFakeSigningAuthority{
			host:      "github.com",
			user:      signing.GitHubUser{ID: 1, Login: "example-user", Name: "Example User", Email: "example@example.invalid"},
			hasScopes: false,
		}
		refreshed := false
		deps := Deps{
			HomeDir:      func() (string, error) { return home, nil },
			Hostname:     func() (string, error) { return "sprite-example", nil },
			AuthorityFor: func(string) signing.SigningKeyAuthority { return auth },
			RefreshAuth: func(context.Context, string, io.Reader, io.Writer, io.Writer) error {
				refreshed = true
				return nil
			},
		}
		cmd := NewSetupCommand(func() (string, error) { return "", nil }, deps)
		cmd.SetArgs([]string{"--non-interactive"})
		err := cmd.ExecuteContext(t.Context())
		if !errors.Is(err, signing.ErrInsufficientSigningPermissions) {
			t.Fatalf("error = %v, want ErrInsufficientSigningPermissions", err)
		}
		if refreshed {
			t.Fatal("non-interactive setup must not invoke interactive gh auth refresh")
		}
		if !strings.Contains(err.Error(), signing.SetupSigningCommand) {
			t.Fatalf("error %q missing supported setup command %q", err.Error(), signing.SetupSigningCommand)
		}
	})

	t.Run("interactive setup refreshes consent, completes setup, reports public ownership, and cleans up exact key", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		auth := &cliFakeSigningAuthority{
			host:      "github.com",
			user:      signing.GitHubUser{ID: 2, Login: "example-user", Name: "Example User", Email: "example@example.invalid"},
			hasScopes: false,
			nextID:    500,
		}
		var reported *runnerauth.SigningKeyOwnership
		refreshCalls := 0
		deps := Deps{
			HomeDir:      func() (string, error) { return home, nil },
			Hostname:     func() (string, error) { return "sprite-example", nil },
			AuthorityFor: func(string) signing.SigningKeyAuthority { return auth },
			RefreshAuth: func(context.Context, string, io.Reader, io.Writer, io.Writer) error {
				refreshCalls++
				auth.mu.Lock()
				auth.hasScopes = true
				auth.mu.Unlock()
				return nil
			},
			ReportToHub: func(_ context.Context, _, _, _ string, ownership runnerauth.SigningKeyOwnership) error {
				if err := ownership.Validate(); err != nil {
					return err
				}
				copied := ownership
				reported = &copied
				return nil
			},
		}

		var out bytes.Buffer
		setupCmd := NewSetupCommand(func() (string, error) { return "", nil }, deps)
		setupCmd.SetOut(&out)
		if err := setupCmd.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("setup-signing error = %v", err)
		}
		if refreshCalls != 1 {
			t.Fatalf("refreshCalls = %d, want 1", refreshCalls)
		}
		if reported == nil || reported.GitHubKeyID != 501 || reported.GitHubAccount != "example-user" || reported.State != "active" {
			t.Fatalf("unexpected Hub ownership report: %+v", reported)
		}

		var cleanupAuthorized bool
		deps.LookupOwnership = func(context.Context, string, string, string) (*signing.ManagedKeyOwnership, error) {
			if reported == nil {
				return nil, errRunnerSigningOwnershipNotRecorded
			}
			state := reported.State
			if cleanupAuthorized {
				state = "cleanup_pending"
			}
			return &signing.ManagedKeyOwnership{
				GitHubHost:        reported.GitHubHost,
				GitHubAccount:     reported.GitHubAccount,
				GitHubKeyID:       reported.GitHubKeyID,
				Fingerprint:       reported.Fingerprint,
				State:             state,
				CleanupAuthorized: cleanupAuthorized,
			}, nil
		}

		// Refuses cleanup while the member is still active.
		activeCleanupCmd := NewCleanupCommand(nil, deps)
		activeCleanupCmd.SetOut(io.Discard)
		activeCleanupCmd.SetErr(io.Discard)
		activeCleanupCmd.SetArgs([]string{"--account", "example-user", "--key-id", "501"})
		if err := activeCleanupCmd.ExecuteContext(t.Context()); err == nil {
			t.Fatal("cleanup-signing must refuse while member is still active")
		}
		if len(auth.deletedIDs) != 0 {
			t.Fatalf("expected 0 GitHub deletes while member is active, got %v", auth.deletedIDs)
		}

		cleanupAuthorized = true
		var cleanupOut bytes.Buffer
		cleanupCmd := NewCleanupCommand(nil, deps)
		cleanupCmd.SetOut(&cleanupOut)
		cleanupCmd.SetArgs([]string{"--account", "example-user", "--key-id", "501"})
		if err := cleanupCmd.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("cleanup-signing error = %v", err)
		}
		if len(auth.deletedIDs) != 1 || auth.deletedIDs[0] != 501 || len(auth.keys) != 0 {
			t.Fatalf("expected exact key 501 deleted, deletedIDs=%v keys=%v", auth.deletedIDs, auth.keys)
		}
	})

	t.Run("production Hub reporter updates runner signing ownership without sending heartbeats and fails closed when identity or URL is missing", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			scope      string
			projectIDs []tracker.ProjectID
		}{
			{
				name:       "project-scoped enrolled runner",
				scope:      "projects",
				projectIDs: []tracker.ProjectID{"prj_11111111111111111111111111111111"},
			},
			{
				name:       "organization-scoped enrolled runner",
				scope:      "organization",
				projectIDs: nil,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				binding := runnerauth.NewBinding()
				var (
					mu             sync.Mutex
					signingPaths   []string
					heartbeatCount int
					recorded       []runnerauth.SigningKeyOwnership
				)
				hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v2/capabilities":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"version":                "test",
							"minimum_runner_version": "0.0.1",
							"protocol_majors":        []int{2},
							"event_schema_versions":  []int{1},
							"features":               []string{},
						})
					case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/runners/"+binding.RunnerID):
						mu.Lock()
						var current *runnerauth.SigningKeyOwnership
						if len(recorded) > 0 {
							last := recorded[len(recorded)-1]
							current = &last
						}
						mu.Unlock()
						_ = json.NewEncoder(w).Encode(runnerauth.Identity{
							Binding:        binding,
							Scope:          tc.scope,
							OrganizationID: "org_11111111111111111111",
							ProjectIDs:     tc.projectIDs,
							Operations:     []string{runnerauth.Heartbeat, runnerauth.Read},
							ExpiresAt:      time.Now().Add(24 * time.Hour),
							SigningKey:     current,
						})
					case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/runners/"+binding.RunnerID+"/signing-key"):
						var req runnerauth.SigningKeyOwnership
						if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						mu.Lock()
						signingPaths = append(signingPaths, r.URL.Path)
						recorded = append(recorded, req)
						current := req
						mu.Unlock()
						_ = json.NewEncoder(w).Encode(runnerauth.Identity{
							Binding:        binding,
							Scope:          tc.scope,
							OrganizationID: "org_11111111111111111111",
							ProjectIDs:     tc.projectIDs,
							Operations:     []string{runnerauth.Heartbeat, runnerauth.Read},
							ExpiresAt:      time.Now().Add(24 * time.Hour),
							SigningKey:     &current,
						})
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/heartbeat"):
						mu.Lock()
						heartbeatCount++
						mu.Unlock()
						w.WriteHeader(http.StatusInternalServerError)
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				t.Cleanup(hub.Close)

				home := t.TempDir()
				runnerDir := filepath.Join(home, "runner")
				if err := os.MkdirAll(runnerDir, 0o700); err != nil {
					t.Fatal(err)
				}
				identityPath := filepath.Join(runnerDir, "identity.json")
				file, err := runnerauth.Initialize(identityPath, hub.URL)
				if err != nil {
					t.Fatal(err)
				}
				binding = file.Identity.Binding
				file.Identity.Scope = tc.scope
				file.Identity.OrganizationID = "org_11111111111111111111"
				file.Identity.ProjectIDs = tc.projectIDs
				file.Identity.Operations = []string{runnerauth.Heartbeat, runnerauth.Read}
				file.Identity.ExpiresAt = time.Now().Add(24 * time.Hour)
				if err := runnerauth.Save(identityPath, file); err != nil {
					t.Fatal(err)
				}

				auth := &cliFakeSigningAuthority{
					host:      "github.com",
					user:      signing.GitHubUser{ID: 9, Login: "enrolled-user", Name: "Enrolled User", Email: "enrolled@example.invalid"},
					hasScopes: true,
					nextID:    900,
				}
				deps := Deps{
					HomeDir:         func() (string, error) { return home, nil },
					Hostname:        func() (string, error) { return "sprite-enrolled", nil },
					AuthorityFor:    func(string) signing.SigningKeyAuthority { return auth },
					LookupOwnership: lookupRunnerSigningOwnershipFromHub,
					ReportToHub:     reportRunnerSigningToHub,
				}
				setupCmd := NewSetupCommand(func() (string, error) { return identityPath, nil }, deps)
				setupCmd.SetOut(io.Discard)
				if err := setupCmd.ExecuteContext(t.Context()); err != nil {
					t.Fatalf("setup-signing against fixture Hub failed: %v", err)
				}

				mu.Lock()
				gotPaths := append([]string(nil), signingPaths...)
				gotRecorded := append([]runnerauth.SigningKeyOwnership(nil), recorded...)
				gotHeartbeats := heartbeatCount
				mu.Unlock()
				if gotHeartbeats != 0 {
					t.Fatalf("setup-signing must not send machine heartbeats, got %d", gotHeartbeats)
				}
				wantPath := "/api/v2/organizations/org_11111111111111111111/runners/" + binding.RunnerID + "/signing-key"
				if len(gotPaths) != 2 {
					t.Fatalf("expected pre-write creating and final active signing-key updates, got paths=%v", gotPaths)
				}
				for _, p := range gotPaths {
					if p != wantPath {
						t.Fatalf("signing-key path = %q, want %q", p, wantPath)
					}
				}
				if len(gotRecorded) != 2 || gotRecorded[0].State != "creating" || gotRecorded[1].State != "active" || gotRecorded[1].GitHubKeyID != 901 {
					t.Fatalf("unexpected recorded ownership sequence: %+v", gotRecorded)
				}

				// Verify lookupRunnerSigningOwnershipFromHub reads back the recorded ownership.
				lookedUp, err := lookupRunnerSigningOwnershipFromHub(t.Context(), home, identityPath, "")
				if err != nil || lookedUp == nil || lookedUp.GitHubKeyID != 901 || lookedUp.State != "active" {
					t.Fatalf("lookupRunnerSigningOwnershipFromHub() = %+v, err = %v", lookedUp, err)
				}
			})
		}

		// Missing identity file must fail closed instead of returning nil.
		missingHome := t.TempDir()
		if err := reportRunnerSigningToHub(t.Context(), missingHome, filepath.Join(missingHome, "missing.json"), "", runnerauth.SigningKeyOwnership{
			GitHubHost:    "github.com",
			GitHubAccount: "enrolled-user",
			GitHubKeyID:   1,
			Fingerprint:   "SHA256:test",
			State:         "active",
		}); err == nil {
			t.Fatal("reportRunnerSigningToHub with missing identity must return an error")
		}

		// Identity with missing Hub URL must fail closed instead of returning nil.
		noURLHome := t.TempDir()
		noURLDir := filepath.Join(noURLHome, "runner")
		if err := os.MkdirAll(noURLDir, 0o700); err != nil {
			t.Fatal(err)
		}
		noURLPath := filepath.Join(noURLDir, "identity.json")
		noURLFile, err := runnerauth.Initialize(noURLPath, "http://127.0.0.1:1")
		if err != nil {
			t.Fatal(err)
		}
		noURLFile.HubURL = ""
		noURLFile.Identity.Scope = "organization"
		noURLFile.Identity.OrganizationID = "org_11111111111111111111"
		noURLFile.Identity.Operations = []string{runnerauth.Heartbeat}
		noURLFile.Identity.ExpiresAt = time.Now().Add(time.Hour)
		rawNoURL, err := json.Marshal(noURLFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(noURLPath, rawNoURL, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := reportRunnerSigningToHub(t.Context(), noURLHome, noURLPath, "", runnerauth.SigningKeyOwnership{
			GitHubHost:    "github.com",
			GitHubAccount: "enrolled-user",
			GitHubKeyID:   1,
			Fingerprint:   "SHA256:test",
			State:         "active",
		}); err == nil {
			t.Fatal("reportRunnerSigningToHub with missing Hub URL must return an error")
		}
	})

	t.Run("cobra runner setup-signing resolves Sprite bootstrap layout without identity flag and preserves explicit flag precedence", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			binding  runnerauth.Binding
			recorded []runnerauth.SigningKeyOwnership
		)
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v2/capabilities":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"version":                "test",
					"minimum_runner_version": "0.0.1",
					"protocol_majors":        []int{2},
					"event_schema_versions":  []int{1},
					"features":               []string{},
				})
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/runners/"+binding.RunnerID):
				mu.Lock()
				var current *runnerauth.SigningKeyOwnership
				if len(recorded) > 0 {
					last := recorded[len(recorded)-1]
					current = &last
				}
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(runnerauth.Identity{
					Binding:        binding,
					Scope:          "projects",
					OrganizationID: "org_11111111111111111111",
					ProjectIDs:     []tracker.ProjectID{"prj_11111111111111111111111111111111"},
					Operations:     []string{runnerauth.Heartbeat, runnerauth.Read},
					ExpiresAt:      time.Now().Add(24 * time.Hour),
					SigningKey:     current,
				})
			case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/runners/"+binding.RunnerID+"/signing-key"):
				var req runnerauth.SigningKeyOwnership
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				recorded = append(recorded, req)
				current := req
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(runnerauth.Identity{
					Binding:        binding,
					Scope:          "projects",
					OrganizationID: "org_11111111111111111111",
					ProjectIDs:     []tracker.ProjectID{"prj_11111111111111111111111111111111"},
					Operations:     []string{runnerauth.Heartbeat, runnerauth.Read},
					ExpiresAt:      time.Now().Add(24 * time.Hour),
					SigningKey:     &current,
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(hub.Close)

		home := t.TempDir()
		managedDir := filepath.Join(home, ".config", "detent-runner")
		if err := os.MkdirAll(managedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		identityPath := filepath.Join(managedDir, "identity.json")
		file, err := runnerauth.Initialize(identityPath, hub.URL)
		if err != nil {
			t.Fatal(err)
		}
		binding = file.Identity.Binding
		file.Identity.Scope = "projects"
		file.Identity.OrganizationID = "org_11111111111111111111"
		file.Identity.ProjectIDs = []tracker.ProjectID{"prj_11111111111111111111111111111111"}
		file.Identity.Operations = []string{runnerauth.Heartbeat, runnerauth.Read}
		file.Identity.ExpiresAt = time.Now().Add(24 * time.Hour)
		if err := runnerauth.Save(identityPath, file); err != nil {
			t.Fatal(err)
		}

		auth := &cliFakeSigningAuthority{
			host:      "github.com",
			user:      signing.GitHubUser{ID: 12, Login: "sprite-user", Name: "Sprite User", Email: "sprite@example.invalid"},
			hasScopes: false,
			nextID:    1200,
		}
		deps := Deps{
			HomeDir:      func() (string, error) { return home, nil },
			Hostname:     func() (string, error) { return "sprite-managed-1", nil },
			AuthorityFor: func(string) signing.SigningKeyAuthority { return auth },
			RefreshAuth: func(context.Context, string, io.Reader, io.Writer, io.Writer) error {
				auth.mu.Lock()
				auth.hasScopes = true
				auth.mu.Unlock()
				return nil
			},
			LookupOwnership: lookupRunnerSigningOwnershipFromHub,
			ReportToHub:     reportRunnerSigningToHub,
		}

		// 1. Explicit --identity-file pointing at a missing file must NOT fall back to ~/.config/detent-runner/identity.json.
		auth.hasScopes = true
		explicitMissingCmd := newTestRunnerCommand(deps)
		explicitMissingCmd.SetOut(io.Discard)
		explicitMissingCmd.SetErr(io.Discard)
		explicitMissingCmd.SetArgs([]string{"--identity-file", filepath.Join(home, "nonexistent.json"), "setup-signing", "--non-interactive"})
		if err := explicitMissingCmd.ExecuteContext(t.Context()); err == nil {
			t.Fatal("explicit --identity-file pointing to missing file must fail closed instead of falling back to managed identity")
		}
		if auth.createCalled != 0 {
			t.Fatalf("explicit missing --identity-file must fail before creating GitHub key; createCalled=%d", auth.createCalled)
		}

		// 2. Displayed post-login command (`detent hub runner setup-signing`) with NO --identity-file flag
		// refreshes scopes and records ownership via ~/.config/detent-runner/identity.json.
		auth.hasScopes = false
		postLoginCmd := newTestRunnerCommand(deps)
		postLoginCmd.SetOut(io.Discard)
		postLoginCmd.SetErr(io.Discard)
		postLoginCmd.SetArgs([]string{"setup-signing"})
		if err := postLoginCmd.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("post-login setup-signing with bootstrap layout failed: %v", err)
		}
		mu.Lock()
		gotRecorded := append([]runnerauth.SigningKeyOwnership(nil), recorded...)
		mu.Unlock()
		if len(gotRecorded) < 2 || gotRecorded[0].State != "creating" || gotRecorded[len(gotRecorded)-1].State != "active" || gotRecorded[len(gotRecorded)-1].GitHubKeyID != 1201 {
			t.Fatalf("unexpected Hub ownership records from post-login Cobra command: %+v", gotRecorded)
		}

		// Seed a manually registered unrelated key on the same GitHub account.
		auth.mu.Lock()
		auth.keys = append(auth.keys, signing.GitHubSigningKey{
			ID:    9999,
			Title: "Manual developer key",
			Key:   "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIManualUnrelatedKeyExample1234567890",
		})
		auth.mu.Unlock()

		// 3. cleanup-signing on a still-active member must refuse with 0 GitHub deletes,
		// even when passed the exact recorded key ID, account, fingerprint, and --state cleanup_pending.
		lastRecorded := gotRecorded[len(gotRecorded)-1]
		for _, args := range [][]string{
			{"cleanup-signing"},
			{"cleanup-signing", "--key-id", "9999"},
			{"cleanup-signing", "--account", lastRecorded.GitHubAccount, "--key-id", "1201", "--fingerprint", lastRecorded.Fingerprint},
			{"cleanup-signing", "--account", lastRecorded.GitHubAccount, "--key-id", "1201", "--fingerprint", lastRecorded.Fingerprint, "--state", "cleanup_pending"},
		} {
			activeCleanup := newTestRunnerCommand(deps)
			activeCleanup.SetOut(io.Discard)
			activeCleanup.SetErr(io.Discard)
			activeCleanup.SetArgs(args)
			if err := activeCleanup.ExecuteContext(t.Context()); err == nil {
				t.Fatalf("cleanup-signing(%v) on active member must return an error", args)
			}
		}
		auth.mu.Lock()
		activeDeleteCount := len(auth.deletedIDs)
		auth.mu.Unlock()
		if activeDeleteCount != 0 {
			t.Fatalf("expected 0 GitHub deletes for active member / unrelated key, got %d", activeDeleteCount)
		}
		if _, err := os.Stat(signing.DefaultManagedKeyPath(home)); err != nil {
			t.Fatalf("refused cleanup-signing must not delete local key: %v", err)
		}

		// 4. Once the Hub authorizes retirement cleanup (member retiring and drained),
		// an unrelated key ID (--key-id 9999) must still be refused with 0 GitHub deletes.
		mu.Lock()
		authorized := lastRecorded
		authorized.State = "cleanup_pending"
		authorized.CleanupAuthorized = true
		recorded = append(recorded, authorized)
		mu.Unlock()

		unrelatedCleanup := newTestRunnerCommand(deps)
		unrelatedCleanup.SetOut(io.Discard)
		unrelatedCleanup.SetErr(io.Discard)
		unrelatedCleanup.SetArgs([]string{"cleanup-signing", "--key-id", "9999"})
		if err := unrelatedCleanup.ExecuteContext(t.Context()); err == nil {
			t.Fatal("cleanup-signing with unrelated --key-id 9999 must be refused even when retirement is authorized")
		}
		auth.mu.Lock()
		unrelatedDeleteCount := len(auth.deletedIDs)
		auth.mu.Unlock()
		if unrelatedDeleteCount != 0 {
			t.Fatalf("expected 0 GitHub deletes for unrelated key ID 9999, got %d", unrelatedDeleteCount)
		}

		// 5. Authorized cleanup targeting the exact Hub-owned key deletes only key 1201 and preserves manual key 9999.
		authorizedCleanup := newTestRunnerCommand(deps)
		authorizedCleanup.SetOut(io.Discard)
		authorizedCleanup.SetErr(io.Discard)
		authorizedCleanup.SetArgs([]string{"cleanup-signing", "--account", authorized.GitHubAccount, "--key-id", "1201", "--fingerprint", authorized.Fingerprint, "--state", "cleanup_pending"})
		if err := authorizedCleanup.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("authorized cleanup-signing failed: %v", err)
		}
		auth.mu.Lock()
		deletedIDs := append([]int64(nil), auth.deletedIDs...)
		remainingKeys := append([]signing.GitHubSigningKey(nil), auth.keys...)
		auth.mu.Unlock()
		if len(deletedIDs) != 1 || deletedIDs[0] != 1201 {
			t.Fatalf("expected only Hub-owned key 1201 deleted, got %v", deletedIDs)
		}
		if len(remainingKeys) != 1 || remainingKeys[0].ID != 9999 {
			t.Fatalf("expected manual key 9999 preserved, got %+v", remainingKeys)
		}
	})

	t.Run("cleanup-signing preserves uncertainty for key ID 0 until delayed GitHub key appears", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		auth := &cliFakeSigningAuthority{
			host: "github.com",
			user: signing.GitHubUser{
				ID:    15,
				Login: "example-user",
				Name:  "Example User",
				Email: "example@example.invalid",
			},
			hasScopes: true,
			nextID:    900,
		}
		deps := Deps{
			HomeDir:      func() (string, error) { return home, nil },
			Hostname:     func() (string, error) { return "sprite-delayed-cli", nil },
			AuthorityFor: func(string) signing.SigningKeyAuthority { return auth },
		}

		// Generate a real local managed keypair and capture its public key and fingerprint,
		// then clear the fake GitHub listing to simulate an uncertain create not yet visible.
		setupCmd := NewSetupCommand(func() (string, error) { return "", nil }, deps)
		setupCmd.SetOut(io.Discard)
		if err := setupCmd.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("setup-signing error = %v", err)
		}
		auth.mu.Lock()
		delayedKey := auth.keys[0]
		auth.keys = nil
		auth.mu.Unlock()

		pubPath := signing.DefaultManagedKeyPath(home) + ".pub"
		fpOut, err := exec.CommandContext(t.Context(), "ssh-keygen", "-lf", pubPath).CombinedOutput()
		if err != nil {
			t.Fatalf("ssh-keygen -lf: %v (%s)", err, string(fpOut))
		}
		fp := strings.Fields(string(fpOut))[1]

		deps.LookupOwnership = func(context.Context, string, string, string) (*signing.ManagedKeyOwnership, error) {
			return &signing.ManagedKeyOwnership{
				GitHubHost:        "github.com",
				GitHubAccount:     "example-user",
				GitHubKeyID:       0,
				Fingerprint:       fp,
				State:             "cleanup_uncertain",
				CleanupAuthorized: true,
			}, nil
		}

		// First cleanup-signing with key ID 0 and empty listing (both with --state cleanup_uncertain
		// and without --state) must fail with ErrSigningKeyWriteUncertain and leave local key intact.
		for _, extraArgs := range [][]string{
			{"--account", "example-user", "--key-id", "0", "--fingerprint", fp, "--state", "cleanup_uncertain"},
			{"--account", "example-user", "--key-id", "0", "--fingerprint", fp},
		} {
			earlyCmd := NewCleanupCommand(nil, deps)
			earlyCmd.SetOut(io.Discard)
			earlyCmd.SetErr(io.Discard)
			earlyCmd.SetArgs(extraArgs)
			err := earlyCmd.ExecuteContext(t.Context())
			if !errors.Is(err, signing.ErrSigningKeyWriteUncertain) {
				t.Fatalf("cleanup-signing(%v) error = %v, want ErrSigningKeyWriteUncertain", extraArgs, err)
			}
			if _, statErr := os.Stat(signing.DefaultManagedKeyPath(home)); statErr != nil {
				t.Fatalf("local key must remain intact while create is uncertain: %v", statErr)
			}
		}

		// Delayed GitHub key now becomes visible; subsequent cleanup-signing deletes it and removes local files.
		auth.mu.Lock()
		auth.keys = []signing.GitHubSigningKey{delayedKey}
		auth.mu.Unlock()

		finalCmd := NewCleanupCommand(nil, deps)
		finalCmd.SetOut(io.Discard)
		finalCmd.SetArgs([]string{"--account", "example-user", "--key-id", "0", "--fingerprint", fp, "--state", "cleanup_uncertain"})
		if err := finalCmd.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("cleanup-signing after delayed key appeared error = %v", err)
		}
		auth.mu.Lock()
		deletedIDs := append([]int64(nil), auth.deletedIDs...)
		remainingKeys := len(auth.keys)
		auth.mu.Unlock()
		if len(deletedIDs) != 1 || deletedIDs[0] != delayedKey.ID || remainingKeys != 0 {
			t.Fatalf("expected exact delayed key %d deleted, deletedIDs=%v remaining=%d", delayedKey.ID, deletedIDs, remainingKeys)
		}
		if _, statErr := os.Stat(signing.DefaultManagedKeyPath(home)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected local managed private key removed after confirmed deletion, stat err = %v", statErr)
		}
	})

	t.Run("failed Hub ownership lookup on repeat setup fails closed instead of classifying managed signer as manual", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		auth := &cliFakeSigningAuthority{
			host:      "github.com",
			user:      signing.GitHubUser{ID: 44, Login: "example-user", Name: "Example User", Email: "example@example.invalid"},
			hasScopes: true,
			nextID:    4400,
		}
		var (
			mu          sync.Mutex
			stored      *runnerauth.SigningKeyOwnership
			lookupErr   error
			reportCalls int
		)
		deps := Deps{
			HomeDir:      func() (string, error) { return home, nil },
			Hostname:     func() (string, error) { return "sprite-repeat-lookup", nil },
			AuthorityFor: func(string) signing.SigningKeyAuthority { return auth },
			LookupOwnership: func(context.Context, string, string, string) (*signing.ManagedKeyOwnership, error) {
				mu.Lock()
				defer mu.Unlock()
				if lookupErr != nil {
					return nil, lookupErr
				}
				if stored == nil {
					return nil, errRunnerSigningOwnershipNotRecorded
				}
				return &signing.ManagedKeyOwnership{
					GitHubHost:    stored.GitHubHost,
					GitHubAccount: stored.GitHubAccount,
					GitHubKeyID:   stored.GitHubKeyID,
					Fingerprint:   stored.Fingerprint,
					State:         stored.State,
				}, nil
			},
			ReportToHub: func(_ context.Context, _, _, _ string, ownership runnerauth.SigningKeyOwnership) error {
				mu.Lock()
				defer mu.Unlock()
				reportCalls++
				copied := ownership
				stored = &copied
				return nil
			},
		}

		// Initial setup creates the managed key and configures ~/.gitconfig.
		initialCmd := NewSetupCommand(func() (string, error) { return "", nil }, deps)
		initialCmd.SetOut(io.Discard)
		initialCmd.SetArgs([]string{"--non-interactive"})
		if err := initialCmd.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("initial setup-signing error = %v", err)
		}
		if stored == nil || stored.GitHubKeyID != 4401 {
			t.Fatalf("expected initial ownership recorded with key ID 4401, got %+v", stored)
		}

		// Simulate a partial/stale Hub state ("creating", key ID 0) and a transient Hub lookup outage.
		mu.Lock()
		stored.State = "creating"
		stored.GitHubKeyID = 0
		lookupErr = errors.New("hub unavailable: 503")
		reportsBeforeOutage := reportCalls
		mu.Unlock()

		var outageOut bytes.Buffer
		outageCmd := NewSetupCommand(func() (string, error) { return "", nil }, deps)
		outageCmd.SetOut(&outageOut)
		outageCmd.SetErr(io.Discard)
		outageCmd.SetArgs([]string{"--non-interactive"})
		err := outageCmd.ExecuteContext(t.Context())
		if err == nil {
			t.Fatalf("repeat setup-signing with failed Hub lookup must fail closed, got nil (output=%q)", outageOut.String())
		}
		if strings.Contains(outageOut.String(), "Preserved existing manual") {
			t.Fatalf("repeat setup-signing must not classify managed signer as manual on Hub lookup failure: %q", outageOut.String())
		}

		// Once Hub recovers and returns the pending ownership, repeat setup reconciles it to active without creating a second key.
		mu.Lock()
		lookupErr = nil
		mu.Unlock()
		var recoveredOut bytes.Buffer
		recoveredCmd := NewSetupCommand(func() (string, error) { return "", nil }, deps)
		recoveredCmd.SetOut(&recoveredOut)
		recoveredCmd.SetErr(io.Discard)
		recoveredCmd.SetArgs([]string{"--non-interactive"})
		if err := recoveredCmd.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("repeat setup-signing after Hub recovery error = %v", err)
		}
		mu.Lock()
		finalStored := *stored
		finalReports := reportCalls
		mu.Unlock()
		if finalStored.State != "active" || finalStored.GitHubKeyID != 4401 {
			t.Fatalf("expected reconciled active ownership for key ID 4401, got %+v", finalStored)
		}
		if finalReports <= reportsBeforeOutage {
			t.Fatalf("expected reconciliation to report ownership to Hub, reportsBefore=%d final=%d", reportsBeforeOutage, finalReports)
		}
		if auth.createCalled != 1 {
			t.Fatalf("expected no duplicate GitHub key creation on reconciliation, createCalled=%d", auth.createCalled)
		}
	})
}

func TestHubRunnerCleanupSigningAfterOperatorRemoval(t *testing.T) {
	t.Parallel()

	h := hubfixture.Open(t, hubfixture.Config{})
	f := hubfixture.NewNative(t, h, h.Primary, "Operator removal CLI cleanup")
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(srv.Close)

	r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	r.Enroll(t)

	now := h.Now()
	err := h.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		return w.CreateRunnerSpriteMembership(t.Context(), runnerstore.SpriteMembership{
			OrganizationID:       f.Project.OrganizationID,
			Name:                 "sprite-cli-removal",
			ProviderOrganization: "example-org",
			EnrollmentID:         r.Enrollment.ID,
			State:                "enrolled",
			IdleSince:            now,
			CreatedAt:            now,
		})
	})
	if err != nil {
		t.Fatalf("CreateRunnerSpriteMembership: %v", err)
	}

	home := t.TempDir()
	identityPath := filepath.Join(home, ".config", "detent-runner", "identity.json")
	if err := os.MkdirAll(filepath.Dir(identityPath), 0o700); err != nil {
		t.Fatalf("MkdirAll identity dir: %v", err)
	}
	rawIdentity, err := json.Marshal(runnerauth.File{
		Schema:     1,
		HubURL:     srv.URL,
		Credential: r.Redemption.Credential,
		Identity:   r.Identity,
	})
	if err != nil {
		t.Fatalf("marshal identity: %v", err)
	}
	if err := os.WriteFile(identityPath, rawIdentity, 0o600); err != nil {
		t.Fatalf("write identity: %v", err)
	}

	auth := &cliFakeSigningAuthority{
		host:      "github.com",
		user:      signing.GitHubUser{ID: 99, Login: "example-user", Name: "Example User", Email: "example@example.invalid"},
		hasScopes: true,
		nextID:    1200,
		keys: []signing.GitHubSigningKey{
			{ID: 9999, Title: "Detent sprite-cli-removal signing", Key: "ssh-ed25519 AAAAunrelated"},
		},
	}
	deps := Deps{
		HomeDir:         func() (string, error) { return home, nil },
		Hostname:        func() (string, error) { return "sprite-cli-removal", nil },
		AuthorityFor:    func(string) signing.SigningKeyAuthority { return auth },
		LookupOwnership: lookupRunnerSigningOwnershipFromHub,
		ReportToHub:     reportRunnerSigningToHub,
	}

	// 1. Complete setup-signing through the real CLI and Hub PUT /signing-key endpoint.
	setupCmd := NewSetupCommand(func() (string, error) { return identityPath, nil }, deps)
	setupCmd.SetOut(io.Discard)
	setupCmd.SetArgs([]string{"--name", "sprite-cli-removal", "--non-interactive"})
	if err := setupCmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("setup-signing failed: %v", err)
	}

	// 2. Operator removes the runner via DELETE /api/v2/organizations/:org/runners/:runner.
	revokeResp := h.Request(t, http.MethodDelete, r.IdentityPath(), h.AdminToken(), nil)
	hubfixture.RequireStatus(t, revokeResp, http.StatusNoContent)

	// 3. Production cleanup-signing CLI runs using the real lookupRunnerSigningOwnershipFromHub
	//    against the real Hub server with the runner's identity.json.
	cleanupCmd := NewCleanupCommand(func() (string, error) { return identityPath, nil }, deps)
	cleanupCmd.SetOut(io.Discard)
	cleanupCmd.SetArgs([]string{"--account", "example-user", "--key-id", "1201", "--state", "cleanup_pending"})
	if err := cleanupCmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("cleanup-signing after operator removal failed: %v", err)
	}

	auth.mu.Lock()
	deletedIDs := append([]int64(nil), auth.deletedIDs...)
	remainingKeys := append([]signing.GitHubSigningKey(nil), auth.keys...)
	auth.mu.Unlock()
	if len(deletedIDs) != 1 || deletedIDs[0] != 1201 {
		t.Fatalf("expected only recorded key ID 1201 deleted, got %v", deletedIDs)
	}
	if len(remainingKeys) != 1 || remainingKeys[0].ID != 9999 {
		t.Fatalf("expected unrelated key 9999 preserved, remaining=%+v", remainingKeys)
	}
	if _, statErr := os.Stat(signing.DefaultManagedKeyPath(home)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected local managed private key removed, stat err = %v", statErr)
	}
}

func newTestRunnerCommand(deps Deps) *cobra.Command {
	var path string
	cmd := &cobra.Command{Use: "runner", Args: cobra.NoArgs}
	cmd.PersistentFlags().StringVar(&path, "identity-file", "", "")
	resolvePath := func() (string, error) {
		if path != "" {
			return path, nil
		}
		root, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(root, "detent", "runner", "identity.json"), nil
	}
	cmd.AddCommand(NewSetupCommand(resolvePath, deps), NewCleanupCommand(resolvePath, deps))
	return cmd
}
