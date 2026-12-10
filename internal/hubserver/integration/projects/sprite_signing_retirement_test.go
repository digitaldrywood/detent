package projects_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/workspace/signing"
)

type fakeRetirementSigningAuthority struct {
	mu           sync.Mutex
	host         string
	account      string
	keys         map[int64]signing.GitHubSigningKey
	deleteCalls  []int64
	deleteErr    error
	listErr      error
	userErr      error
	deleteCommit bool
}

func (f *fakeRetirementSigningAuthority) Host() string { return f.host }

func (f *fakeRetirementSigningAuthority) AuthenticatedUser(context.Context) (signing.GitHubUser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.userErr != nil {
		return signing.GitHubUser{}, f.userErr
	}
	return signing.GitHubUser{ID: 1, Login: f.account, Name: "Example", Email: "example@example.invalid"}, nil
}

func (f *fakeRetirementSigningAuthority) ListSigningKeys(context.Context) ([]signing.GitHubSigningKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]signing.GitHubSigningKey, 0, len(f.keys))
	for _, k := range f.keys {
		out = append(out, k)
	}
	return out, nil
}

func (f *fakeRetirementSigningAuthority) CreateSigningKey(context.Context, string, string) (signing.GitHubSigningKey, error) {
	return signing.GitHubSigningKey{}, errors.New("unexpected create in retirement fixture")
}

func (f *fakeRetirementSigningAuthority) DeleteSigningKey(_ context.Context, keyID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls = append(f.deleteCalls, keyID)
	if f.deleteCommit {
		delete(f.keys, keyID)
	}
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if _, ok := f.keys[keyID]; !ok {
		return signing.ErrSigningKeyNotFound
	}
	delete(f.keys, keyID)
	return nil
}

