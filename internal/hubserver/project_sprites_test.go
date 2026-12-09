package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestSpriteRunnerWake(t *testing.T) {
	t.Parallel()
	t.Run("wake sprite runners", testWakeSpriteRunners)
	t.Run("sprite wake secret", testSpriteWakeSecret)
	t.Run("fresh authority", testWakeSpriteRunnersFreshAuthority)
	t.Run("cancellation", testWakeSpriteRunnersCancellation)
	t.Run("eligibility uses caller context", testSpriteWakeEligibilityUsesCallerContext)
	t.Run("project isolation", testWakeSpriteRunnersProjectIsolation)
	t.Run("managed sprite members", testWakeManagedSpriteMembers)
	t.Run("for remote checks", testWakeSpriteRunnersForRemoteChecks)
	t.Run("for remote checks ignores busy awake sprite", testWakeSpriteRunnersForRemoteChecksIgnoresBusyAwakeSprite)
	t.Run("for remote checks targets check workers", testWakeSpriteRunnersForRemoteChecksTargetsCheckWorkers)
	t.Run("sprite pool snapshot retains check worker for remote check demand", testSpritePoolSnapshotRetainsCheckWorkerForRemoteCheckDemand)
	t.Run("get remote check job keeps paused sprite awake while running", testGetRemoteCheckJobKeepsPausedSpriteAwakeWhileRunning)
}

func testWakeSpriteRunners(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                   string
		heartbeatAgo           time.Duration
		dispatchable           bool
		storeToken             bool
		spriteStatus           int
		wantWoken              int
		wantWakeCalls          int
		organizationToken      bool
		organizationScope      bool
		wrongOrganizationToken bool
	}{
		{name: "paused runner with dispatchable work", heartbeatAgo: time.Minute, dispatchable: true, storeToken: true, spriteStatus: http.StatusOK, wantWoken: 1, wantWakeCalls: 1},
		{name: "organization runner inherits token", heartbeatAgo: time.Minute, dispatchable: true, organizationToken: true, organizationScope: true, spriteStatus: http.StatusOK, wantWoken: 1, wantWakeCalls: 1},
		{name: "project token overrides organization token", heartbeatAgo: time.Minute, dispatchable: true, storeToken: true, organizationToken: true, wrongOrganizationToken: true, spriteStatus: http.StatusOK, wantWoken: 1, wantWakeCalls: 1},
		{name: "organization token cannot cross tenant", heartbeatAgo: time.Minute, dispatchable: true, organizationToken: true, organizationScope: true, wrongOrganizationToken: true, spriteStatus: http.StatusOK},
		{name: "awake runner is left alone", heartbeatAgo: time.Second, dispatchable: true, storeToken: true, spriteStatus: http.StatusOK},
		{name: "terminal or non-dispatchable state", heartbeatAgo: time.Minute, storeToken: true, spriteStatus: http.StatusOK},
		{name: "project without a Sprites token", heartbeatAgo: time.Minute, dispatchable: true, spriteStatus: http.StatusOK},
		{name: "host is not a Sprite in this organization", heartbeatAgo: time.Minute, dispatchable: true, storeToken: true, spriteStatus: http.StatusNotFound, wantWakeCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var calls []*http.Request
			client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
				mu.Lock()
				calls = append(calls, request.Clone(request.Context()))
				mu.Unlock()
				return spritesTestResponse(`{"type":"complete"}`, tt.spriteStatus), nil
			})}
			f, scope, runners := newSpriteWakeFixture(t, client, tt.storeToken, tt.heartbeatAgo, "customer-host")
			if tt.organizationScope {
				spriteFixtureExec(t, f, "UPDATE runner_identities SET scope='organization' WHERE organization_id=$1 AND runner_id=$2", scope.Organization, runners[0].binding.RunnerID)
				spriteFixtureExec(t, f, "DELETE FROM token_grants WHERE organization_id=$1 AND token_id=(SELECT token_id FROM runner_identities WHERE organization_id=$1 AND runner_id=$2)", scope.Organization, runners[0].binding.RunnerID)
			}
			if tt.organizationToken {
				token := spritesSecretSentinel
				if tt.wrongOrganizationToken && tt.storeToken {
					token = "detent-test/other/token/value"
				}
				storeOrganizationSpritesSecret(t, f, token)
				if tt.wrongOrganizationToken && !tt.storeToken {
					spriteFixtureExec(t, f, "DELETE FROM organization_secrets WHERE organization_id=$1", f.project.OrganizationID)
					response := performHubAPIRequest(t, f.service, http.MethodPost, "/api/v2/organizations", testHubAdminToken, map[string]any{"name": "Other Sprite organization"})
					requireNativeStatus(t, response, http.StatusCreated)
					var organization nativeOrganization
					decodeHubResponse(t, response, &organization)
					foreign := newNativeFixture(t, f.service, organization.ID, "other")
					storeOrganizationSpritesSecret(t, foreign, token)
				}
			}
			state := ""
			for _, candidate := range f.project.States {
				if (candidate.Dispatchable && !candidate.Terminal) == tt.dispatchable {
					state = candidate.Name
					break
				}
			}
			if state == "" {
				t.Fatalf("fixture project has no state with dispatchable=%t", tt.dispatchable)
			}
			beforeWake := f.service.config.Clock()
			woken, err := f.service.projectSpriteOps().WakeSpriteRunners(t.Context(), scope, state)
			if err != nil {
				t.Fatal(err)
			}

			afterWake := f.service.config.Clock()
			wakeTimeInRange := func(value *string) bool {
				at, err := hubapi.ParseTimeValue(spriteFactValue(value))
				return err == nil && !at.Before(beforeWake) && !at.After(afterWake)
			}
			if tt.wantWakeCalls > 0 {
				facts, err := f.service.readSpriteMachineFacts(t.Context(), scope.Organization, runners[0].binding.MachineID)
				if err != nil || spriteFactValue(facts.Name) != "customer-host" {
					t.Fatalf("wake lost Sprite identity: %+v, %v", facts, err)
				}
				if tt.wantWoken > 0 && (!wakeTimeInRange(facts.WokenAt) || spriteFactValue(facts.WakeFailedAt) != "") {
					t.Fatalf("successful wake facts=%+v", facts)
				}
				if tt.wantWoken == 0 && !wakeTimeInRange(facts.WakeFailedAt) {
					t.Fatalf("failed wake facts=%+v", facts)
				}
			}
			if woken != tt.wantWoken {
				t.Fatalf("woken = %d, want %d", woken, tt.wantWoken)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(calls) != tt.wantWakeCalls {
				t.Fatalf("wake calls = %d, want %d", len(calls), tt.wantWakeCalls)
			}
			for _, call := range calls {
				if call.Method != http.MethodPost || call.URL.String() != "https://api.sprites.dev/v1/sprites/customer-host/services/detent-runner/start?duration=30s" {
					t.Fatalf("wake request = %s %s", call.Method, call.URL)
				}
				if call.Header.Get("Authorization") != "Bearer "+spritesSecretSentinel {
					t.Fatal("wake request did not carry the project's Sprites token")
				}
			}
		})
	}
}

