package projects_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectops"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/signing"
)

type fakeRetirementSigningAuthority struct {
	mu            sync.Mutex
	host          string
	account       string
	keys          map[int64]signing.GitHubSigningKey
	nextID        int64
	deleteCalls   []int64
	deleteErr     error
	listErr       error
	userErr       error
	deleteCommit  bool
	createEntered chan struct{}
	releaseCreate chan struct{}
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

func (f *fakeRetirementSigningAuthority) CreateSigningKey(ctx context.Context, title, publicKey string) (signing.GitHubSigningKey, error) {
	if f.createEntered != nil {
		close(f.createEntered)
	}
	if f.releaseCreate != nil {
		select {
		case <-f.releaseCreate:
		case <-ctx.Done():
			return signing.GitHubSigningKey{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.nextID <= 0 {
		return signing.GitHubSigningKey{}, errors.New("unexpected create in retirement fixture")
	}
	f.nextID++
	created := signing.GitHubSigningKey{ID: f.nextID, Title: title, Key: publicKey}
	if f.keys == nil {
		f.keys = make(map[int64]signing.GitHubSigningKey)
	}
	f.keys[created.ID] = created
	return created, nil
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
		"backend_isolation": isolation.Report{
			"codex": {isolation.NativeTrusted},
			"test":  {isolation.Sandbox, isolation.NativeTrusted},
		},
		"provider_reports": []providercapacity.Report{hubfixture.CapacityReport(f.Hub.Now())},
		"capacity_configuration": runnerauth.CapacityConfig{
			Revision:     strings.Repeat("c", 64),
			LocalLimit:   1,
			ClientLimit:  1,
			RuntimeLimit: 1,
			Manageable:   true,
			ObservedAt:   f.Hub.Now(),
		},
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

	issue := f.Create(t, "Publish final signed change before Sprite retirement")
	claimResp := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", runner.Credential, tracker.NativeClaim{
		PolicyID:      hubfixture.Policy().ID,
		WorkItemID:    issue.WorkItemID,
		MachineID:     runner.MachineID,
		SessionID:     "session_final_signed_pub",
		TTLSeconds:    90,
		ProtocolMajor: 2,
		Capabilities:  []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability},
		ProviderCandidates: []tracker.NativeCapacityCandidate{{
			WorkItemID:  issue.WorkItemID,
			Revision:    issue.Revision,
			Requirement: providercapacity.Requirement{Role: "implement", Backend: "codex", Model: "test-model"},
		}},
	})
	hubfixture.RequireStatus(t, claimResp, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, claimResp, &lease)

	runnerIdentityPath := "/api/v2/organizations/" + string(scope.Organization) + "/runners/" + runner.RunnerID
	readRunnerIdentity := func() runnerauth.Identity {
		t.Helper()
		resp := hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, runnerIdentityPath, runner.Credential, nil)
		hubfixture.RequireStatus(t, resp, http.StatusOK)
		var id runnerauth.Identity
		hubfixture.Decode(t, resp, &id)
		return id
	}
	if activeID := readRunnerIdentity(); activeID.SigningKey == nil || activeID.SigningKey.CleanupAuthorized {
		t.Fatalf("active member must not authorize signing key cleanup: %+v", activeID.SigningKey)
	}

	// Mark member deleting while active work still needs to sign and publish its final Change,
	// then drive the existing ScaleSpritePool lifecycle owner.
	spriteFixtureExec(t, f, `UPDATE runner_sprite_memberships SET state='deleting', signing_key_state='cleanup_pending' WHERE organization_id=$1 AND name=$2`, scope.Organization, member.Name)
	if drainingID := readRunnerIdentity(); drainingID.SigningKey == nil || drainingID.SigningKey.CleanupAuthorized {
		t.Fatalf("retiring member holding active lease must not authorize signing key cleanup: %+v", drainingID.SigningKey)
	}
	if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
		t.Fatalf("ScaleSpritePool while active work held: %v", err)
	}
	if len(fakeAuth.deleteCalls) != 0 {
		t.Fatalf("signing key must NOT be revoked while final signed publication is pending; deleteCalls=%v", fakeAuth.deleteCalls)
	}
	view, err = ops.SpritePoolResponse(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if view.Members[0].State != "deleting" || view.Members[0].Status != "draining" || view.Members[0].SigningKeyState != "cleanup_pending" {
		t.Fatalf("unexpected draining member state: %+v", view.Members[0])
	}

	// Publish the final signed Change version through the existing Hub Change owner while holding the lease.
	changesPath := f.Base + "/work-items/" + string(issue.WorkItemID) + "/changes"
	createChangeResp := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, changesPath, f.Token, tracker.CreateChange{
		Mutation: tracker.Mutation{IdempotencyKey: "final-signed-change"},
		Title:    "Final signed change from retiring Sprite",
		Body:     "Signed before Sprite retirement",
	})
	hubfixture.RequireStatus(t, createChangeResp, http.StatusOK)
	var createdChange tracker.ChangeRequest
	hubfixture.Decode(t, createChangeResp, &createdChange)

	publishResp := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, changesPath+"/"+createdChange.ID+"/versions", f.Token, tracker.PublishChangeVersion{
		Mutation:           tracker.Mutation{IdempotencyKey: "final-signed-version"},
		ChangeVersionInput: hubfixture.ChangeInput(),
	})
	hubfixture.RequireStatus(t, publishResp, http.StatusOK)
	var publishedVersion tracker.ChangeVersion
	hubfixture.Decode(t, publishResp, &publishedVersion)
	if publishedVersion.ID == "" {
		t.Fatal("expected durable Change version ID from publication")
	}

	// While the lease is still held after publishing, retirement still waits for durable completion/release.
	if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
		t.Fatalf("ScaleSpritePool while lease still active: %v", err)
	}
	if len(fakeAuth.deleteCalls) != 0 {
		t.Fatalf("signing key must NOT be revoked before lease release completes; deleteCalls=%v", fakeAuth.deleteCalls)
	}

	// Complete and release the lease through the real Hub lease release endpoint.
	releaseResp := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", runner.Credential, tracker.NativeLeaseMutation{
		FencingToken: lease.FencingToken,
		Reason:       "completed",
	})
	hubfixture.RequireStatus(t, releaseResp, http.StatusNoContent)

	if drainedID := readRunnerIdentity(); drainedID.SigningKey == nil || !drainedID.SigningKey.CleanupAuthorized || drainedID.SigningKey.GitHubKeyID != 1290086 {
		t.Fatalf("drained retiring member must authorize exact owned signing key cleanup: %+v", drainedID.SigningKey)
	}

	if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
		t.Fatalf("ScaleSpritePool after durable final publication finished: %v", err)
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
	var retiredMember projectops.SpritePoolMember
	foundRetired := false
	for _, candidate := range view.Members {
		if candidate.Name == member.Name {
			retiredMember = candidate
			foundRetired = true
			break
		}
	}
	if !foundRetired || retiredMember.State != "deleted" || retiredMember.SigningKeyState != "cleaned" {
		t.Fatalf("expected member %q deleted and key cleaned, got found=%t member=%+v", member.Name, foundRetired, retiredMember)
	}

	t.Run("RetirePoolSpriteReservation executes exact-key cleanup on failed provisioning", func(t *testing.T) {
		t.Parallel()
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

	t.Run("serializes concurrent setup creating with retirement at fixture barrier", func(t *testing.T) {
		t.Parallel()
		f3, scope3, provider3, baseOps3 := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, f3, 1, 0)
		if err := baseOps3.ScaleSpritePool(t.Context(), scope3, false); err != nil {
			t.Fatal(err)
		}
		runner3 := provider3.runners[0]
		view3, err := baseOps3.SpritePoolResponse(t.Context(), scope3)
		if err != nil {
			t.Fatal(err)
		}
		memberName := view3.Members[0].Name
		heartbeatPath := f3.Base + "/machines/" + string(runner3.MachineID) + "/heartbeat"

		createEntered := make(chan struct{})
		releaseCreate := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseCreate:
			default:
				close(releaseCreate)
			}
		})
		fakeAuth3 := &fakeRetirementSigningAuthority{
			host:          "github.com",
			account:       "alice-example",
			nextID:        6000,
			keys:          map[int64]signing.GitHubSigningKey{},
			createEntered: createEntered,
			releaseCreate: releaseCreate,
		}
		ops3 := baseOps3.WithSigningKeyAuthority(func(context.Context, string, string) signing.SigningKeyAuthority {
			return fakeAuth3
		})

		setupDone := make(chan error, 1)
		setupHome := t.TempDir()
		go func() {
			_, setupErr := signing.SetupManagedSigning(t.Context(), signing.SetupManagedOptions{
				MemberName: memberName,
				HomeDir:    setupHome,
				Authority:  fakeAuth3,
				RecordOwnership: func(_ context.Context, owned signing.ManagedKeyOwnership) error {
					resp := hubfixture.Request(t, f3.Hub.Handler(), http.MethodPost, heartbeatPath, runner3.Credential, map[string]any{
						"display_name": runner3.DisplayName,
						"capacity":     runner3.Capacity,
						"version":      runner3.Version,
						"sprite_name":  runner3.SpriteName,
						"signing_key": runnerauth.SigningKeyOwnership{
							GitHubHost:    owned.GitHubHost,
							GitHubAccount: owned.GitHubAccount,
							GitHubKeyID:   owned.GitHubKeyID,
							Fingerprint:   owned.Fingerprint,
							State:         owned.State,
							CleanupError:  owned.CleanupError,
						},
					})
					if resp.Code != http.StatusOK {
						return errors.New(resp.Body.String())
					}
					return nil
				},
			})
			setupDone <- setupErr
		}()

		// Wait until pre-write creating is persisted and GitHub CreateSigningKey is blocked at the barrier.
		select {
		case <-createEntered:
		case <-t.Context().Done():
			t.Fatal("timed out waiting for CreateSigningKey barrier")
		}

		// Retirement observing an in-flight creating row must defer cleanup and preserve the runner credential.
		retireErr := ops3.RetirePoolSpriteMember(t.Context(), scope3, memberName)
		if !errors.Is(retireErr, projectops.ErrSpriteMemberDraining) {
			t.Fatalf("RetirePoolSpriteMember during in-flight create err = %v, want ErrSpriteMemberDraining", retireErr)
		}
		midView, err := ops3.SpritePoolResponse(t.Context(), scope3)
		if err != nil {
			t.Fatal(err)
		}
		if midView.Members[0].State != "deleting" || midView.Members[0].SigningKeyState != "creating" {
			t.Fatalf("expected deleting+creating while create is in flight, got %+v", midView.Members[0])
		}
		fakeAuth3.mu.Lock()
		earlyDeletes := len(fakeAuth3.deleteCalls)
		fakeAuth3.mu.Unlock()
		if earlyDeletes != 0 {
			t.Fatalf("retirement must not delete or finalize before in-flight create completes; deleteCalls=%d", earlyDeletes)
		}

		// Advancing the fixture clock past the former 2-minute window while CreateSigningKey is still blocked
		// must STILL defer cleanup and preserve ownership + credential until the external write reconciles.
		provider3.advanceClock(10 * time.Minute)
		if err := ops3.RetirePoolSpriteMember(t.Context(), scope3, memberName); !errors.Is(err, projectops.ErrSpriteMemberDraining) {
			t.Fatalf("RetirePoolSpriteMember after advancing clock err = %v, want ErrSpriteMemberDraining", err)
		}
		lateMidView, err := ops3.SpritePoolResponse(t.Context(), scope3)
		if err != nil {
			t.Fatal(err)
		}
		if lateMidView.Members[0].State != "deleting" || lateMidView.Members[0].SigningKeyState != "creating" {
			t.Fatalf("expected deleting+creating after clock advance while create is in flight, got %+v", lateMidView.Members[0])
		}
		fakeAuth3.mu.Lock()
		earlyDeletes = len(fakeAuth3.deleteCalls)
		fakeAuth3.mu.Unlock()
		if earlyDeletes != 0 {
			t.Fatalf("retirement after clock advance must not delete before in-flight create completes; deleteCalls=%d", earlyDeletes)
		}

		// Release the barrier so setup finishes creating key 6001 and reports it to the Hub.
		close(releaseCreate)
		if err := <-setupDone; err != nil {
			t.Fatalf("SetupManagedSigning() error = %v", err)
		}

		// Hub must have transitioned the retiring member's signing key to cleanup_pending with key ID 6001.
		afterCreateView, err := ops3.SpritePoolResponse(t.Context(), scope3)
		if err != nil {
			t.Fatal(err)
		}
		if afterCreateView.Members[0].State != "deleting" || afterCreateView.Members[0].SigningKeyState != "cleanup_pending" {
			t.Fatalf("expected deleting+cleanup_pending after in-flight create reported key, got %+v", afterCreateView.Members[0])
		}

		// Subsequent retirement now deletes exact key 6001 and finishes deletion.
		if err := ops3.RetirePoolSpriteMember(t.Context(), scope3, memberName); err != nil {
			t.Fatalf("RetirePoolSpriteMember after create completed: %v", err)
		}
		fakeAuth3.mu.Lock()
		gotDeletes := append([]int64(nil), fakeAuth3.deleteCalls...)
		remainingKeys := len(fakeAuth3.keys)
		fakeAuth3.mu.Unlock()
		if len(gotDeletes) != 1 || gotDeletes[0] != 6001 || remainingKeys != 0 {
			t.Fatalf("expected exact key 6001 deleted with 0 remaining, deletes=%v remaining=%d", gotDeletes, remainingKeys)
		}
		finalView, err := ops3.SpritePoolResponse(t.Context(), scope3)
		if err != nil {
			t.Fatal(err)
		}
		if finalView.Members[0].State != "deleted" || finalView.Members[0].SigningKeyState != "cleaned" {
			t.Fatalf("expected deleted+cleaned after serialized retirement, got %+v", finalView.Members[0])
		}
	})

	t.Run("preserves existing ownership when enrolled member switches GitHub accounts", func(t *testing.T) {
		t.Parallel()
		fSwitch, scopeSwitch, providerSwitch, baseOpsSwitch := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, fSwitch, 1, 0)
		if err := baseOpsSwitch.ScaleSpritePool(t.Context(), scopeSwitch, false); err != nil {
			t.Fatal(err)
		}
		runnerSwitch := providerSwitch.runners[0]
		viewSwitch, err := baseOpsSwitch.SpritePoolResponse(t.Context(), scopeSwitch)
		if err != nil {
			t.Fatal(err)
		}
		memberName := viewSwitch.Members[0].Name
		heartbeatPath := fSwitch.Base + "/machines/" + string(runnerSwitch.MachineID) + "/heartbeat"

		aliceAuth := &fakeRetirementSigningAuthority{
			host:    "github.com",
			account: "alice-example",
			nextID:  8000,
			keys:    map[int64]signing.GitHubSigningKey{},
		}
		bobAuth := &fakeRetirementSigningAuthority{
			host:    "github.com",
			account: "bob-example",
			nextID:  9000,
			keys:    map[int64]signing.GitHubSigningKey{},
		}
		recordToHub := func(_ context.Context, owned signing.ManagedKeyOwnership) error {
			resp := hubfixture.Request(t, fSwitch.Hub.Handler(), http.MethodPost, heartbeatPath, runnerSwitch.Credential, map[string]any{
				"display_name": runnerSwitch.DisplayName,
				"capacity":     runnerSwitch.Capacity,
				"version":      runnerSwitch.Version,
				"sprite_name":  runnerSwitch.SpriteName,
				"signing_key": runnerauth.SigningKeyOwnership{
					GitHubHost:    owned.GitHubHost,
					GitHubAccount: owned.GitHubAccount,
					GitHubKeyID:   owned.GitHubKeyID,
					Fingerprint:   owned.Fingerprint,
					State:         owned.State,
					CleanupError:  owned.CleanupError,
				},
			})
			if resp.Code != http.StatusOK {
				return errors.New(resp.Body.String())
			}
			return nil
		}

		aliceHome := t.TempDir()
		aliceRes, err := signing.SetupManagedSigning(t.Context(), signing.SetupManagedOptions{
			MemberName:      memberName,
			HomeDir:         aliceHome,
			Authority:       aliceAuth,
			RecordOwnership: recordToHub,
		})
		if err != nil {
			t.Fatalf("SetupManagedSigning(alice) error = %v", err)
		}
		if aliceRes.Ownership.GitHubKeyID != 8001 {
			t.Fatalf("alice key ID = %d, want 8001", aliceRes.Ownership.GitHubKeyID)
		}

		// User switches gh account to bob-example and reruns setup on the same enrolled member
		// (even with a fresh home and no prior ownership passed to SetupManagedSigning).
		bobHome := t.TempDir()
		if _, err := signing.SetupManagedSigning(t.Context(), signing.SetupManagedOptions{
			MemberName:      memberName,
			HomeDir:         bobHome,
			Authority:       bobAuth,
			RecordOwnership: recordToHub,
		}); err == nil {
			t.Fatal("expected Hub to reject creating signing key under different GitHub account while alice ownership is active")
		}
		bobAuth.mu.Lock()
		bobKeys := len(bobAuth.keys)
		bobAuth.mu.Unlock()
		if bobKeys != 0 {
			t.Fatalf("expected 0 keys created on bob-example after Hub rejected account switch, got %d", bobKeys)
		}

		// Alice's ownership must remain intact in the Hub and be deleted cleanly on retirement.
		opsSwitch := baseOpsSwitch.WithSigningKeyAuthority(func(_ context.Context, _ string, account string) signing.SigningKeyAuthority {
			if account == "alice-example" {
				return aliceAuth
			}
			return bobAuth
		})
		if err := opsSwitch.RetirePoolSpriteMember(t.Context(), scopeSwitch, memberName); err != nil {
			t.Fatalf("RetirePoolSpriteMember after rejected account switch: %v", err)
		}
		aliceAuth.mu.Lock()
		aliceDeletes := append([]int64(nil), aliceAuth.deleteCalls...)
		aliceRemaining := len(aliceAuth.keys)
		aliceAuth.mu.Unlock()
		if len(aliceDeletes) != 1 || aliceDeletes[0] != 8001 || aliceRemaining != 0 {
			t.Fatalf("expected alice key 8001 deleted on retirement, deletes=%v remaining=%d", aliceDeletes, aliceRemaining)
		}
	})

	t.Run("rejects ineligible explicit source checkpoint before issuing fork", func(t *testing.T) {
		t.Parallel()
		for _, badCheckpoint := range []string{"cp-unlabelled", "cp-recovery", "cp-toolchain", "cp-post-signing-template"} {
			t.Run(badCheckpoint, func(t *testing.T) {
				_, scope4, provider4, ops4 := newSpritePoolFixture(t, "")
				initial, err := ops4.ReadSpritePool(t.Context(), scope4)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := ops4.SetSpritePoolCommand(t.Context(), scope4, projectops.SpritePoolCommand{
					Mutation:           tracker.Mutation{IdempotencyKey: "bad-fork-" + badCheckpoint},
					PoolSettings:       sprites.PoolSettings{MinRunners: 1, MaxRunners: 1, IdleSeconds: 300, Revision: initial.Revision},
					TemplateSprite:     new("golden-template"),
					SourceCheckpointID: new(badCheckpoint),
				}); err != nil {
					t.Fatal(err)
				}
				_ = ops4.ScaleSpritePool(t.Context(), scope4, true)
				provider4.mu.Lock()
				forks := len(provider4.forkCalls)
				provider4.mu.Unlock()
				if forks != 0 {
					t.Fatalf("expected 0 fork calls for ineligible explicit checkpoint %q, got %d", badCheckpoint, forks)
				}
			})
		}

		t.Run("automatic selection skips post-signing toolchain update checkpoint", func(t *testing.T) {
			_, scopeAuto, providerAuto, opsAuto := newSpritePoolFixture(t, "")
			initial, err := opsAuto.ReadSpritePool(t.Context(), scopeAuto)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := opsAuto.SetSpritePoolCommand(t.Context(), scopeAuto, projectops.SpritePoolCommand{
				Mutation:       tracker.Mutation{IdempotencyKey: "auto-fork-skip-toolchain"},
				PoolSettings:   sprites.PoolSettings{MinRunners: 1, MaxRunners: 1, IdleSeconds: 300, Revision: initial.Revision},
				TemplateSprite: new("golden-template"),
			}); err != nil {
				t.Fatal(err)
			}
			if err := opsAuto.ScaleSpritePool(t.Context(), scopeAuto, true); err != nil {
				t.Fatalf("ScaleSpritePool automatic checkpoint selection: %v", err)
			}
			providerAuto.mu.Lock()
			gotForks := append([]spriteForkCall(nil), providerAuto.forkCalls...)
			providerAuto.mu.Unlock()
			if len(gotForks) != 1 || gotForks[0].CheckpointID != "v2" {
				t.Fatalf("expected automatic fork to select template checkpoint v2 (skipping cp-toolchain and cp-post-signing-template), got %+v", gotForks)
			}
		})

		t.Run("rejects template-labelled snapshot from an already-signed member before issuing fork", func(t *testing.T) {
			fSigned, scopeSigned, providerSigned, opsSigned := newSpritePoolFixture(t, "")
			setSpriteAllocationFixture(t, fSigned, 1, 0)
			if err := opsSigned.ScaleSpritePool(t.Context(), scopeSigned, false); err != nil {
				t.Fatal(err)
			}
			runnerSigned := providerSigned.runners[0]
			viewSigned, err := opsSigned.SpritePoolResponse(t.Context(), scopeSigned)
			if err != nil {
				t.Fatal(err)
			}
			signedMemberName := viewSigned.Members[0].Name
			signingKeyPath := "/api/v2/organizations/" + string(scopeSigned.Organization) + "/runners/" + runnerSigned.RunnerID + "/signing-key"
			resp := hubfixture.Request(t, fSigned.Hub.Handler(), http.MethodPut, signingKeyPath, runnerSigned.Credential, runnerauth.SigningKeyOwnership{
				GitHubHost:    "github.com",
				GitHubAccount: "alice-example",
				GitHubKeyID:   1290086,
				Fingerprint:   "SHA256:signedmemberfp",
				State:         "active",
			})
			if resp.Code != http.StatusOK {
				t.Fatalf("PUT signing-key status = %d: %s", resp.Code, resp.Body.String())
			}

			providerSigned.mu.Lock()
			if providerSigned.checkpointsBy == nil {
				providerSigned.checkpointsBy = map[string]string{}
			}
			// A checkpoint taken on the already-signed member after its creation, even if labelled "base template".
			providerSigned.checkpointsBy[signedMemberName] = `[{"id":"cp-member-template","comment":"base template","create_time":"2030-01-01T00:00:00Z"}]`
			providerSigned.mu.Unlock()

			poolCfg, err := opsSigned.ReadSpritePool(t.Context(), scopeSigned)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := opsSigned.SetSpritePoolCommand(t.Context(), scopeSigned, projectops.SpritePoolCommand{
				Mutation:           tracker.Mutation{IdempotencyKey: "fork-from-signed-member"},
				PoolSettings:       sprites.PoolSettings{MinRunners: 2, MaxRunners: 2, IdleSeconds: 300, Revision: poolCfg.Revision},
				TemplateSprite:     new(signedMemberName),
				SourceCheckpointID: new("cp-member-template"),
			}); err != nil {
				t.Fatal(err)
			}
			_ = opsSigned.ScaleSpritePool(t.Context(), scopeSigned, true)
			providerSigned.mu.Lock()
			forks := len(providerSigned.forkCalls)
			providerSigned.mu.Unlock()
			if forks != 0 {
				t.Fatalf("expected 0 fork calls for template-labelled post-signing snapshot on signed member %q, got %d", signedMemberName, forks)
			}
		})
	})

	t.Run("removing runner during outstanding create preserves uncertainty until delayed key appears", func(t *testing.T) {
		t.Parallel()
		fRevoke, scopeRevoke, providerRevoke, baseOpsRevoke := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, fRevoke, 1, 0)
		if err := baseOpsRevoke.ScaleSpritePool(t.Context(), scopeRevoke, false); err != nil {
			t.Fatal(err)
		}
		runnerRevoke := providerRevoke.runners[0]
		viewRevoke, err := baseOpsRevoke.SpritePoolResponse(t.Context(), scopeRevoke)
		if err != nil {
			t.Fatal(err)
		}
		memberName := viewRevoke.Members[0].Name

		// Generate a real public key so we have a valid fingerprint matching the delayed key.
		tmpHome := t.TempDir()
		tempAuth := &fakeRetirementSigningAuthority{
			host:    "github.com",
			account: "delayed-owner",
			nextID:  7000,
			keys:    map[int64]signing.GitHubSigningKey{},
		}
		tempRes, err := signing.SetupManagedSigning(t.Context(), signing.SetupManagedOptions{
			MemberName: memberName,
			HomeDir:    tmpHome,
			Authority:  tempAuth,
		})
		if err != nil {
			t.Fatalf("SetupManagedSigning helper: %v", err)
		}
		delayedKey := tempAuth.keys[tempRes.Ownership.GitHubKeyID]

		// Record pre-create "creating" state with key ID 0 via dedicated signing-key endpoint.
		signingKeyPath := "/api/v2/organizations/" + string(scopeRevoke.Organization) + "/runners/" + runnerRevoke.RunnerID + "/signing-key"
		putResp := hubfixture.Request(t, fRevoke.Hub.Handler(), http.MethodPut, signingKeyPath, runnerRevoke.Credential, runnerauth.SigningKeyOwnership{
			GitHubHost:    "github.com",
			GitHubAccount: "delayed-owner",
			GitHubKeyID:   0,
			Fingerprint:   tempRes.Ownership.Fingerprint,
			State:         "creating",
		})
		if putResp.Code != http.StatusOK {
			t.Fatalf("PUT signing-key creating status = %d: %s", putResp.Code, putResp.Body.String())
		}

		// Operator removes the runner while the GitHub create is still outstanding.
		revokePath := "/api/v2/organizations/" + string(scopeRevoke.Organization) + "/runners/" + runnerRevoke.RunnerID
		revokeResp := hubfixture.Request(t, fRevoke.Hub.Handler(), http.MethodDelete, revokePath, fRevoke.Hub.AdminToken(), nil)
		if revokeResp.Code != http.StatusNoContent {
			t.Fatalf("DELETE runner status = %d: %s", revokeResp.Code, revokeResp.Body.String())
		}
		afterRevoke, err := baseOpsRevoke.SpritePoolResponse(t.Context(), scopeRevoke)
		if err != nil {
			t.Fatal(err)
		}
		if afterRevoke.Members[0].State != "deleting" || afterRevoke.Members[0].SigningKeyState != "cleanup_uncertain" {
			t.Fatalf("expected deleting+cleanup_uncertain after removing runner with outstanding create, got %+v", afterRevoke.Members[0])
		}

		// First retirement attempt sees an empty GitHub listing: must stay uncertain and retain ownership.
		delayedAuth := &fakeRetirementSigningAuthority{
			host:    "github.com",
			account: "delayed-owner",
			keys:    map[int64]signing.GitHubSigningKey{},
		}
		opsRevoke := baseOpsRevoke.WithSigningKeyAuthority(func(context.Context, string, string) signing.SigningKeyAuthority {
			return delayedAuth
		})
		if err := opsRevoke.RetirePoolSpriteMember(t.Context(), scopeRevoke, memberName); !errors.Is(err, signing.ErrSigningKeyWriteUncertain) {
			t.Fatalf("first RetirePoolSpriteMember with empty listing err = %v, want ErrSigningKeyWriteUncertain", err)
		}
		afterEmpty, err := opsRevoke.SpritePoolResponse(t.Context(), scopeRevoke)
		if err != nil {
			t.Fatal(err)
		}
		if afterEmpty.Members[0].State != "deleting" || afterEmpty.Members[0].SigningKeyState != "cleanup_uncertain" || afterEmpty.Members[0].SigningKeyAccount != "delayed-owner" {
			t.Fatalf("expected member to retain deleting+cleanup_uncertain ownership after empty listing, got %+v", afterEmpty.Members[0])
		}

		// Later listing now contains the delayed key: retirement reconciles by fingerprint, deletes it, and finalizes.
		delayedAuth.mu.Lock()
		delayedAuth.keys[delayedKey.ID] = delayedKey
		delayedAuth.mu.Unlock()
		if err := opsRevoke.RetirePoolSpriteMember(t.Context(), scopeRevoke, memberName); err != nil {
			t.Fatalf("RetirePoolSpriteMember after delayed key appeared: %v", err)
		}
		delayedAuth.mu.Lock()
		gotDeletes := append([]int64(nil), delayedAuth.deleteCalls...)
		remaining := len(delayedAuth.keys)
		delayedAuth.mu.Unlock()
		if len(gotDeletes) != 1 || gotDeletes[0] != delayedKey.ID || remaining != 0 {
			t.Fatalf("expected exact delayed key %d deleted, deletes=%v remaining=%d", delayedKey.ID, gotDeletes, remaining)
		}
		finalView, err := opsRevoke.SpritePoolResponse(t.Context(), scopeRevoke)
		if err != nil {
			t.Fatal(err)
		}
		if finalView.Members[0].State != "deleted" || finalView.Members[0].SigningKeyState != "cleaned" {
			t.Fatalf("expected deleted+cleaned after delayed key deletion, got %+v", finalView.Members[0])
		}
	})

	t.Run("signing ownership updates preserve active unsigned diagnostic and backend isolation until regular heartbeat reloads", func(t *testing.T) {
		t.Parallel()
		fObs, scopeObs, providerObs, opsObs := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, fObs, 1, 0)
		if err := opsObs.ScaleSpritePool(t.Context(), scopeObs, false); err != nil {
			t.Fatal(err)
		}
		runnerObs := providerObs.runners[0]
		heartbeatPath := fObs.Base + "/machines/" + string(runnerObs.MachineID) + "/heartbeat"
		signingKeyPath := "/api/v2/organizations/" + string(scopeObs.Organization) + "/runners/" + runnerObs.RunnerID + "/signing-key"
		runnersPath := "/api/v2/organizations/" + string(scopeObs.Organization) + "/runners"

		// 1. Running runner reports its real BackendIsolation and an unsigned commit_signing diagnostic.
		wantIsolation := isolation.Report{
			"codex": {isolation.NativeTrusted},
		}
		unsignedProblem := runnerauth.Problem{
			Code:    "settings_invalid",
			Check:   "commit_signing",
			Message: "Commit signing unavailable; runner commits are unsigned.",
			FixHint: "Run detent hub runner setup-signing.",
		}
		hb1 := hubfixture.Request(t, fObs.Hub.Handler(), http.MethodPost, heartbeatPath, runnerObs.Credential, map[string]any{
			"display_name":      runnerObs.DisplayName,
			"capacity":          runnerObs.Capacity,
			"version":           runnerObs.Version,
			"sprite_name":       runnerObs.SpriteName,
			"backend_isolation": wantIsolation,
			"problems":          []runnerauth.Problem{unsignedProblem},
		})
		if hb1.Code != http.StatusOK {
			t.Fatalf("initial heartbeat status = %d: %s", hb1.Code, hb1.Body.String())
		}

		readRunner := func() runnerauth.Runner {
			t.Helper()
			resp := hubfixture.Request(t, fObs.Hub.Handler(), http.MethodGet, runnersPath, fObs.Hub.AdminToken(), nil)
			if resp.Code != http.StatusOK {
				t.Fatalf("GET runners status = %d: %s", resp.Code, resp.Body.String())
			}
			var runners []runnerauth.Runner
			hubfixture.Decode(t, resp, &runners)
			for _, r := range runners {
				if r.RunnerID == runnerObs.RunnerID {
					return r
				}
			}
			t.Fatalf("runner %s not found in %+v", runnerObs.RunnerID, runners)
			return runnerauth.Runner{}
		}

		// 2. setup-signing persists pre-create "creating" and post-create "active" ownership via PUT /signing-key.
		for _, payload := range []runnerauth.SigningKeyOwnership{
			{
				GitHubHost:    "github.com",
				GitHubAccount: "alice-example",
				GitHubKeyID:   0,
				Fingerprint:   "SHA256:preserveobs",
				State:         "creating",
			},
			{
				GitHubHost:    "github.com",
				GitHubAccount: "alice-example",
				GitHubKeyID:   445566,
				Fingerprint:   "SHA256:preserveobs",
				State:         "active",
			},
		} {
			putResp := hubfixture.Request(t, fObs.Hub.Handler(), http.MethodPut, signingKeyPath, runnerObs.Credential, payload)
			if putResp.Code != http.StatusOK {
				t.Fatalf("PUT signing-key (%s) status = %d: %s", payload.State, putResp.Code, putResp.Body.String())
			}
			got := readRunner()
			if !slices.Equal(got.BackendIsolation["codex"], []string{isolation.NativeTrusted}) {
				t.Fatalf("after PUT signing-key (%s): backend isolation was clobbered: %+v", payload.State, got.BackendIsolation)
			}
			hasUnsigned := false
			for _, p := range got.Problems {
				if p.Check == "commit_signing" {
					hasUnsigned = true
				}
			}
			if !hasUnsigned {
				t.Fatalf("after PUT signing-key (%s): unsigned commit_signing diagnostic was cleared prematurely: %+v", payload.State, got.Problems)
			}
		}

		// 3. Regular runner heartbeat after idle reload clears commit_signing while keeping BackendIsolation and signing ownership.
		hb2 := hubfixture.Request(t, fObs.Hub.Handler(), http.MethodPost, heartbeatPath, runnerObs.Credential, map[string]any{
			"display_name":      runnerObs.DisplayName,
			"capacity":          runnerObs.Capacity,
			"version":           runnerObs.Version,
			"sprite_name":       runnerObs.SpriteName,
			"backend_isolation": wantIsolation,
			"problems":          []runnerauth.Problem{},
		})
		if hb2.Code != http.StatusOK {
			t.Fatalf("post-reload heartbeat status = %d: %s", hb2.Code, hb2.Body.String())
		}
		afterReload := readRunner()
		if !slices.Equal(afterReload.BackendIsolation["codex"], []string{isolation.NativeTrusted}) {
			t.Fatalf("after idle reload heartbeat: backend isolation = %+v", afterReload.BackendIsolation)
		}
		for _, p := range afterReload.Problems {
			if p.Check == "commit_signing" {
				t.Fatalf("expected commit_signing diagnostic cleared after idle reload heartbeat, got %+v", afterReload.Problems)
			}
		}
		viewAfter, err := opsObs.SpritePoolResponse(t.Context(), scopeObs)
		if err != nil {
			t.Fatal(err)
		}
		if viewAfter.Members[0].SigningKeyAccount != "alice-example" || viewAfter.Members[0].SigningKeyState != "active" {
			t.Fatalf("expected signing key ownership preserved after regular heartbeat, got %+v", viewAfter.Members[0])
		}
	})

	t.Run("retirement pauses after initial read while creating reservation commits and preserves reservation", func(t *testing.T) {
		t.Parallel()
		fRace, scopeRace, providerRace, baseOpsRace := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, fRace, 1, 0)
		if err := baseOpsRace.ScaleSpritePool(t.Context(), scopeRace, false); err != nil {
			t.Fatal(err)
		}
		runnerRace := providerRace.runners[0]
		viewRace, err := baseOpsRace.SpritePoolResponse(t.Context(), scopeRace)
		if err != nil {
			t.Fatal(err)
		}
		memberName := viewRace.Members[0].Name

		readPaused := make(chan struct{})
		releaseRead := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseRead) }) })

		pausingRepo := &pausingSpriteMemberRepository{
			Repository:  fRace.Hub.Repository,
			targetName:  memberName,
			readPaused:  readPaused,
			releaseRead: releaseRead,
		}
		placementRace := testPlacementOps(fRace.Hub)
		hostRace := testSpriteHost{hub: fRace.Hub, placement: placementRace, clock: providerRace.clock}
		opsRace := projectops.NewSprites(projectops.SpriteDeps{
			Repository:        pausingRepo,
			AccessRepository:  fRace.Hub.Repository,
			Clock:             providerRace.clock,
			Logger:            hubfixture.DiscardLogger(),
			Version:           fRace.Hub.Config.Version,
			HostedEnabled:     fRace.Hub.Config.Hosted != nil,
			HostedPublicURL:   fRace.Hub.Config.Hosted.PublicURL,
			SecretKeys:        fRace.Hub.Config.SecretKeys,
			SpritesHTTPClient: fRace.Hub.Config.SpritesHTTPClient,
			Auth:              hostRace,
			Secrets:           hostRace,
			Budget:            hostRace,
			Placement:         placementRace,
			Runtime:           hostRace,
		})

		retireDone := make(chan error, 1)
		go func() {
			retireDone <- opsRace.RetirePoolSpriteMember(t.Context(), scopeRace, memberName)
		}()

		select {
		case <-readPaused:
		case <-t.Context().Done():
			t.Fatal("timed out waiting for retirement initial SpriteMember read")
		}

		// Commit the creating reservation AFTER retirement's initial read and BEFORE it resumes.
		signingKeyPath := "/api/v2/organizations/" + string(scopeRace.Organization) + "/runners/" + runnerRace.RunnerID + "/signing-key"
		putResp := hubfixture.Request(t, fRace.Hub.Handler(), http.MethodPut, signingKeyPath, runnerRace.Credential, runnerauth.SigningKeyOwnership{
			GitHubHost:    "github.com",
			GitHubAccount: "race-owner",
			GitHubKeyID:   0,
			Fingerprint:   "SHA256:racedcreatingfp",
			State:         "creating",
		})
		if putResp.Code != http.StatusOK {
			t.Fatalf("PUT signing-key creating status = %d: %s", putResp.Code, putResp.Body.String())
		}

		releaseOnce.Do(func() { close(releaseRead) })
		retireErr := <-retireDone
		if !errors.Is(retireErr, projectops.ErrSpriteMemberDraining) {
			t.Fatalf("RetirePoolSpriteMember err = %v, want ErrSpriteMemberDraining", retireErr)
		}

		afterView, err := baseOpsRace.SpritePoolResponse(t.Context(), scopeRace)
		if err != nil {
			t.Fatal(err)
		}
		if len(afterView.Members) != 1 {
			t.Fatalf("members = %d, want 1", len(afterView.Members))
		}
		got := afterView.Members[0]
		if got.State != "deleting" || got.SigningKeyState != "creating" || got.SigningKeyAccount != "race-owner" {
			t.Fatalf("retirement overwrote concurrent creating reservation: %+v", got)
		}
	})

	t.Run("failed-provisioning RetirePoolSpriteReservation pauses after initial read while creating reservation commits and preserves reservation", func(t *testing.T) {
		t.Parallel()
		fRace, scopeRace, providerRace, baseOpsRace := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, fRace, 1, 0)
		if err := baseOpsRace.ScaleSpritePool(t.Context(), scopeRace, false); err != nil {
			t.Fatal(err)
		}
		runnerRace := providerRace.runners[0]
		viewRace, err := baseOpsRace.SpritePoolResponse(t.Context(), scopeRace)
		if err != nil {
			t.Fatal(err)
		}
		memberName := viewRace.Members[0].Name
		enrollmentID := viewRace.Members[0].EnrollmentID

		if err := fRace.Hub.Repository.WriteTenant(t.Context(), scopeRace.Organization, corestore.Serving, func(w tenantstore.Writer) error {
			membership, err := w.RunnerSpriteMembershipByEnrollment(t.Context(), enrollmentID)
			if err != nil {
				return err
			}
			membership.State = "bootstrapping"
			return w.UpdateRunnerSpriteMembership(t.Context(), membership)
		}); err != nil {
			t.Fatal(err)
		}

		readPaused := make(chan struct{})
		releaseRead := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseRead) }) })

		pausingRepo := &pausingSpriteMemberRepository{
			Repository:  fRace.Hub.Repository,
			targetName:  memberName,
			readPaused:  readPaused,
			releaseRead: releaseRead,
		}
		placementRace := testPlacementOps(fRace.Hub)
		hostRace := testSpriteHost{hub: fRace.Hub, placement: placementRace, clock: providerRace.clock}
		opsRace := projectops.NewSprites(projectops.SpriteDeps{
			Repository:        pausingRepo,
			AccessRepository:  fRace.Hub.Repository,
			Clock:             providerRace.clock,
			Logger:            hubfixture.DiscardLogger(),
			Version:           fRace.Hub.Config.Version,
			HostedEnabled:     fRace.Hub.Config.Hosted != nil,
			HostedPublicURL:   fRace.Hub.Config.Hosted.PublicURL,
			SecretKeys:        fRace.Hub.Config.SecretKeys,
			SpritesHTTPClient: fRace.Hub.Config.SpritesHTTPClient,
			Auth:              hostRace,
			Secrets:           hostRace,
			Budget:            hostRace,
			Placement:         placementRace,
			Runtime:           hostRace,
		})

		retireDone := make(chan error, 1)
		go func() {
			retireDone <- opsRace.RetirePoolSpriteReservation(t.Context(), scopeRace, memberName, "bootstrap failed\n", true)
		}()

		select {
		case <-readPaused:
		case <-t.Context().Done():
			t.Fatal("timed out waiting for RetirePoolSpriteReservation initial SpriteMember read")
		}

		signingKeyPath := "/api/v2/organizations/" + string(scopeRace.Organization) + "/runners/" + runnerRace.RunnerID + "/signing-key"
		putResp := hubfixture.Request(t, fRace.Hub.Handler(), http.MethodPut, signingKeyPath, runnerRace.Credential, runnerauth.SigningKeyOwnership{
			GitHubHost:    "github.com",
			GitHubAccount: "race-owner",
			GitHubKeyID:   0,
			Fingerprint:   "SHA256:racedreservationfp",
			State:         "creating",
		})
		if putResp.Code != http.StatusOK {
			t.Fatalf("PUT signing-key creating status = %d: %s", putResp.Code, putResp.Body.String())
		}

		releaseOnce.Do(func() { close(releaseRead) })
		if retireErr := <-retireDone; retireErr != nil {
			t.Fatalf("RetirePoolSpriteReservation err = %v, want nil", retireErr)
		}

		var persisted runnerstore.SpriteMembership
		if err := fRace.Hub.Repository.ReadTenantSnapshot(t.Context(), scopeRace.Organization, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			persisted, err = r.RunnerSpriteMembershipByEnrollment(t.Context(), enrollmentID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if persisted.State != "deleting" || persisted.SigningKeyState != "creating" || persisted.SigningKeyGitHubAccount != "race-owner" || persisted.SigningKeyFingerprint != "SHA256:racedreservationfp" {
			t.Fatalf("RetirePoolSpriteReservation overwrote concurrent creating reservation: %+v", persisted)
		}
	})

	t.Run("dedicated signing-key endpoint rejects enrolled runner without Sprite membership and creates zero GitHub keys", func(t *testing.T) {
		t.Parallel()
		fNoMember, scopeNoMember, _, _ := newSpritePoolFixture(t, "")
		nonSprite := hubfixture.PrepareRunner(t, fNoMember, runnerauth.Read, runnerauth.Heartbeat)
		nonSprite.Enroll(t)

		signingKeyPath := "/api/v2/organizations/" + string(scopeNoMember.Organization) + "/runners/" + nonSprite.Binding.RunnerID + "/signing-key"
		directResp := hubfixture.Request(t, fNoMember.Hub.Handler(), http.MethodPut, signingKeyPath, nonSprite.Redemption.Credential, runnerauth.SigningKeyOwnership{
			GitHubHost:    "github.com",
			GitHubAccount: "non-sprite-user",
			GitHubKeyID:   0,
			Fingerprint:   "SHA256:nonspritefp",
			State:         "creating",
		})
		if directResp.Code != http.StatusUnprocessableEntity {
			t.Fatalf("PUT signing-key for non-Sprite runner status = %d, want 422: %s", directResp.Code, directResp.Body.String())
		}

		fakeAuthNoMember := &fakeRetirementSigningAuthority{
			host:    "github.com",
			account: "non-sprite-user",
			nextID:  9000,
			keys:    map[int64]signing.GitHubSigningKey{},
		}
		_, setupErr := signing.SetupManagedSigning(t.Context(), signing.SetupManagedOptions{
			MemberName: "non-sprite-runner",
			HomeDir:    t.TempDir(),
			Authority:  fakeAuthNoMember,
			RecordOwnership: func(_ context.Context, owned signing.ManagedKeyOwnership) error {
				resp := hubfixture.Request(t, fNoMember.Hub.Handler(), http.MethodPut, signingKeyPath, nonSprite.Redemption.Credential, runnerauth.SigningKeyOwnership{
					GitHubHost:    owned.GitHubHost,
					GitHubAccount: owned.GitHubAccount,
					GitHubKeyID:   owned.GitHubKeyID,
					Fingerprint:   owned.Fingerprint,
					State:         owned.State,
					CleanupError:  owned.CleanupError,
				})
				if resp.Code != http.StatusOK {
					return errors.New(resp.Body.String())
				}
				return nil
			},
		})
		if setupErr == nil {
			t.Fatal("SetupManagedSigning must fail when dedicated signing-key endpoint rejects non-Sprite runner")
		}
		fakeAuthNoMember.mu.Lock()
		createdKeys := len(fakeAuthNoMember.keys)
		fakeAuthNoMember.mu.Unlock()
		if createdKeys != 0 {
			t.Fatalf("expected 0 GitHub keys created for runner without Sprite membership, got %d", createdKeys)
		}
	})
}