func TestProjectSpriteSigningSetupStepAndRetirementCleanup(t *testing.T) {
	t.Parallel()

	f, scope, provider, baseOps := newSpritePoolFixture(t, "")
	setSpriteAllocationFixture(t, f, 1, 0)
	if err := baseOps.ScaleSpritePool(t.Context(), scope, false); err != nil {
		t.Fatal(err)
	}
	runner := provider.runners[0]

	heartbeatPath := f.Base + "/machines/" + string(runner.MachineID) + "/heartbeat"
	hbUnsigned := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, heartbeatPath, runner.Credential, map[string]any{
		"display_name": runner.DisplayName,
		"capacity":     runner.Capacity,
		"version":      runner.Version,
		"sprite_name":  runner.SpriteName,
		"local_checks": runnerauth.LocalChecks{
			Checkout:      "passed",
			Doctor:        "passed",
			Provider:      "passed",
			ProviderKinds: []string{"codex"},
			CommitSigning: "unsigned",
		},
		"problems": signing.Report{Signing: "unsigned"}.Problems(),
	})
	if hbUnsigned.Code != http.StatusOK {
		t.Fatalf("unsigned heartbeat status = %d: %s", hbUnsigned.Code, hbUnsigned.Body.String())
	}

	view, err := baseOps.SpritePoolResponse(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Members) != 1 || view.Members[0].Status != "awaiting_login" {
		t.Fatalf("expected awaiting_login when commit signing is unsigned, got %+v", view.Members)
	}
	var gotCommands []string
	for _, step := range view.Members[0].WaitingFor {
		gotCommands = append(gotCommands, step.Command)
	}
	if !slices.Contains(gotCommands, signing.SetupSigningCommand) {
		t.Fatalf("waiting_for commands = %v, want %q", gotCommands, signing.SetupSigningCommand)
	}

	hbPrivateRejected := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, heartbeatPath, runner.Credential, map[string]any{
		"display_name": runner.DisplayName,
		"capacity":     runner.Capacity,
		"version":      runner.Version,
		"sprite_name":  runner.SpriteName,
		"signing_key": runnerauth.SigningKeyOwnership{
			GitHubHost:    "github.com",
			GitHubAccount: "alice-example",
			GitHubKeyID:   1290086,
			Fingerprint:   "-----BEGIN OPENSSH PRIVATE KEY-----",
			State:         "active",
		},
	})
	if hbPrivateRejected.Code != http.StatusBadRequest && hbPrivateRejected.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected private key material in heartbeat to be rejected, got status %d", hbPrivateRejected.Code)
	}

	hbSigned := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, heartbeatPath, runner.Credential, map[string]any{
		"display_name": runner.DisplayName,
		"capacity":     runner.Capacity,
		"version":      runner.Version,
		"sprite_name":  runner.SpriteName,
		"local_checks": runnerauth.LocalChecks{
			Checkout:      "passed",
			Doctor:        "passed",
			Provider:      "passed",
			ProviderKinds: []string{"codex"},
			CommitName:    "Alice Example",
			CommitEmail:   "alice@example.invalid",
			CommitSigning: "ssh",
		},
		"signing_key": runnerauth.SigningKeyOwnership{
			GitHubHost:    "github.com",
			GitHubAccount: "alice-example",
			GitHubKeyID:   1290086,
			Fingerprint:   "SHA256:exampleownedkeyfingerprint",
			State:         "active",
		},
		"problems": []runnerauth.Problem{},
	})
	if hbSigned.Code != http.StatusOK {
		t.Fatalf("signed heartbeat status = %d: %s", hbSigned.Code, hbSigned.Body.String())
	}

	view, err = baseOps.SpritePoolResponse(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	member := view.Members[0]
	if member.Status != "ready" || member.SigningKeyAccount != "alice-example" || member.SigningKeyState != "active" {
		t.Fatalf("unexpected ready member with signing ownership: %+v", member)
	}

	fakeAuth := &fakeRetirementSigningAuthority{
		host:    "github.com",
		account: "alice-example",
		keys: map[int64]signing.GitHubSigningKey{
			1290086: {ID: 1290086, Title: "Detent " + member.Name + " signing", Key: "ssh-ed25519 AAAAowned"},
			9999999: {ID: 9999999, Title: "Detent " + member.Name + " signing", Key: "ssh-ed25519 AAAAunrelated"},
		},
	}
	ops := baseOps.WithSigningKeyAuthority(func(context.Context, string, string) signing.SigningKeyAuthority {
		return fakeAuth
	})

	now := f.Hub.Config.Clock()
	leaseID := "lease_active_work"
	insertSpriteLeaseFixture(t, f, leaseID, "session_active", "", now, now.Add(10*time.Minute))

	// Mark member deleting while active work / pending final publication still holds the lease,
	// then drive the existing ScaleSpritePool lifecycle owner.
	spriteFixtureExec(t, f, `UPDATE runner_sprite_memberships SET state='deleting', signing_key_state='cleanup_pending' WHERE organization_id=$1 AND name=$2`, scope.Organization, member.Name)
	if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
		t.Fatalf("ScaleSpritePool while active work held: %v", err)
	}
	if len(fakeAuth.deleteCalls) != 0 {
		t.Fatalf("signing key must NOT be revoked while active work still needs it; deleteCalls=%v", fakeAuth.deleteCalls)
	}
	view, err = ops.SpritePoolResponse(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if view.Members[0].State != "deleting" || view.Members[0].Status != "draining" || view.Members[0].SigningKeyState != "cleanup_pending" {
		t.Fatalf("unexpected draining member state: %+v", view.Members[0])
	}

	// Once final publication completes and the lease is released, ScaleSpritePool executes exact-key cleanup.
	spriteFixtureExec(t, f, `UPDATE leases SET released_at=$1 WHERE organization_id=$2 AND lease_id=$3`, now.Add(time.Minute), scope.Organization, leaseID)

	if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
		t.Fatalf("ScaleSpritePool after final publication finished: %v", err)
	}
	if len(fakeAuth.deleteCalls) != 1 || fakeAuth.deleteCalls[0] != 1290086 {
		t.Fatalf("expected exact owned key ID 1290086 deleted, got %v", fakeAuth.deleteCalls)
	}
	if _, stillExists := fakeAuth.keys[9999999]; !stillExists {
		t.Fatal("unrelated key with matching human-readable title must remain untouched")
	}
	view, err = ops.SpritePoolResponse(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if view.Members[0].State != "deleted" || view.Members[0].SigningKeyState != "cleaned" {
		t.Fatalf("expected member deleted and key cleaned, got %+v", view.Members[0])
	}

	t.Run("RetirePoolSpriteReservation executes exact-key cleanup on failed provisioning", func(t *testing.T) {
		f2, scope2, provider2, baseOps2 := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, f2, 1, 0)
		if err := baseOps2.ScaleSpritePool(t.Context(), scope2, false); err != nil {
			t.Fatal(err)
		}
		runner2 := provider2.runners[0]
		view2, err := baseOps2.SpritePoolResponse(t.Context(), scope2)
		if err != nil {
			t.Fatal(err)
		}
		memberName := view2.Members[0].Name
		spriteFixtureExec(t, f2, `UPDATE runner_sprite_memberships SET state='bootstrapping', signing_key_github_host='github.com', signing_key_github_account='alice-example', signing_key_github_id=7771, signing_key_fingerprint='SHA256:failedprov', signing_key_state='active' WHERE organization_id=$1 AND name=$2`, scope2.Organization, memberName)
		_ = runner2
		fakeAuth2 := &fakeRetirementSigningAuthority{
			host:    "github.com",
			account: "alice-example",
			keys: map[int64]signing.GitHubSigningKey{
				7771: {ID: 7771, Title: "Detent " + memberName + " signing", Key: "ssh-ed25519 AAAAfailed"},
			},
		}
		ops2 := baseOps2.WithSigningKeyAuthority(func(context.Context, string, string) signing.SigningKeyAuthority {
			return fakeAuth2
		})
		if err := ops2.RetirePoolSpriteReservation(t.Context(), scope2, memberName, "provisioning failed after key creation\n", true); err != nil {
			t.Fatalf("RetirePoolSpriteReservation() error = %v", err)
		}
		if len(fakeAuth2.deleteCalls) != 1 || fakeAuth2.deleteCalls[0] != 7771 {
			t.Fatalf("expected RetirePoolSpriteReservation to delete owned key 7771, got %v", fakeAuth2.deleteCalls)
		}
		after2, err := ops2.SpritePoolResponse(t.Context(), scope2)
		if err != nil {
			t.Fatal(err)
		}
		if after2.Members[0].State != "deleted" || after2.Members[0].SigningKeyState != "cleaned" {
			t.Fatalf("expected failed-provisioning member cleaned, got %+v", after2.Members[0])
		}
	})
}