func testSpriteWakeSecret(t *testing.T) {
	t.Parallel()
	const other = "detent-test/other/token/value"
	for _, tt := range []struct {
		name, projectToken, organizationToken string
		member                                bool
		memberProject                         bool
		provider                              string
		want                                  string
	}{
		{name: "manual Sprite uses the target project token", projectToken: spritesSecretSentinel, organizationToken: other, want: spritesSecretSentinel},
		{name: "manual Sprite inherits the organization token", organizationToken: spritesSecretSentinel, want: spritesSecretSentinel},
		{name: "pool member keeps its organization token over a project override", projectToken: other, organizationToken: spritesSecretSentinel, member: true, provider: "detent-test", want: spritesSecretSentinel},
		{name: "pool member keeps its project token", projectToken: spritesSecretSentinel, organizationToken: other, member: true, memberProject: true, provider: "detent-test", want: spritesSecretSentinel},
		{name: "pool member from another Fly organization stays asleep", organizationToken: spritesSecretSentinel, member: true, provider: "elsewhere"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f, scope, runners := newSpriteWakeFixture(t, http.DefaultClient, false, time.Minute, "customer-host")
			if tt.projectToken != "" {
				storeSpriteWakeSecret(t, f, tt.projectToken)
			}
			if tt.organizationToken != "" {
				storeOrganizationSpritesSecret(t, f, tt.organizationToken)
			}
			if tt.member {
				tokenProject := ""
				if tt.memberProject {
					tokenProject = string(f.project.ID)
				}
				setPlacementFixture(t, f, policy.Placement{Mode: "blended"}, 0)
				createSpriteMemberFixture(t, f, runnerstore.SpriteMembership{TokenProjectID: tracker.ProjectID(tokenProject), Name: "customer-host", ProviderOrganization: tt.provider, EnrollmentID: runners[0].enrollment.ID, State: "enrolled"})
			}
			secretScope, envelope, err := f.service.spriteWakeSecret(t.Context(), nil, scope, "customer-host")
			if tt.want == "" {
				if !errors.Is(err, corestore.ErrNotFound) {
					t.Fatalf("err = %v, want no usable token", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			token, err := f.service.config.SecretKeys.Open(envelope, secretAAD(string(secretScope.Organization), string(secretScope.Project), flySpritesToken))
			if err != nil {
				t.Fatal(err)
			}
			if string(token) != tt.want {
				t.Fatal("wake used the wrong Sprites token")
			}
		})
	}
}

func newSpriteWakeFixture(t *testing.T, client *http.Client, storeToken bool, heartbeatAgo time.Duration, names ...string) (nativeFixture, hubscope.NativeScope, []runnerFixture) {
	t.Helper()
	f := newDefaultNativeFixture(t, Config{SecretKeys: secretTestKeys(t, "1", "1"), SpritesHTTPClient: client})
	startSpriteWakeWorkers(t, f.service)
	scope := placementFixtureScope(t, f)
	runners := enrollSpriteWakeRunners(t, f, heartbeatAgo, names...)
	if storeToken {
		storeSpriteWakeSecret(t, f, spritesSecretSentinel)
	}
	return f, scope, runners
}

func startSpriteWakeWorkers(t *testing.T, s *Service) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s.workerCancel = cancel
	s.configureSpriteLifecycle(ctx)
	t.Cleanup(s.stopSpriteRunners)
}

func enrollSpriteWakeRunners(t *testing.T, f nativeFixture, heartbeatAgo time.Duration, names ...string) []runnerFixture {
	t.Helper()
	var runners []runnerFixture
	for _, name := range names {
		runner := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
		runner.redemption.Hostname = name
		runner.redemption.SpriteName = name
		runner.enroll(t)
		placementFixtureHeartbeat(t, f, runner.binding.RunnerID, f.service.config.Clock().Add(-heartbeatAgo))
		runners = append(runners, runner)
	}
	return runners
}

func storeSpriteWakeSecret(t *testing.T, f nativeFixture, token string) {
	t.Helper()
	storeSpritesSecretFixture(t, f, f.project.ID, token)
}

func storeSpritesSecretFixture(t *testing.T, f nativeFixture, project tracker.ProjectID, token string) {
	t.Helper()
	organization := f.project.OrganizationID
	envelope, err := f.service.config.SecretKeys.Seal([]byte(token), secretAAD(string(organization), string(project), flySpritesToken))
	if err != nil {
		t.Fatal(err)
	}
	now := f.service.config.Clock()
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		return w.StoreAccessSecret(t.Context(), accessstore.Secret{OrganizationID: organization, ProjectID: project, Kind: flySpritesToken, OrganizationSlug: "detent-test", Envelope: envelope, UpdatedAt: now}, accessstore.SecretAudit{OrganizationID: organization, ProjectID: project, Kind: flySpritesToken, Actor: "fixture", Event: "set", KeyVersion: envelope.Version, RecordedAt: now})
	})
}

func waitSpriteWake(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-testenv.WaitContext(t, t.Context()).Done():
		t.Fatal("Sprite wake work did not reach the fixture checkpoint")
	}
}

func spriteWakeDone(t *testing.T, s *Service, scope hubscope.NativeScope) <-chan struct{} {
	t.Helper()
	s.spriteWakeMu.Lock()
	defer s.spriteWakeMu.Unlock()
	done := s.spriteWakes[spriteWakeKey{organization: scope.Organization}]
	if done == nil {
		t.Fatal("no active Sprite wake pass")
	}
	return done.done
}

func testWakeSpriteRunnersFreshAuthority(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		change string
		want   int
	}{
		{name: "multiple runners and duplicate hostnames", want: 3},
		{name: "removed project grant", change: "grant", want: 2},
		{name: "revoked runner token", change: "token", want: 2},
		{name: "inactive runner", change: "runner", want: 2},
		{name: "fresh heartbeat", change: "heartbeat", want: 2},
		{name: "removed secret", change: "secret", want: 1},
		{name: "replaced secret", change: "rotation", want: 3},
		{name: "workflow no longer dispatchable", change: "workflow", want: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			started, release := make(chan struct{}), make(chan struct{})
			var requests []*http.Request
			client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
				requests = append(requests, request.Clone(request.Context()))
				if len(requests) == 1 {
					close(started)
					select {
					case <-release:
					case <-request.Context().Done():
						return nil, request.Context().Err()
					}
				}
				return spritesTestResponse("", http.StatusOK), nil
			})}
			f, scope, runners := newSpriteWakeFixture(t, client, true, time.Minute, "a-runner", "b-runner", "c-runner", "c-runner")
			type outcome struct {
				woken int
				err   error
			}
			result := make(chan outcome, 1)
			go func() {
				woken, err := f.service.projectSpriteOps().WakeSpriteRunners(t.Context(), scope, "Todo")
				result <- outcome{woken, err}
			}()
			waitSpriteWake(t, started)
			id := runners[1].binding.RunnerID
			organization := f.project.OrganizationID
			var query string
			var args []any
			switch test.change {
			case "grant":
				query, args = "DELETE FROM token_grants WHERE organization_id=$1 AND token_id=(SELECT token_id FROM runner_identities WHERE organization_id=$1 AND runner_id=$2)", []any{organization, id}
			case "token":
				query, args = "UPDATE api_tokens SET revoked_at=$3 WHERE organization_id=$1 AND id=(SELECT token_id FROM runner_identities WHERE organization_id=$1 AND runner_id=$2)", []any{organization, id, f.service.config.Clock()}
			case "runner":
				query, args = "UPDATE runner_identities SET state='disabled' WHERE organization_id=$1 AND runner_id=$2", []any{organization, id}
			case "heartbeat":
				query, args = "UPDATE runner_identities SET last_heartbeat_at=$3 WHERE organization_id=$1 AND runner_id=$2", []any{organization, id, f.service.config.Clock()}
			case "secret":
				query, args = "DELETE FROM project_secrets WHERE organization_id=$1 AND project_id=$2", []any{organization, f.project.ID}
			case "rotation":
				storeSpriteWakeSecret(t, f, spritesSecretSentinel+"-rotated")
			case "workflow":
				for i := range f.project.States {
					f.project.States[i].Dispatchable = false
				}
				setChangeFixtureStates(t, f, f.project.States)
			}
			if query != "" {
				spriteFixtureExec(t, f, query, args...)
			}
			close(release)
			select {
			case got := <-result:
				if got.err != nil || got.woken != test.want || len(requests) != test.want {
					t.Fatalf("woken=%d requests=%d error=%v; want %d", got.woken, len(requests), got.err, test.want)
				}
			case <-testenv.WaitContext(t, t.Context()).Done():
				t.Fatal("fresh authority wake did not complete")
			}
			for i, request := range requests {
				wantToken := spritesSecretSentinel
				if i > 0 && test.change == "rotation" {
					wantToken += "-rotated"
				}
				if request.Header.Get("Authorization") != "Bearer "+wantToken {
					t.Fatal("wake did not use the current project secret")
				}
			}
			var audits int
			if err := nativeAttemptTestDatabase(t, f).QueryRowContext(t.Context(), "SELECT count(*) FROM project_secret_audit WHERE organization_id=$1 AND project_id=$2 AND event='use'", f.project.OrganizationID, f.project.ID).Scan(&audits); err != nil || audits != test.want {
				t.Fatalf("secret use audits=%d error=%v, want %d", audits, err, test.want)
			}
		})
	}
}