type pausingSpriteMemberRepository struct {
	tenantstore.Repository
	targetName  string
	readPaused  chan struct{}
	releaseRead chan struct{}
	pauseOnce   sync.Once
}

func (r *pausingSpriteMemberRepository) WriteTenant(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, fn func(tenantstore.Writer) error) error {
	return r.Repository.WriteTenant(ctx, org, workload, func(w tenantstore.Writer) error {
		sw, ok := w.(postgres.SpriteWriter)
		if !ok {
			return fn(w)
		}
		return fn(&pausingSpriteMemberWriter{
			Writer:       w,
			SpriteWriter: sw,
			repo:         r,
		})
	})
}

type pausingSpriteMemberWriter struct {
	tenantstore.Writer
	postgres.SpriteWriter
	repo *pausingSpriteMemberRepository
}

func (w *pausingSpriteMemberWriter) CreateRunnerSpriteMembership(ctx context.Context, m runnerstore.SpriteMembership) error {
	return w.Writer.CreateRunnerSpriteMembership(ctx, m)
}

func (w *pausingSpriteMemberWriter) UpdateRunnerSpriteMembership(ctx context.Context, m runnerstore.SpriteMembership) error {
	return w.Writer.UpdateRunnerSpriteMembership(ctx, m)
}

func (w *pausingSpriteMemberWriter) SpriteMember(ctx context.Context, name string) (postgres.SpriteMember, error) {
	row, err := w.SpriteWriter.SpriteMember(ctx, name)
	if err != nil {
		return row, err
	}
	if name == w.repo.targetName {
		w.repo.pauseOnce.Do(func() {
			close(w.repo.readPaused)
			select {
			case <-w.repo.releaseRead:
			case <-ctx.Done():
			}
		})
	}
	return row, nil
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

	t.Run("unreachable Sprite via production exec path preserves cleanup_pending and keeps member deleting", func(t *testing.T) {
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
				GitHubKeyID:   4243,
				Fingerprint:   "SHA256:exampleunreachable",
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

		// Exercise the production Sprite exec cleanup branch (no WithSigningKeyAuthority override)
		// when the Sprite is unreachable.
		provider.mu.Lock()
		provider.fail = "exec-unreachable"
		provider.mu.Unlock()

		if err := baseOps.RetirePoolSpriteMember(t.Context(), scope, memberName); err == nil {
			t.Fatal("expected error when production Sprite exec cleanup cannot reach the Sprite")
		}
		after, err := baseOps.SpritePoolResponse(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		if after.Members[0].State != "deleting" || after.Members[0].SigningKeyState != "cleanup_pending" || after.Members[0].SigningKeyCleanupError == "" {
			t.Fatalf("expected deleting+cleanup_pending with cleanup error on unreachable Sprite, got %+v", after.Members[0])
		}
	})

	t.Run("exec retirement preserves cleanup_uncertain across failed attempts and passes state to cleanup-signing", func(t *testing.T) {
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
				GitHubKeyID:   0,
				Fingerprint:   "SHA256:exampleuncertainexec",
				State:         "cleanup_uncertain",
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

		provider.mu.Lock()
		provider.fail = "cleanup-exec-fail"
		provider.mu.Unlock()

		for attempt := range 2 {
			if err := baseOps.RetirePoolSpriteMember(t.Context(), scope, memberName); err == nil {
				t.Fatalf("attempt %d: expected error when exec cleanup fails for uncertain key", attempt)
			}
			after, err := baseOps.SpritePoolResponse(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			if after.Members[0].State != "deleting" || after.Members[0].SigningKeyState != "cleanup_uncertain" {
				t.Fatalf("attempt %d: expected deleting+cleanup_uncertain preserved, got %+v", attempt, after.Members[0])
			}
		}
		provider.mu.Lock()
		scripts := append([]string(nil), provider.scripts...)
		provider.mu.Unlock()
		if len(scripts) < 2 {
			t.Fatalf("expected cleanup-signing scripts recorded, got %d", len(scripts))
		}
		for _, script := range scripts[len(scripts)-2:] {
			if !strings.Contains(script, "--state 'cleanup_uncertain'") {
				t.Fatalf("expected cleanup-signing script to forward --state 'cleanup_uncertain', got %q", script)
			}
		}

		// Once the delayed key appears and cleanup-signing succeeds, retirement marks cleaned and deleted.
		provider.mu.Lock()
		provider.fail = ""
		provider.mu.Unlock()
		if err := baseOps.RetirePoolSpriteMember(t.Context(), scope, memberName); err != nil {
			t.Fatalf("RetirePoolSpriteMember after delayed key cleaned: %v", err)
		}
		finalView, err := baseOps.SpritePoolResponse(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		if len(finalView.Members) != 1 || finalView.Members[0].State != "deleted" || finalView.Members[0].SigningKeyState != "cleaned" || finalView.Members[0].SigningKeyCleanupError != "" {
			t.Fatalf("expected member state=deleted and signing_key_state=cleaned, got %+v", finalView.Members)
		}
	})

	t.Run("uncertain create followed by failed list persists cleanup_uncertain so retirement reconciles while identity exists", func(t *testing.T) {
		t.Parallel()
		f, scope, provider, baseOps := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, f, 1, 0)
		if err := baseOps.ScaleSpritePool(t.Context(), scope, false); err != nil {
			t.Fatal(err)
		}
		runner := provider.runners[0]
		view, err := baseOps.SpritePoolResponse(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		memberName := view.Members[0].Name
		signingKeyPath := "/api/v2/organizations/" + string(scope.Organization) + "/runners/" + runner.RunnerID + "/signing-key"

		fakeAuth := &fakeUncertainCreateFailedListAuthority{
			host:    "github.com",
			account: "uncertain-owner",
			nextID:  6100,
			keys: map[int64]signing.GitHubSigningKey{
				9999: {ID: 9999, Title: "Detent " + memberName + " signing", Key: "ssh-ed25519 AAAAunrelated"},
			},
		}
		home := t.TempDir()
		_, setupErr := signing.SetupManagedSigning(t.Context(), signing.SetupManagedOptions{
			MemberName: memberName,
			HomeDir:    home,
			Authority:  fakeAuth,
			RecordOwnership: func(_ context.Context, owned signing.ManagedKeyOwnership) error {
				resp := hubfixture.Request(t, f.Hub.Handler(), http.MethodPut, signingKeyPath, runner.Credential, runnerauth.SigningKeyOwnership{
					GitHubHost:    owned.GitHubHost,
					GitHubAccount: owned.GitHubAccount,
					GitHubKeyID:   owned.GitHubKeyID,
					Fingerprint:   owned.Fingerprint,
					State:         owned.State,
					CleanupError:  owned.CleanupError,
				})
				if resp.Code != http.StatusOK {
					return errors.New(resp.Body.String())
				}
				return nil
			},
		})
		if !errors.Is(setupErr, signing.ErrSigningKeyWriteUncertain) {
			t.Fatalf("SetupManagedSigning err = %v, want ErrSigningKeyWriteUncertain", setupErr)
		}

		afterSetup, err := baseOps.SpritePoolResponse(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		if afterSetup.Members[0].SigningKeyState != "cleanup_uncertain" {
			t.Fatalf("expected Hub signing_key_state=cleanup_uncertain after uncertain create + failed list, got %+v", afterSetup.Members[0])
		}

		// GitHub recovers and exposes the committed key; retirement while runner identity still exists
		// must reconcile by recorded fingerprint instead of returning ErrSpriteMemberDraining.
		fakeAuth.mu.Lock()
		fakeAuth.failList = false
		fakeAuth.mu.Unlock()

		ops := baseOps.WithSigningKeyAuthority(func(context.Context, string, string) signing.SigningKeyAuthority {
			return fakeAuth
		})
		if err := ops.RetirePoolSpriteMember(t.Context(), scope, memberName); err != nil {
			t.Fatalf("RetirePoolSpriteMember after GitHub recovery err = %v", err)
		}
		fakeAuth.mu.Lock()
		gotDeletes := append([]int64(nil), fakeAuth.deleteCalls...)
		_, unrelatedKept := fakeAuth.keys[9999]
		remaining := len(fakeAuth.keys)
		fakeAuth.mu.Unlock()
		if len(gotDeletes) != 1 || gotDeletes[0] != 6101 || !unrelatedKept || remaining != 1 {
			t.Fatalf("expected exact committed key 6101 deleted and unrelated 9999 kept, deletes=%v unrelatedKept=%t remaining=%d", gotDeletes, unrelatedKept, remaining)
		}
		finalView, err := ops.SpritePoolResponse(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		if finalView.Members[0].State != "deleted" || finalView.Members[0].SigningKeyState != "cleaned" {
			t.Fatalf("expected deleted+cleaned after retirement reconciliation, got %+v", finalView.Members[0])
		}
	})

	t.Run("operator runner removal preserves retirement-authorized identity lookup until cleanup completes", func(t *testing.T) {
		t.Parallel()
		f, scope, provider, baseOps := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, f, 1, 0)
		if err := baseOps.ScaleSpritePool(t.Context(), scope, false); err != nil {
			t.Fatal(err)
		}
		runner := provider.runners[0]
		view, err := baseOps.SpritePoolResponse(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		memberName := view.Members[0].Name

		signingKeyPath := "/api/v2/organizations/" + string(scope.Organization) + "/runners/" + runner.RunnerID + "/signing-key"
		putResp := hubfixture.Request(t, f.Hub.Handler(), http.MethodPut, signingKeyPath, runner.Credential, runnerauth.SigningKeyOwnership{
			GitHubHost:    "github.com",
			GitHubAccount: "alice-example",
			GitHubKeyID:   1290086,
			Fingerprint:   "SHA256:exampleoperatorremove",
			State:         "active",
		})
		hubfixture.RequireStatus(t, putResp, http.StatusOK)

		runnerIdentityPath := "/api/v2/organizations/" + string(scope.Organization) + "/runners/" + runner.RunnerID
		revokeResp := hubfixture.Request(t, f.Hub.Handler(), http.MethodDelete, runnerIdentityPath, f.Hub.AdminToken(), nil)
		hubfixture.RequireStatus(t, revokeResp, http.StatusNoContent)

		// Revoked credential must remain rejected on non-cleanup endpoints (mutations and heartbeats).
		mutResp := hubfixture.Request(t, f.Hub.Handler(), http.MethodPut, signingKeyPath, runner.Credential, runnerauth.SigningKeyOwnership{
			GitHubHost:    "github.com",
			GitHubAccount: "alice-example",
			GitHubKeyID:   1290086,
			Fingerprint:   "SHA256:exampleoperatorremove",
			State:         "active",
		})
		if mutResp.Code != http.StatusUnauthorized {
			t.Fatalf("revoked runner PUT signing-key status = %d, want 401", mutResp.Code)
		}
		hbResp := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/machines/"+string(runner.MachineID)+"/heartbeat", runner.Credential, map[string]any{
			"display_name": runner.DisplayName,
			"capacity":     runner.Capacity,
			"version":      runner.Version,
		})
		if hbResp.Code != http.StatusUnauthorized {
			t.Fatalf("revoked runner heartbeat status = %d, want 401", hbResp.Code)
		}

		// Read-only runner identity lookup for cleanup-signing must succeed with CleanupAuthorized=true.
		idResp := hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, runnerIdentityPath, runner.Credential, nil)
		hubfixture.RequireStatus(t, idResp, http.StatusOK)
		var id runnerauth.Identity
		hubfixture.Decode(t, idResp, &id)
		if id.SigningKey == nil || !id.SigningKey.CleanupAuthorized || id.SigningKey.GitHubKeyID != 1290086 || id.SigningKey.State != "cleanup_pending" {
			t.Fatalf("expected CleanupAuthorized=true with exact key ID 1290086 after operator removal, got %+v", id.SigningKey)
		}

		// Complete retirement cleanup via RetirePoolSpriteMember, then verify even GET /runners/:runner is denied.
		fakeAuth := &fakeRetirementSigningAuthority{
			host:    "github.com",
			account: "alice-example",
			keys: map[int64]signing.GitHubSigningKey{
				1290086: {ID: 1290086, Title: "Detent " + memberName + " signing", Key: "ssh-ed25519 AAAAowned"},
				9999999: {ID: 9999999, Title: "Detent " + memberName + " signing", Key: "ssh-ed25519 AAAAunrelated"},
			},
		}
		ops := baseOps.WithSigningKeyAuthority(func(context.Context, string, string) signing.SigningKeyAuthority {
			return fakeAuth
		})
		if err := ops.RetirePoolSpriteMember(t.Context(), scope, memberName); err != nil {
			t.Fatalf("RetirePoolSpriteMember after operator removal: %v", err)
		}
		if len(fakeAuth.deleteCalls) != 1 || fakeAuth.deleteCalls[0] != 1290086 {
			t.Fatalf("expected exact owned key ID 1290086 deleted, got %v", fakeAuth.deleteCalls)
		}
		if _, stillExists := fakeAuth.keys[9999999]; !stillExists {
			t.Fatal("unrelated key 9999999 must not be deleted")
		}
		afterCleanResp := hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, runnerIdentityPath, runner.Credential, nil)
		if afterCleanResp.Code != http.StatusUnauthorized {
			t.Fatalf("GET runner identity after signing key cleaned status = %d, want 401", afterCleanResp.Code)
		}
	})

	t.Run("stranded creating key visible on GitHub is deleted by retirement while runner identity still exists", func(t *testing.T) {
		t.Parallel()
		f, scope, provider, baseOps := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, f, 1, 0)
		if err := baseOps.ScaleSpritePool(t.Context(), scope, false); err != nil {
			t.Fatal(err)
		}
		placement := testPlacementOps(f.Hub)
		host := testSpriteHost{hub: f.Hub, placement: placement, clock: provider.clock}

		keyDir := t.TempDir()
		keyPath := filepath.Join(keyDir, "stranded_ed25519")
		if out, err := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", keyPath).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v (%s)", err, string(out))
		}
		pubBytes, err := os.ReadFile(keyPath + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		fpOut, err := exec.CommandContext(t.Context(), "ssh-keygen", "-lf", keyPath+".pub").CombinedOutput()
		if err != nil {
			t.Fatalf("ssh-keygen -lf: %v (%s)", err, string(fpOut))
		}
		fpFields := strings.Fields(string(fpOut))
		if len(fpFields) < 2 {
			t.Fatalf("unexpected fingerprint output: %q", string(fpOut))
		}
		strandedFP := fpFields[1]

		fakeAuth := &fakeUncertainCreateFailedListAuthority{
			host:    "github.com",
			account: "stranded-owner",
			keys: map[int64]signing.GitHubSigningKey{
				6099: {ID: 6099, Title: "Detent sprite stranded signing", Key: strings.TrimSpace(string(pubBytes))},
				6098: {ID: 6098, Title: "Detent sprite stranded signing", Key: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIManualOtherKey"},
			},
		}
		ops := projectops.NewSprites(projectops.SpriteDeps{
			Repository:        f.Hub.Repository,
			AccessRepository:  f.Hub.Repository,
			Clock:             provider.clock,
			Logger:            hubfixture.DiscardLogger(),
			Version:           f.Hub.Config.Version,
			HostedEnabled:     f.Hub.Config.Hosted != nil,
			HostedPublicURL:   f.Hub.Config.Hosted.PublicURL,
			SecretKeys:        f.Hub.Config.SecretKeys,
			SpritesHTTPClient: f.Hub.Config.SpritesHTTPClient,
			Auth:              host,
			Secrets:           host,
			Budget:            host,
			Placement:         placement,
			Runtime:           host,
			SigningKeyAuthority: func(_ context.Context, _, _ string) signing.SigningKeyAuthority {
				return fakeAuth
			},
		})
		runner := provider.runners[0]
		view, err := ops.SpritePoolResponse(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		memberName := view.Members[0].Name

		// Simulate setup recording pre-create ownership and exiting after GitHub created key 6099
		// before Hub received the active key ID, while the runner identity remains alive and idle.
		signingKeyPath := "/api/v2/organizations/" + string(scope.Organization) + "/runners/" + runner.RunnerID + "/signing-key"
		putResp := hubfixture.Request(t, f.Hub.Handler(), http.MethodPut, signingKeyPath, runner.Credential, runnerauth.SigningKeyOwnership{
			GitHubHost:    "github.com",
			GitHubAccount: "stranded-owner",
			GitHubKeyID:   0,
			Fingerprint:   strandedFP,
			State:         "creating",
		})
		if putResp.Code != http.StatusOK {
			t.Fatalf("PUT signing-key creating status = %d: %s", putResp.Code, putResp.Body.String())
		}

		if err := ops.RetirePoolSpriteMember(t.Context(), scope, memberName); err != nil {
			t.Fatalf("RetirePoolSpriteMember for stranded visible creating key err = %v, want nil", err)
		}

		fakeAuth.mu.Lock()
		gotDeletes := append([]int64(nil), fakeAuth.deleteCalls...)
		_, unrelatedSurvived := fakeAuth.keys[6098]
		remaining := len(fakeAuth.keys)
		fakeAuth.mu.Unlock()
		if len(gotDeletes) != 1 || gotDeletes[0] != 6099 || !unrelatedSurvived || remaining != 1 {
			t.Fatalf("expected exact stranded key 6099 deleted and unrelated 6098 kept, deletes=%v unrelatedSurvived=%t remaining=%d", gotDeletes, unrelatedSurvived, remaining)
		}
		finalView, err := ops.SpritePoolResponse(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		if len(finalView.Members) != 1 || finalView.Members[0].State != "deleted" || finalView.Members[0].SigningKeyState != "cleaned" {
			t.Fatalf("expected deleted+cleaned after stranded creating key retirement, got %+v", finalView.Members)
		}
	})
}

type fakeUncertainCreateFailedListAuthority struct {
	mu          sync.Mutex
	host        string
	account     string
	keys        map[int64]signing.GitHubSigningKey
	nextID      int64
	failList    bool
	deleteCalls []int64
}

func (f *fakeUncertainCreateFailedListAuthority) Host() string { return f.host }

func (f *fakeUncertainCreateFailedListAuthority) AuthenticatedUser(context.Context) (signing.GitHubUser, error) {
	return signing.GitHubUser{ID: 1, Login: f.account, Name: "Uncertain Owner", Email: "uncertain@example.invalid"}, nil
}

func (f *fakeUncertainCreateFailedListAuthority) ListSigningKeys(context.Context) ([]signing.GitHubSigningKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failList {
		return nil, signing.ErrSigningKeyAuthorityUnavailable
	}
	out := make([]signing.GitHubSigningKey, 0, len(f.keys))
	for _, k := range f.keys {
		out = append(out, k)
	}
	return out, nil
}

func (f *fakeUncertainCreateFailedListAuthority) CreateSigningKey(_ context.Context, title, publicKey string) (signing.GitHubSigningKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	if f.keys == nil {
		f.keys = make(map[int64]signing.GitHubSigningKey)
	}
	f.keys[f.nextID] = signing.GitHubSigningKey{ID: f.nextID, Title: title, Key: publicKey}
	f.failList = true
	return signing.GitHubSigningKey{}, signing.ErrSigningKeyWriteUncertain
}

func (f *fakeUncertainCreateFailedListAuthority) DeleteSigningKey(_ context.Context, keyID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls = append(f.deleteCalls, keyID)
	if _, ok := f.keys[keyID]; !ok {
		return signing.ErrSigningKeyNotFound
	}
	delete(f.keys, keyID)
	return nil
}