func TestProjectSpriteRetirementTruthfulCleanupFailures(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name             string
		authority        func() signing.SigningKeyAuthority
		wantMemberState  string
		wantSigningState string
		wantErr          bool
	}{
		{
			name: "uncertain delete preserves cleanup_uncertain and keeps member deleting",
			authority: func() signing.SigningKeyAuthority {
				return &fakeRetirementSigningAuthority{
					host:      "github.com",
					account:   "alice-example",
					keys:      map[int64]signing.GitHubSigningKey{4242: {ID: 4242, Key: "ssh-ed25519 AAAA"}},
					deleteErr: signing.ErrSigningKeyWriteUncertain,
					listErr:   signing.ErrSigningKeyAuthorityUnavailable,
				}
			},
			wantMemberState:  "deleting",
			wantSigningState: "cleanup_uncertain",
			wantErr:          true,
		},
		{
			name: "unavailable deletion authority preserves cleanup_pending and keeps member deleting",
			authority: func() signing.SigningKeyAuthority {
				return nil
			},
			wantMemberState:  "deleting",
			wantSigningState: "cleanup_pending",
			wantErr:          true,
		},
		{
			name: "already-deleted key verified absent completes cleanup",
			authority: func() signing.SigningKeyAuthority {
				return &fakeRetirementSigningAuthority{
					host:    "github.com",
					account: "alice-example",
					keys:    map[int64]signing.GitHubSigningKey{},
				}
			},
			wantMemberState:  "deleted",
			wantSigningState: "cleaned",
			wantErr:          false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, scope, provider, baseOps := newSpritePoolFixture(t, "")
			setSpriteAllocationFixture(t, f, 1, 0)
			if err := baseOps.ScaleSpritePool(t.Context(), scope, false); err != nil {
				t.Fatal(err)
			}
			runner := provider.runners[0]
			heartbeatPath := f.Base + "/machines/" + string(runner.MachineID) + "/heartbeat"
			hb := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, heartbeatPath, runner.Credential, map[string]any{
				"display_name": runner.DisplayName,
				"capacity":     runner.Capacity,
				"version":      runner.Version,
				"sprite_name":  runner.SpriteName,
				"signing_key": runnerauth.SigningKeyOwnership{
					GitHubHost:    "github.com",
					GitHubAccount: "alice-example",
					GitHubKeyID:   4242,
					Fingerprint:   "SHA256:exampletruthful",
					State:         "active",
				},
			})
			if hb.Code != http.StatusOK {
				t.Fatalf("heartbeat status = %d: %s", hb.Code, hb.Body.String())
			}
			view, err := baseOps.SpritePoolResponse(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			memberName := view.Members[0].Name
			ops := baseOps.WithSigningKeyAuthority(func(context.Context, string, string) signing.SigningKeyAuthority {
				return tc.authority()
			})
			err = ops.RetirePoolSpriteMember(t.Context(), scope, memberName)
			if (err != nil) != tc.wantErr {
				t.Fatalf("RetirePoolSpriteMember err = %v, wantErr = %t", err, tc.wantErr)
			}
			after, err := ops.SpritePoolResponse(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			if after.Members[0].State != tc.wantMemberState || after.Members[0].SigningKeyState != tc.wantSigningState {
				t.Fatalf("got state=%q signing_key_state=%q, want state=%q signing_key_state=%q", after.Members[0].State, after.Members[0].SigningKeyState, tc.wantMemberState, tc.wantSigningState)
			}
		})
	}
}