func testWakeSpriteRunnersCancellation(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"context", "shutdown", "close"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			started, stopped := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			var wakeCtx context.Context
			client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
				calls.Add(1)
				wakeCtx = request.Context()
				close(started)
				<-request.Context().Done()
				close(stopped)
				return nil, request.Context().Err()
			})}
			f, scope, _ := newSpriteWakeFixture(t, client, true, time.Minute, "a-runner", "b-runner")
			if mode == "context" {
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, err := f.service.projectSpriteOps().WakeSpriteRunners(ctx, scope, "Todo")
					if !errors.Is(err, context.Canceled) {
						t.Errorf("wake cancellation error=%v", err)
					}
				}()
				waitSpriteWake(t, started)
				cancel()
				waitSpriteWake(t, done)
			} else {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				request := newHubAPIRequest(t, http.MethodPost, f.base+"/work-items", f.token, tracker.CreateIssue{
					Mutation: tracker.Mutation{IdempotencyKey: "wake-before-stop"}, Title: "Wake before stop",
					Body: strings.Repeat("Full issue content. ", 80) + issueContractTestSections, State: "Todo",
				})
				response := httptest.NewRecorder()
				f.service.Handler().ServeHTTP(response, request.WithContext(ctx))
				requireNativeStatus(t, response, http.StatusOK)
				waitSpriteWake(t, started)
				done := spriteWakeDone(t, f.service, scope)
				cancel()
				if err := wakeCtx.Err(); err != nil {
					t.Fatalf("request cancellation stopped scheduled Sprite wake: %v", err)
				}
				if mode == "shutdown" {
					if err := f.service.Shutdown(t.Context()); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := f.service.Close(); err != nil {
						t.Fatal(err)
					}
				}
				waitSpriteWake(t, done)
				f.service.wakeSpriteRunnersAfter(t.Context(), scope, json.RawMessage(`{"state":"Todo"}`))
				f.service.spriteWakeMu.Lock()
				active := len(f.service.spriteWakes)
				f.service.spriteWakeMu.Unlock()
				if active != 0 {
					t.Fatalf("stop retained %d active passes", active)
				}
			}
			waitSpriteWake(t, stopped)
			if calls.Load() != 1 {
				t.Fatalf("cancellation calls=%d, want 1", calls.Load())
			}
		})
	}
}

type spriteEligibilityRepository struct {
	tenantstore.Repository
	read func(context.Context, func(tenantstore.Reader) error) error
}

func (r spriteEligibilityRepository) ReadTenant(ctx context.Context, _ tracker.OrganizationID, _ corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.read(ctx, read)
}

type dispatchableSpriteProject struct{ tenantstore.Reader }

func (dispatchableSpriteProject) ProjectRecord(context.Context, tracker.ProjectID) (projectstore.Record, error) {
	return projectstore.Record{States: []tracker.NativeState{{Name: "Todo", Dispatchable: true}}}, nil
}

func testSpriteWakeEligibilityUsesCallerContext(t *testing.T) {
	for _, pendingRead := range []string{"project", "monthly budget"} {
		t.Run(pendingRead, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := make(chan context.Context, 1)
				release, done := make(chan struct{}), make(chan struct{})
				block := spriteEligibilityRepository{read: func(ctx context.Context, _ func(tenantstore.Reader) error) error {
					started <- ctx
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-release:
						return errors.New("test released pending eligibility read")
					}
				}}
				project := spriteEligibilityRepository{read: func(_ context.Context, read func(tenantstore.Reader) error) error {
					return read(dispatchableSpriteProject{})
				}}
				if pendingRead == "project" {
					project = block
				}
				s := &Service{config: Config{SecretKeys: secretTestKeys(t, "1", "1"), Clock: time.Now, Logger: discardLogger(), AccessRepository: project},
					database: &database{billingRepository: block}, spriteWakes: make(map[spriteWakeKey]*spriteLifecyclePass)}
				startSpriteWakeWorkers(t, s)
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				scope := hubscope.NativeScope{Organization: "org_example", Project: "prj_example"}
				go func() {
					defer close(done)
					s.wakeSpriteRunnersAfter(ctx, scope, json.RawMessage(`{"state":"Todo"}`))
				}()
				defer func() {
					close(release)
					<-done
				}()
				synctest.Wait()
				var readCtx context.Context
				select {
				case readCtx = <-started:
				default:
					t.Fatal("Sprite wake did not reach eligibility read")
				}
				wantDeadline, _ := ctx.Deadline()
				if deadline, ok := readCtx.Deadline(); !ok || !deadline.Equal(wantDeadline) {
					t.Errorf("eligibility deadline = %v, present = %t, want caller's one-minute deadline", deadline, ok)
				}
				cancel()
				synctest.Wait()
				select {
				case <-done:
					if !errors.Is(readCtx.Err(), context.Canceled) {
						t.Errorf("eligibility read context error = %v, want canceled", readCtx.Err())
					}
				default:
					t.Error("Sprite wake still waiting on eligibility after caller cancellation")
				}
			})
		})
	}
}

func testWakeSpriteRunnersProjectIsolation(t *testing.T) {
	t.Parallel()
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var mu sync.Mutex
	var requests []*http.Request
	client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
		mu.Lock()
		requests = append(requests, request.Clone(request.Context()))
		mu.Unlock()
		started <- struct{}{}
		select {
		case <-release:
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
		return spritesTestResponse("", http.StatusOK), nil
	})}
	first, firstScope, _ := newSpriteWakeFixture(t, client, true, time.Minute, "first-runner")
	second := newNativeFixture(t, first.service, first.project.OrganizationID, "second")
	secondScope := hubscope.NativeScope{Organization: second.project.OrganizationID, Project: second.project.ID, Credential: hubapi.APICredential{ID: "test"}}
	enrollSpriteWakeRunners(t, second, time.Minute, "second-runner")
	storeSpriteWakeSecret(t, second, spritesSecretSentinel+"-second")
	plain := newNativeFixture(t, first.service, first.project.OrganizationID, "non-sprite")
	enrollSpriteWakeRunners(t, plain, time.Minute, "plain-runner")
	first.create(t, "first-wake")
	second.create(t, "second-wake")
	waitSpriteWake(t, started)
	firstDone := spriteWakeDone(t, first.service, firstScope)
	secondDone := spriteWakeDone(t, first.service, secondScope)
	if firstDone != secondDone {
		t.Fatal("projects in one organization must share a lifecycle pass")
	}
	for i := range 8 {
		first.create(t, fmt.Sprintf("first-%d", i))
		second.create(t, fmt.Sprintf("second-%d", i))
		plain.create(t, fmt.Sprintf("plain-%d", i))
	}
	close(release)
	waitSpriteWake(t, firstDone)
	waitSpriteWake(t, started)
	waitSpriteWake(t, secondDone)
	first.service.spriteWakeWork.Wait()
	if len(requests) != 2 {
		t.Fatalf("isolated project calls=%d, want 2", len(requests))
	}
	for _, request := range requests {
		wantToken := spritesSecretSentinel
		switch request.URL.Path {
		case "/v1/sprites/first-runner/services/detent-runner/start":
		case "/v1/sprites/second-runner/services/detent-runner/start":
			wantToken += "-second"
		default:
			t.Fatalf("wake escaped project grants: %s", request.URL.Path)
		}
		if request.Header.Get("Authorization") != "Bearer "+wantToken {
			t.Fatal("wake used another project's secret")
		}
	}
}

func storeOrganizationSpritesSecret(t *testing.T, f nativeFixture, token string) {
	t.Helper()
	storeSpritesSecretFixture(t, f, "", token)
}

