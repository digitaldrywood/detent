package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/workspace/signing"
)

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
		deps := runnerSigningDeps{
			homeDir:      func() (string, error) { return home, nil },
			hostname:     func() (string, error) { return "sprite-example", nil },
			authorityFor: func(string) signing.SigningKeyAuthority { return auth },
			refreshAuth: func(context.Context, string, io.Reader, io.Writer, io.Writer) error {
				refreshed = true
				return nil
			},
		}
		cmd := newHubRunnerSetupSigningCommand("test", func() (string, error) { return "", nil }, deps)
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
		deps := runnerSigningDeps{
			homeDir:      func() (string, error) { return home, nil },
			hostname:     func() (string, error) { return "sprite-example", nil },
			authorityFor: func(string) signing.SigningKeyAuthority { return auth },
			refreshAuth: func(context.Context, string, io.Reader, io.Writer, io.Writer) error {
				refreshCalls++
				auth.mu.Lock()
				auth.hasScopes = true
				auth.mu.Unlock()
				return nil
			},
			reportToHub: func(_ context.Context, _, _, _ string, ownership *runnerauth.SigningKeyOwnership, _ signing.Report) error {
				if ownership != nil {
					if err := ownership.Validate(); err != nil {
						return err
					}
					copied := *ownership
					reported = &copied
				}
				return nil
			},
		}

		var out bytes.Buffer
		setupCmd := newHubRunnerSetupSigningCommand("test", func() (string, error) { return "", nil }, deps)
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

		var cleanupOut bytes.Buffer
		cleanupCmd := newHubRunnerCleanupSigningCommand(deps)
		cleanupCmd.SetOut(&cleanupOut)
		cleanupCmd.SetArgs([]string{"--account", "example-user", "--key-id", "501"})
		if err := cleanupCmd.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("cleanup-signing error = %v", err)
		}
		if len(auth.deletedIDs) != 1 || auth.deletedIDs[0] != 501 || len(auth.keys) != 0 {
			t.Fatalf("expected exact key 501 deleted, deletedIDs=%v keys=%v", auth.deletedIDs, auth.keys)
		}
	})
}