func testWakeManagedSpriteMembers(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		ready, drain bool
		want         int
	}{
		{name: "verified sleeping member wakes for its project", ready: true, want: 1},
		{name: "member awaiting logins stays asleep", ready: false},
		{name: "draining member stays asleep", ready: true, drain: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			client := &http.Client{Transport: spritesTestTransport(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return spritesTestResponse(`{"type":"complete"}`, http.StatusOK), nil
			})}
			f, scope, _ := newSpriteWakeFixture(t, client, true, 0)
			keys := f.service.config.SecretKeys
			f.service.config.SecretKeys = nil
			approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
			sprite := placementFixtureRunner(t, f, "managed-sprite", "sprite", true, 1, "gpt-6.1-sol")
			f.create(t, "managed work")
			setPlacementFixture(t, f, policy.Placement{Mode: "blended"}, 2)
			setSpriteAllocationFixture(t, f, 1, 0)
			createSpriteMemberFixture(t, f, runnerstore.SpriteMembership{AllocationProjectID: f.project.ID, TokenProjectID: f.project.ID, Name: sprite.redemption.Hostname, ProviderOrganization: "detent-test", EnrollmentID: sprite.enrollment.ID, State: "enrolled"})
			if test.ready {
				setSpriteMemberChecks(t, f, spriteMemberReady)
			}
			if test.drain {
				spriteFixtureExec(t, f, `UPDATE runner_sprite_memberships SET state='deleting' WHERE organization_id=$1 AND name=$2`, scope.Organization, sprite.redemption.Hostname)
				spriteFixtureExec(t, f, `UPDATE runner_identities SET state='draining' WHERE organization_id=$1 AND runner_id=$2`, scope.Organization, sprite.binding.RunnerID)
			}
			placementFixtureHeartbeat(t, f, sprite.binding.RunnerID, f.service.config.Clock().Add(-time.Minute))
			f.service.config.SecretKeys = keys
			woken, err := f.service.projectSpriteOps().WakeOrganizationSpriteRunners(t.Context(), hubscope.NativeScope{Organization: scope.Organization})
			if err != nil || woken != test.want || int(calls.Load()) != test.want {
				t.Fatalf("woken=%d calls=%d err=%v, want %d", woken, calls.Load(), err, test.want)
			}
		})
	}
}

func placementFixtureScope(t *testing.T, f nativeFixture) hubscope.NativeScope {
	t.Helper()
	credential, status, err := f.service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(testHubAdminToken), "", "")
	if err != nil || status != http.StatusOK {
		t.Fatalf("placement administration status%d: %v", status, err)
	}
	return hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: credential}
}

func placementFixtureWrite(t *testing.T, f nativeFixture, write func(tenantstore.Writer) error) {
	t.Helper()
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, write); err != nil {
		t.Fatal(err)
	}
}

func setPlacementFixture(t *testing.T, f nativeFixture, placement policy.Placement, ceiling int) hubscope.NativeScope {
	t.Helper()
	scope := placementFixtureScope(t, f)
	found := false
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		_, err := r.(postgres.SpriteReader).SpritePool(t.Context())
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		found = err == nil
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var bootstrap attachment.ArchiveReference
	if !found {
		ref, err := prepareChangeContent(f.service.ContentContext(t.Context()), string(scope.Organization), []byte("true"))
		if err != nil {
			t.Fatal(err)
		}
		bootstrap = ref
	}
	bootstrapKey := bootstrap.Key
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		owner := w.(postgres.SpriteWriter)
		row, err := owner.SpritePool(t.Context())
		created := errors.Is(err, corestore.ErrNotFound)
		if created {
			if bootstrapKey == "" {
				return corestore.ErrRevisionConflict
			}
			row = postgres.SpritePool{OrganizationID: scope.Organization, IdleSeconds: 300, IsolationTier: isolation.NativeTrusted, ConfiguredBy: scope.Credential.ID, BootstrapObjectKey: new(bootstrapKey)}
		} else if err != nil {
			return err
		}
		expected := row.Revision
		row.MaxRunners, row.PlacementMode, row.TodoThreshold, row.OverflowSlots, row.MaxSpriteSlots = int32(ceiling), placement.Mode, int32(placement.TodoThreshold), int32(placement.OverflowSlots), int32(placement.MaxSpriteSlots)
		if created {
			if err := w.LockArchiveAccounting(t.Context()); err != nil {
				return err
			}
		}
		if _, err := owner.PutSpritePool(t.Context(), row, expected); err != nil {
			return err
		}
		if !created {
			return nil
		}
		object, err := w.ArchiveObjectByReference(t.Context(), bootstrap)
		if err != nil {
			return err
		}
		return w.AddArchiveOwner(t.Context(), artifactstore.ArchiveOwner{OrganizationID: scope.Organization, ArchiveID: object.ID, Kind: "sprite-pool", ID: string(scope.Organization), CreatedAt: f.service.config.Clock()})
	})
	return scope
}

func placementFixtureHeartbeat(t *testing.T, f nativeFixture, runner string, at time.Time) {
	t.Helper()
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		row, err := w.RunnerIdentity(t.Context(), runner)
		if err != nil {
			return err
		}
		row.LastHeartbeatAt = at
		return w.UpdateRunnerIdentity(t.Context(), row)
	})
}

func placementFixtureRunner(t *testing.T, f nativeFixture, name, account string, sprite bool, capacity int, models ...string) runnerFixture {
	t.Helper()
	return placementFixtureRunnerWithScope(t, f, name, account, sprite, capacity, "projects", models...)
}

func placementFixtureRunnerWithScope(t *testing.T, f nativeFixture, name, account string, sprite bool, capacity int, scope string, models ...string) runnerFixture {
	t.Helper()
	r := prepareRunnerForScope(t, f, scope, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	r.redemption.Hostname, r.redemption.Capacity = name, capacity
	if sprite {
		r.redemption.SpriteName = name
	}
	r.enroll(t)
	report := capacityReport(f.service.config.Clock())
	report.Models, report.MaxConcurrent, report.SharedAccountAlias = models, capacity, account
	publishCapacity(t, f, r, report)
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		return w.UpdateRunnerCapacityConfig(t.Context(), r.binding.RunnerID, runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: capacity, ClientLimit: capacity, RuntimeLimit: capacity, Manageable: true, ObservedAt: f.service.config.Clock()})
	})
	return r
}

func spriteFixtureExec(t *testing.T, f nativeFixture, query string, args ...any) {
	t.Helper()
	if _, err := nativeAttemptTestDatabase(t, f).ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func createSpriteMemberFixture(t *testing.T, f nativeFixture, member runnerstore.SpriteMembership) {
	t.Helper()
	now := f.service.config.Clock()
	member.OrganizationID, member.IdleSince, member.CreatedAt = f.project.OrganizationID, now, now
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		return w.CreateRunnerSpriteMembership(t.Context(), member)
	})
}

func setSpriteAllocationFixture(t *testing.T, f nativeFixture, desired int, revision tracker.Revision) projectSpriteAllocation {
	t.Helper()
	scope := hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID}
	var result projectSpriteAllocation
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		owner := w.(postgres.SpriteWriter)
		if _, err := owner.SpritePool(t.Context()); err != nil {
			return err
		}
		credential, err := w.CredentialByHash(t.Context(), apikey.HashToken(testHubAdminToken))
		if err != nil {
			return err
		}
		if err := w.LockWorkItemProject(t.Context(), scope.Project); err != nil {
			return err
		}
		current, row, err := projectSpriteAllocationRecord(t.Context(), w, scope)
		if err != nil {
			return err
		}
		if current.Revision != revision {
			return hubapi.NativeConflict(current.Revision)
		}
		row.OrganizationID, row.ProjectID, row.DesiredCount, row.ConfiguredBy = scope.Organization, scope.Project, int32(desired), credential.ID
		if row.RequestedAt.IsZero() || desired >= current.AllocatedCount {
			row.RequestedAt = f.service.config.Clock()
		}
		if _, err := owner.PutSpriteAllocation(t.Context(), row, int64(revision)); err != nil {
			return err
		}
		result, _, err = projectSpriteAllocationRecord(t.Context(), w, scope)
		return err
	})
	return result
}

func readSpriteAllocationFixture(t *testing.T, f nativeFixture, scope hubscope.NativeScope) (projectSpriteAllocation, error) {
	t.Helper()
	var result projectSpriteAllocation
	err := f.service.AccessRead(t.Context(), scope.Organization, func(r tenantstore.Reader) error {
		var err error
		result, _, err = projectSpriteAllocationRecord(t.Context(), r, scope)
		return err
	})
	return result, err
}

func readSpritePoolFixture(t *testing.T, service *Service, organization tracker.OrganizationID) postgres.SpritePool {
	t.Helper()
	var pool postgres.SpritePool
	if err := service.AccessRead(t.Context(), organization, func(r tenantstore.Reader) error {
		var err error
		pool, err = r.(postgres.SpriteReader).SpritePool(t.Context())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return pool
}

func setSpriteRunnerChecksFixture(t *testing.T, f nativeFixture, runner string, project tracker.ProjectID, checks runnerauth.LocalChecks) {
	t.Helper()
	checks.ObservedAt = f.service.config.Clock()
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		return w.ReplaceRunnerLocalChecks(t.Context(), runner, project, checks)
	})
}

func setSpriteMemberChecks(t *testing.T, f nativeFixture, checks runnerauth.LocalChecks) {
	t.Helper()
	checks.ObservedAt = f.service.config.Clock()
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		members, err := w.(postgres.SpriteReader).SpritePoolMembers(t.Context())
		if err != nil {
			return err
		}
		for _, member := range members {
			if member.AllocationProjectID != string(f.project.ID) || member.RunnerID == "" {
				continue
			}
			if err := w.ReplaceRunnerLocalChecks(t.Context(), member.RunnerID, f.project.ID, checks); err != nil {
				return err
			}
		}
		return nil
	})
}

var spriteMemberReady = runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", ProviderKinds: []string{"codex"}}

func (s *Service) readSpriteMachineFacts(ctx context.Context, organization tracker.OrganizationID, machine tracker.MachineID) (machineSpriteFacts, error) {
	return s.projectSpriteOps().ReadSpriteMachineFacts(ctx, organization, machine)
}

func (s *Service) spriteWakeSecret(ctx context.Context, q hubapi.NativeQueryer, scope hubscope.NativeScope, name string) (hubscope.NativeScope, hubsecrets.Envelope, error) {
	return s.projectSpriteOps().SpriteWakeSecret(ctx, q, scope, name)
}

func (s *Service) readSpritePoolSnapshot(ctx context.Context, scope hubscope.NativeScope, members bool, authorize func(tenantstore.Reader) error) (spritePoolView, postgres.SpritePool, error) {
	return s.projectSpriteOps().ReadSpritePoolSnapshot(ctx, scope, members, authorize)
}

func testWakeSpriteRunnersForRemoteChecks(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var wakePaths []string
	var deleteCalls int
	client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
		mu.Lock()
		switch request.Method {
		case http.MethodDelete:
			deleteCalls++
		case http.MethodPost:
			wakePaths = append(wakePaths, request.URL.Path)
		}
		mu.Unlock()
		return spritesTestResponse(`{"type":"complete"}`, http.StatusOK), nil
	})}

	f, scope, _ := newSpriteWakeFixture(t, client, true, time.Minute, "sprite-alpha", "sprite-beta")
	submitter := placementFixtureRunner(t, f, "local-submitter", "acct", false, 4, "gpt-5.4")

	submit := func(key, requiredOS string) {
		t.Helper()
		resp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs", submitter.redemption.Credential, map[string]any{
			"idempotency_key": key,
			"work_item_id":    "wi-remote-check",
			"head_sha":        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"git_ref":         "refs/detent/checks/wi-remote-check/" + key,
			"command":         "make pr-gate",
			"required_os":     requiredOS,
		})
		requireNativeStatus(t, resp, http.StatusOK)
	}

	// A darwin-only check job must not wake Linux Sprites.
	submit("key-darwin", "darwin")
	f.service.spriteWakeWork.Wait()

	mu.Lock()
	if len(wakePaths) != 0 {
		mu.Unlock()
		t.Fatalf("darwin-only check job unexpectedly woke Linux Sprites: %v", wakePaths)
	}
	mu.Unlock()

	submit("key-1", "")
	f.service.spriteWakeWork.Wait()

	mu.Lock()
	gotPaths := append([]string(nil), wakePaths...)
	gotDeletes := deleteCalls
	mu.Unlock()

	if gotDeletes != 0 {
		t.Fatalf("unexpected Sprite DELETE calls = %d, want 0", gotDeletes)
	}
	if len(gotPaths) != 1 || gotPaths[0] != "/v1/sprites/sprite-alpha/services/detent-runner/start" {
		t.Fatalf("wake paths after 1 queued job = %v, want single wake for sprite-alpha", gotPaths)
	}

	// A second wake pass while sprite-alpha is pending and only 1 job is queued wakes 0 more Sprites.
	woken, err := f.service.projectSpriteOps().WakeSpriteRunnersForRemoteChecks(t.Context(), scope)
	if err != nil {
		t.Fatalf("second WakeSpriteRunnersForRemoteChecks error = %v", err)
	}
	if woken != 0 {
		t.Fatalf("second WakeSpriteRunnersForRemoteChecks woken = %d, want 0", woken)
	}

	// Submitting a second queued job wakes the second sleeping Sprite (sprite-beta).
	submit("key-2", "linux")
	f.service.spriteWakeWork.Wait()

	mu.Lock()
	gotPaths = append([]string(nil), wakePaths...)
	gotDeletes = deleteCalls
	mu.Unlock()

	if gotDeletes != 0 {
		t.Fatalf("unexpected Sprite DELETE calls = %d, want 0", gotDeletes)
	}
	if len(gotPaths) != 2 || gotPaths[1] != "/v1/sprites/sprite-beta/services/detent-runner/start" {
		t.Fatalf("wake paths after 2 queued jobs = %v, want sprite-alpha then sprite-beta", gotPaths)
	}
}

func testWakeSpriteRunnersForRemoteChecksIgnoresBusyAwakeSprite(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var wakePaths []string
	client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodPost {
			mu.Lock()
			wakePaths = append(wakePaths, request.URL.Path)
			mu.Unlock()
		}
		return spritesTestResponse(`{"type":"complete"}`, http.StatusOK), nil
	})}

	f, scope, runners := newSpriteWakeFixture(t, client, true, time.Minute, "sprite-alpha", "sprite-beta")
	submitter := placementFixtureRunner(t, f, "local-submitter", "acct", false, 4, "gpt-5.4")

	now := f.service.config.Clock()
	placementFixtureHeartbeat(t, f, runners[0].binding.RunnerID, now)
	createResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items", f.token, tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: "busy-sprite-lease-1"},
		Title:    "Busy sprite lease",
		Body:     strings.Repeat("Full issue content. ", 80) + issueContractTestSections,
		State:    "Done",
	})
	requireNativeStatus(t, createResp, http.StatusOK)
	var created tracker.NativeIssue
	decodeHubResponse(t, createResp, &created)
	if created.WorkItemID == "" {
		t.Fatal("expected non-empty work_item_id")
	}
	spriteFixtureExec(t, f, `UPDATE runner_identities SET capacity_limit=1 WHERE organization_id=$1 AND runner_id=$2`, scope.Organization, runners[0].binding.RunnerID)
	spriteFixtureExec(t, f, `INSERT INTO leases(organization_id,project_id,runner_id,lease_id,issue_id,machine_id,session_id,work_item_revision,acquired_at,renewed_at,expires_at)
		SELECT organization_id,project_id,$3,'lease_busy_alpha',id,$4,'session_busy_alpha',revision,$5,$5,$6 FROM issues WHERE organization_id=$1 AND native_id=$2`,
		scope.Organization, created.WorkItemID, runners[0].binding.RunnerID, runners[0].binding.MachineID, now, now.Add(time.Hour))
	spriteFixtureExec(t, f, `INSERT INTO runner_lease_assignments(organization_id,lease_id,runner_id,assigned_at) VALUES($1,'lease_busy_alpha',$2,$3)`,
		scope.Organization, runners[0].binding.RunnerID, now)

	resp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs", submitter.redemption.Credential, map[string]any{
		"idempotency_key": "key-busy-alpha",
		"work_item_id":    "wi-remote-check-busy",
		"head_sha":        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"git_ref":         "refs/detent/checks/wi-remote-check-busy/key-1",
		"command":         "make pr-gate",
		"required_os":     "linux",
	})
	requireNativeStatus(t, resp, http.StatusOK)
	f.service.spriteWakeWork.Wait()

	mu.Lock()
	gotPaths := append([]string(nil), wakePaths...)
	mu.Unlock()

	if len(gotPaths) != 1 || gotPaths[0] != "/v1/sprites/sprite-beta/services/detent-runner/start" {
		t.Fatalf("wake paths with busy awake sprite-alpha = %v, want wake for sprite-beta", gotPaths)
	}
}

func testWakeSpriteRunnersForRemoteChecksTargetsCheckWorkers(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                   string
		spriteNames            []string
		firstAwake             bool
		firstTags              []string
		secondTags             []string
		zeroCapacity           bool
		secondPreviouslyServed bool
		replayRunningPaused    bool
		wantPaths              []string
	}{
		{
			name:        "awake agent sprite does not suppress sleeping check-worker",
			spriteNames: []string{"sprite-agent", "sprite-check"},
			firstAwake:  true,
			secondTags:  []string{"check-worker"},
			wantPaths:   []string{"/v1/sprites/sprite-check/services/detent-runner/start"},
		},
		{
			name:        "sleeping agent sprite sorting earlier is skipped in favor of check-worker",
			spriteNames: []string{"sprite-agent", "sprite-check"},
			secondTags:  []string{"check-worker"},
			wantPaths:   []string{"/v1/sprites/sprite-check/services/detent-runner/start"},
		},
		{
			name:         "awake zero-capacity check-worker suppresses second sleeping check-worker",
			spriteNames:  []string{"sprite-check-a", "sprite-check-b"},
			firstAwake:   true,
			firstTags:    []string{"check-worker"},
			secondTags:   []string{"check-worker"},
			zeroCapacity: true,
			wantPaths:    nil,
		},
		{
			name:                   "previously serving untagged check-worker wakes despite awake agent sprite",
			spriteNames:            []string{"sprite-agent", "sprite-check"},
			firstAwake:             true,
			secondPreviouslyServed: true,
			wantPaths:              []string{"/v1/sprites/sprite-check/services/detent-runner/start"},
		},
		{
			name:                "idempotent replay of running job wakes paused claiming sprite",
			spriteNames:         []string{"sprite-check"},
			firstAwake:          true,
			firstTags:           []string{"check-worker"},
			replayRunningPaused: true,
			wantPaths:           []string{"/v1/sprites/sprite-check/services/detent-runner/start"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var wakePaths []string
			client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
				if request.Method == http.MethodPost {
					mu.Lock()
					wakePaths = append(wakePaths, request.URL.Path)
					mu.Unlock()
				}
				return spritesTestResponse(`{"type":"complete"}`, http.StatusOK), nil
			})}

			f, scope, runners := newSpriteWakeFixture(t, client, true, time.Minute, tt.spriteNames...)
			submitter := placementFixtureRunner(t, f, "local-submitter", "acct", false, 4, "gpt-5.4")

			var clockMu sync.Mutex
			now := f.service.config.Clock()
			f.service.config.Clock = func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return now
			}

			if len(tt.firstTags) > 0 {
				spriteFixtureExec(t, f, `UPDATE runner_identities SET tags=$3 WHERE organization_id=$1 AND runner_id=$2`, scope.Organization, runners[0].binding.RunnerID, tt.firstTags)
			}
			if len(tt.secondTags) > 0 && len(runners) > 1 {
				spriteFixtureExec(t, f, `UPDATE runner_identities SET tags=$3 WHERE organization_id=$1 AND runner_id=$2`, scope.Organization, runners[1].binding.RunnerID, tt.secondTags)
			}
			if tt.zeroCapacity {
				for _, runner := range runners {
					spriteFixtureExec(t, f, `UPDATE runner_identities SET capacity_limit=0 WHERE organization_id=$1 AND runner_id=$2`, scope.Organization, runner.binding.RunnerID)
				}
			}
			if tt.firstAwake {
				placementFixtureHeartbeat(t, f, runners[0].binding.RunnerID, now)
			}
			if tt.secondPreviouslyServed && len(runners) > 1 {
				spriteFixtureExec(t, f, `INSERT INTO remote_check_jobs (organization_id, project_id, job_id, idempotency_key, head_sha, command, status, claimed_by_runner_id, failure_attribution, attempt, max_attempts, created_at, updated_at) VALUES ($1, $2, 'chk_prev', 'idem_prev', 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'make pr-gate', 'completed', $3, '', 1, 2, $4, $4)`, scope.Organization, scope.Project, runners[1].binding.RunnerID, now.Add(-time.Hour))
			}

			payload := map[string]any{
				"idempotency_key": "key-check-target",
				"work_item_id":    "wi-remote-check-target",
				"head_sha":        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				"git_ref":         "refs/detent/checks/wi-remote-check-target/key-1",
				"command":         "make pr-gate",
				"required_os":     "linux",
			}
			resp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs", submitter.redemption.Credential, payload)
			requireNativeStatus(t, resp, http.StatusOK)
			f.service.spriteWakeWork.Wait()

			if tt.replayRunningPaused {
				claimResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs/claim", runners[0].redemption.Credential, tracker.RemoteCheckJobClaimRequest{
					RunnerID:            runners[0].binding.RunnerID,
					RunnerOS:            "linux",
					RunnerArch:          "amd64",
					LeaseDurationSecond: 300,
				})
				requireNativeStatus(t, claimResp, http.StatusOK)
				clockMu.Lock()
				now = now.Add(30 * time.Second)
				clockMu.Unlock()
				replayResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs", submitter.redemption.Credential, payload)
				requireNativeStatus(t, replayResp, http.StatusOK)
				f.service.spriteWakeWork.Wait()
			}

			mu.Lock()
			gotPaths := append([]string(nil), wakePaths...)
			mu.Unlock()

			if !slices.Equal(gotPaths, tt.wantPaths) {
				t.Fatalf("wake paths = %v, want %v", gotPaths, tt.wantPaths)
			}
		})
	}
}

func testSpritePoolSnapshotRetainsCheckWorkerForRemoteCheckDemand(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		jobState string
		wantIdle int
	}{
		{name: "queued remote check job retains check-worker out of idle", jobState: "queued", wantIdle: 0},
		{name: "running remote check job retains check-worker out of idle", jobState: "running", wantIdle: 0},
		{name: "no pending or running remote check jobs allows check-worker to be idle", jobState: "none", wantIdle: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := &http.Client{Transport: spritesTestTransport(func(*http.Request) (*http.Response, error) {
				return spritesTestResponse(`{"type":"complete"}`, http.StatusOK), nil
			})}
			f, scope, runners := newSpriteWakeFixture(t, client, true, time.Second, "sprite-check")
			submitter := placementFixtureRunner(t, f, "local-submitter", "acct", false, 4, "gpt-5.4")

			now := f.service.config.Clock()
			staleIdle := now.Add(-time.Hour)
			spriteFixtureExec(t, f, `UPDATE runner_identities SET tags=$3 WHERE organization_id=$1 AND runner_id=$2`, scope.Organization, runners[0].binding.RunnerID, []string{"check-worker"})
			setPlacementFixture(t, f, policy.Placement{Mode: "blended"}, 2)
			createSpriteMemberFixture(t, f, runnerstore.SpriteMembership{
				Name:                 runners[0].redemption.Hostname,
				ProviderOrganization: "detent-test",
				EnrollmentID:         runners[0].enrollment.ID,
				State:                "enrolled",
			})
			spriteFixtureExec(t, f, `UPDATE runner_sprite_memberships SET idle_since=$3 WHERE organization_id=$1 AND name=$2`, scope.Organization, runners[0].redemption.Hostname, staleIdle)

			if tt.jobState == "queued" || tt.jobState == "running" {
				submitResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs", submitter.redemption.Credential, map[string]any{
					"idempotency_key": "key-demand-" + tt.jobState,
					"work_item_id":    "wi-demand",
					"head_sha":        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"git_ref":         "refs/detent/checks/wi-demand/" + tt.jobState,
					"command":         "make pr-gate",
					"required_os":     "linux",
				})
				requireNativeStatus(t, submitResp, http.StatusOK)
				f.service.spriteWakeWork.Wait()
				if tt.jobState == "running" {
					claimResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs/claim", runners[0].redemption.Credential, tracker.RemoteCheckJobClaimRequest{
						RunnerID:            runners[0].binding.RunnerID,
						RunnerOS:            "linux",
						RunnerArch:          "amd64",
						LeaseDurationSecond: 300,
					})
					requireNativeStatus(t, claimResp, http.StatusOK)
				}
			}

			ops := f.service.projectSpriteOps()
			view, err := ops.ReadSpritePoolController(t.Context(), hubscope.NativeScope{Organization: scope.Organization})
			if err != nil {
				t.Fatalf("ReadSpritePoolController: %v", err)
			}
			input, idle, err := ops.SpritePoolSnapshot(t.Context(), hubscope.NativeScope{Organization: scope.Organization}, view)
			if err != nil {
				t.Fatalf("SpritePoolSnapshot: %v", err)
			}
			if len(idle) != tt.wantIdle || input.Idle != tt.wantIdle {
				t.Fatalf("idle = %d (input.Idle=%d), want %d", len(idle), input.Idle, tt.wantIdle)
			}
		})
	}
}

func testGetRemoteCheckJobKeepsPausedSpriteAwakeWhileRunning(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var wakePaths []string
	client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
		if request.Method == http.MethodPost {
			mu.Lock()
			wakePaths = append(wakePaths, request.URL.Path)
			mu.Unlock()
		}
		return spritesTestResponse(`{"type":"complete"}`, http.StatusOK), nil
	})}

	f, _, runners := newSpriteWakeFixture(t, client, true, time.Minute, "sprite-alpha")
	submitter := placementFixtureRunner(t, f, "local-submitter", "acct", false, 4, "gpt-5.4")

	var clockMu sync.Mutex
	now := f.service.config.Clock()
	f.service.config.Clock = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	placementFixtureHeartbeat(t, f, runners[0].binding.RunnerID, now)

	submitResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs", submitter.redemption.Credential, map[string]any{
		"idempotency_key": "key-keepalive-1",
		"work_item_id":    "wi-remote-check-keepalive",
		"head_sha":        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"git_ref":         "refs/detent/checks/wi-remote-check-keepalive/key-1",
		"command":         "make pr-gate",
		"required_os":     "linux",
	})
	requireNativeStatus(t, submitResp, http.StatusOK)
	var job tracker.RemoteCheckJob
	decodeHubResponse(t, submitResp, &job)
	f.service.spriteWakeWork.Wait()

	claimResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs/claim", runners[0].redemption.Credential, tracker.RemoteCheckJobClaimRequest{
		RunnerID:            runners[0].binding.RunnerID,
		RunnerOS:            "linux",
		RunnerArch:          "amd64",
		LeaseDurationSecond: 300,
	})
	requireNativeStatus(t, claimResp, http.StatusOK)
	var claimedJob tracker.RemoteCheckJob
	decodeHubResponse(t, claimResp, &claimedJob)
	if claimedJob.Status != tracker.RemoteCheckJobStatusRunning || claimedJob.ClaimedByRunnerID != runners[0].binding.RunnerID {
		t.Fatalf("unexpected claimed job = %+v", claimedJob)
	}

	poll := func() {
		t.Helper()
		resp := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/check-jobs/"+job.JobID, submitter.redemption.Credential, nil)
		requireNativeStatus(t, resp, http.StatusOK)
		f.service.spriteWakeWork.Wait()
	}
	wakes := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), wakePaths...)
	}

	poll()
	if got := wakes(); len(got) != 0 {
		t.Fatalf("awake claiming sprite unexpectedly woken: %v", got)
	}

	advanceClock(30 * time.Second)
	poll()
	if got := wakes(); len(got) != 1 || got[0] != "/v1/sprites/sprite-alpha/services/detent-runner/start" {
		t.Fatalf("paused running sprite wake paths = %v, want single wake for sprite-alpha", got)
	}

	advanceClock(20 * time.Second)
	poll()
	if got := wakes(); len(got) != 1 {
		t.Fatalf("cooldown violated within 45s: %v", got)
	}

	advanceClock(30 * time.Second)
	poll()
	if got := wakes(); len(got) != 2 || got[1] != "/v1/sprites/sprite-alpha/services/detent-runner/start" {
		t.Fatalf("expected second keepalive wake after 45s cooldown, got %v", got)
	}
}

func TestCompleteRemoteCheckJobRecordsSpriteCost(t *testing.T) {
	t.Parallel()
	client := &http.Client{Transport: spritesTestTransport(func(*http.Request) (*http.Response, error) {
		return spritesTestResponse(`{"type":"complete"}`, http.StatusOK), nil
	})}
	f, scope, _ := newSpriteWakeFixture(t, client, true, time.Second)
	spriteWorker := placementFixtureRunner(t, f, "sprite-cost-worker", "acct", true, 1, "gpt-5.4")
	localWorker := placementFixtureRunner(t, f, "local-cost-worker", "acct", false, 4, "gpt-5.4")

	submit := func(key string) tracker.RemoteCheckJob {
		t.Helper()
		resp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs", localWorker.redemption.Credential, map[string]any{
			"idempotency_key": key,
			"work_item_id":    "wi-cost",
			"head_sha":        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"git_ref":         "refs/detent/checks/wi-cost/" + key,
			"command":         "make pr-gate",
		})
		requireNativeStatus(t, resp, http.StatusOK)
		var job tracker.RemoteCheckJob
		decodeHubResponse(t, resp, &job)
		return job
	}

	// Complete a job on the Fly Sprite worker -> must record sprite_infrastructure cost.
	_ = submit("cost-sprite-1")
	claimResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs/claim", spriteWorker.redemption.Credential, map[string]any{
		"runner_os":   "linux",
		"runner_arch": "amd64",
	})
	requireNativeStatus(t, claimResp, http.StatusOK)
	var claimed tracker.RemoteCheckJob
	decodeHubResponse(t, claimResp, &claimed)

	// Ensure finished_at > started_at by advancing started_at 30 minutes into the past.
	spriteFixtureExec(t, f, "UPDATE remote_check_jobs SET started_at = now() - interval '30 minutes' WHERE organization_id=$1 AND project_id=$2 AND job_id=$3", scope.Organization, scope.Project, claimed.JobID)

	completeResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs/"+claimed.JobID+"/complete", spriteWorker.redemption.Credential, map[string]any{
		"lease_token": claimed.LeaseToken,
		"exit_code":   0,
		"runner_os":   "linux",
		"runner_arch": "amd64",
	})
	requireNativeStatus(t, completeResp, http.StatusOK)

	var spriteMicros int64
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		now := f.service.config.Clock().UTC()
		month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		totals, err := r.BillingMonthlySpend(t.Context(), scope.Project, month)
		if err != nil {
			return err
		}
		spriteMicros = totals.SpriteMicros
		return nil
	}); err != nil {
		t.Fatalf("read BillingMonthlyTotals: %v", err)
	}
	if spriteMicros <= 0 {
		t.Fatalf("SpriteMicros = %d, want > 0 after Sprite check job completion", spriteMicros)
	}

	// Complete a second job on a non-Sprite local runner -> SpriteMicros must not change.
	_ = submit("cost-local-1")
	localClaimResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs/claim", localWorker.redemption.Credential, map[string]any{
		"runner_os":   "linux",
		"runner_arch": "amd64",
	})
	requireNativeStatus(t, localClaimResp, http.StatusOK)
	var localClaimed tracker.RemoteCheckJob
	decodeHubResponse(t, localClaimResp, &localClaimed)
	spriteFixtureExec(t, f, "UPDATE remote_check_jobs SET started_at = now() - interval '30 minutes' WHERE organization_id=$1 AND project_id=$2 AND job_id=$3", scope.Organization, scope.Project, localClaimed.JobID)
	localCompleteResp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/check-jobs/"+localClaimed.JobID+"/complete", localWorker.redemption.Credential, map[string]any{
		"lease_token": localClaimed.LeaseToken,
		"exit_code":   0,
		"runner_os":   "linux",
		"runner_arch": "amd64",
	})
	requireNativeStatus(t, localCompleteResp, http.StatusOK)

	var afterLocalMicros int64
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		now := f.service.config.Clock().UTC()
		month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		totals, err := r.BillingMonthlySpend(t.Context(), scope.Project, month)
		if err != nil {
			return err
		}
		afterLocalMicros = totals.SpriteMicros
		return nil
	}); err != nil {
		t.Fatalf("read BillingMonthlyTotals after local job: %v", err)
	}
	if afterLocalMicros != spriteMicros {
		t.Fatalf("SpriteMicros changed after local non-Sprite job: got %d, want %d", afterLocalMicros, spriteMicros)
	}
}

func TestWakeSpriteRunnersSpritesV2ColdFallback(t *testing.T) {
	t.Parallel()
	t.Run("wakes cold Sprites 2 VM via exec then starts service", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var endpoints []string
		wokenVM := false
		client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
			mu.Lock()
			endpoints = append(endpoints, request.URL.Path+"?"+request.URL.RawQuery)
			isAwake := wokenVM
			if request.URL.Path == "/v1/sprites/sprite-v2/exec" {
				wokenVM = true
			}
			mu.Unlock()
			if request.URL.Path == "/v1/sprites/sprite-v2/exec" {
				return spritesTestResponse("", http.StatusOK), nil
			}
			if !isAwake {
				return spritesTestResponse(`{"error":{"code":"sprite_not_running","message":"Sprite not running."},"type":"error"}`+"\n", http.StatusOK), nil
			}
			return spritesTestResponse(`{"action":"start","name":"detent-runner","type":"service"}`+"\n", http.StatusOK), nil
		})}
		f, scope, _ := newSpriteWakeFixture(t, client, true, time.Minute, "sprite-v2")
		woken, err := f.service.projectSpriteOps().WakeSpriteRunners(t.Context(), scope, "Todo")
		if err != nil {
			t.Fatalf("WakeSpriteRunners error = %v", err)
		}
		if woken != 1 {
			t.Fatalf("woken = %d, want 1", woken)
		}
		mu.Lock()
		got := append([]string(nil), endpoints...)
		mu.Unlock()
		want := []string{
			"/v1/sprites/sprite-v2/services/detent-runner/start?duration=30s",
			"/v1/sprites/sprite-v2/exec?cmd=true",
			"/v1/sprites/sprite-v2/services/detent-runner/start?duration=30s",
		}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
			t.Fatalf("wake endpoints = %v, want %v", got, want)
		}
	})

	t.Run("non-not-running NDJSON error marks wake failed without calling exec", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var endpoints []string
		client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
			mu.Lock()
			endpoints = append(endpoints, request.URL.Path)
			mu.Unlock()
			return spritesTestResponse(`{"error":{"code":"service_not_found","message":"missing"},"type":"error"}`+"\n", http.StatusOK), nil
		})}
		f, scope, _ := newSpriteWakeFixture(t, client, true, time.Minute, "sprite-v2-err")
		woken, err := f.service.projectSpriteOps().WakeSpriteRunners(t.Context(), scope, "Todo")
		if err != nil {
			t.Fatalf("WakeSpriteRunners error = %v", err)
		}
		if woken != 0 {
			t.Fatalf("woken = %d, want 0", woken)
		}
		mu.Lock()
		got := append([]string(nil), endpoints...)
		mu.Unlock()
		if len(got) != 1 || got[0] != "/v1/sprites/sprite-v2-err/services/detent-runner/start" {
			t.Fatalf("endpoints = %v, want single start attempt", got)
		}
	})
}

func TestMarkUrgentRunnerUpdateWakesSleepingSprites(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name          string
		spriteNames   []string
		tagsByIndex   map[int][]string
		awakeIndex    int
		deletingIndex int
		dropPool      bool
		blockWake     bool
		replaySameKey bool
		wantWakePaths []string
	}{
		{
			name:          "wakes sleeping regular and check-worker pool sprites",
			spriteNames:   []string{"sprite-worker", "sprite-checker"},
			tagsByIndex:   map[int][]string{1: {"check-worker"}},
			awakeIndex:    -1,
			deletingIndex: -1,
			replaySameKey: true,
			wantWakePaths: []string{
				"/v1/sprites/sprite-checker/services/detent-runner/start",
				"/v1/sprites/sprite-worker/services/detent-runner/start",
			},
		},
		{
			name:          "skips awake sprite and deleting member",
			spriteNames:   []string{"sprite-awake", "sprite-sleeping", "sprite-deleting"},
			awakeIndex:    0,
			deletingIndex: 2,
			wantWakePaths: []string{
				"/v1/sprites/sprite-sleeping/services/detent-runner/start",
			},
		},
		{
			name:          "no sprite pool configured succeeds without waking",
			spriteNames:   []string{"sprite-unpooled"},
			awakeIndex:    -1,
			deletingIndex: -1,
			dropPool:      true,
		},
		{
			name:          "non-blocking while sprite wake is in flight",
			spriteNames:   []string{"sprite-slow"},
			awakeIndex:    -1,
			deletingIndex: -1,
			blockWake:     true,
			wantWakePaths: []string{
				"/v1/sprites/sprite-slow/services/detent-runner/start",
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var wakePaths []string
			wakeStarted := make(chan struct{})
			wakeRelease := make(chan struct{})
			var startedOnce sync.Once
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(wakeRelease) }) }
			t.Cleanup(release)

			client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
				if tt.blockWake {
					startedOnce.Do(func() { close(wakeStarted) })
					select {
					case <-wakeRelease:
					case <-request.Context().Done():
						return nil, request.Context().Err()
					}
				}
				if request.Method == http.MethodPost {
					mu.Lock()
					wakePaths = append(wakePaths, request.URL.Path)
					mu.Unlock()
				}
				return spritesTestResponse(`{"type":"complete"}`, http.StatusOK), nil
			})}

			f, scope, runners := newSpriteWakeFixture(t, client, true, time.Minute, tt.spriteNames...)
			now := f.service.config.Clock()
			if !tt.dropPool {
				setPlacementFixture(t, f, policy.Placement{Mode: "blended"}, max(len(runners), 1))
				for _, runner := range runners {
					createSpriteMemberFixture(t, f, runnerstore.SpriteMembership{
						AllocationProjectID:  f.project.ID,
						TokenProjectID:       f.project.ID,
						Name:                 runner.redemption.Hostname,
						ProviderOrganization: "detent-test",
						EnrollmentID:         runner.enrollment.ID,
						State:                "enrolled",
					})
				}
			}
			for idx, tags := range tt.tagsByIndex {
				spriteFixtureExec(t, f, `UPDATE runner_identities SET tags=$3 WHERE organization_id=$1 AND runner_id=$2`, scope.Organization, runners[idx].binding.RunnerID, tags)
			}
			if tt.awakeIndex >= 0 {
				placementFixtureHeartbeat(t, f, runners[tt.awakeIndex].binding.RunnerID, now)
			}
			if tt.deletingIndex >= 0 {
				spriteFixtureExec(t, f, `UPDATE runner_sprite_memberships SET state='deleting' WHERE organization_id=$1 AND name=$2`, scope.Organization, runners[tt.deletingIndex].redemption.Hostname)
			}

			path := "/api/v2/organizations/" + string(scope.Organization) + "/runner-update/urgent"
			req := urgentRunnerUpdateChange{ExpectedRevision: 0, Version: "0.175.0", Confirm: true, IdempotencyKey: "urgent-wake-test"}
			response := performHubAPIRequest(t, f.service, http.MethodPut, path, testHubAdminToken, req)
			requireNativeStatus(t, response, http.StatusAccepted)

			if tt.blockWake {
				select {
				case <-wakeStarted:
				case <-t.Context().Done():
					t.Fatal("timed out waiting for async sprite wake to start")
				}
				release()
			}
			f.service.spriteWakeWork.Wait()

			if tt.replaySameKey {
				replay := performHubAPIRequest(t, f.service, http.MethodPut, path, testHubAdminToken, req)
				requireNativeStatus(t, replay, http.StatusAccepted)
				f.service.spriteWakeWork.Wait()
			}

			mu.Lock()
			gotPaths := append([]string(nil), wakePaths...)
			mu.Unlock()
			if !slices.Equal(gotPaths, tt.wantWakePaths) {
				t.Fatalf("wake paths = %v, want %v", gotPaths, tt.wantWakePaths)
			}
		})
	}
}
