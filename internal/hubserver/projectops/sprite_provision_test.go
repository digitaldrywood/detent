package projectops

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

var (
	_ tenantstore.SnapshotRepository = (*fakeSpriteSnapshotRepo)(nil)
	_ postgres.SpriteReader          = (*fakeSpriteSnapshotReader)(nil)
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type fakeSpriteSnapshotRepo struct {
	tenantstore.Repository
	reader *fakeSpriteSnapshotReader
}

func (r *fakeSpriteSnapshotRepo) ReadTenantSnapshot(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(r.reader)
}

type fakeSpriteSnapshotReader struct {
	tenantstore.Reader
	postgres.SpriteReader
	secret accessstore.Secret
	member postgres.SpriteMember
}

func (r *fakeSpriteSnapshotReader) SpritePoolAuthority(context.Context, time.Time) (string, error) {
	return "key_test", nil
}

func (r *fakeSpriteSnapshotReader) SpriteMember(_ context.Context, name string) (postgres.SpriteMember, error) {
	if name != r.member.Name {
		return postgres.SpriteMember{}, corestore.ErrNotFound
	}
	return r.member, nil
}

func (r *fakeSpriteSnapshotReader) AccessSecret(context.Context, tracker.ProjectID, string) (accessstore.Secret, error) {
	return r.secret, nil
}

type fakeSpriteDeps struct {
	SpriteSecrets
	SpriteBudget
	SpritePlacement
	SpriteRuntime
	accessRead    func(context.Context, tracker.OrganizationID, func(tenantstore.Reader) error) error
	generateToken func() (string, error)
}

func (f fakeSpriteDeps) AccessRead(ctx context.Context, org tracker.OrganizationID, fn func(tenantstore.Reader) error) error {
	return f.accessRead(ctx, org, fn)
}

func (fakeSpriteDeps) AuditSecretUse(context.Context, hubscope.NativeScope, int) error { return nil }
func (fakeSpriteDeps) MonthlySpriteAllowed(context.Context, hubscope.NativeScope, time.Time) (bool, error) {
	return true, nil
}
func (fakeSpriteDeps) ReadBillingMonthlyBudgetInput(context.Context, billingstore.Reader, hubscope.NativeScope, time.Time) (billingstore.MonthlyBudgetInput, error) {
	return billingstore.MonthlyBudgetInput{}, nil
}
func (fakeSpriteDeps) ReadOrganizationPlacementSnapshot(context.Context, hubscope.NativeScope, time.Time) (hubrecords.PlacementSnapshot, error) {
	return hubrecords.PlacementSnapshot{}, nil
}
func (fakeSpriteDeps) ReadPlacementRunners(context.Context, tenantstore.Reader, hubscope.NativeScope, time.Time) ([]hubrecords.PlacementRunner, error) {
	return nil, nil
}
func (fakeSpriteDeps) ApplyRunnerTenantUsage(context.Context, billingstore.Writer, time.Time, string, bool, bool) error {
	return nil
}
func (f fakeSpriteDeps) GenerateToken() (string, error) {
	return f.generateToken()
}

func newTestSpriteProvisionService(t *testing.T, memberName string, rt roundTripFunc) (*SpriteService, hubscope.NativeScope) {
	t.Helper()
	keys, err := hubsecrets.FromEnvironment(func(name string) string {
		switch name {
		case "DETENT_HUB_SECRET_KEYS":
			return `{"1":"` + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32)) + `"}`
		case "DETENT_HUB_SECRET_KEY_VERSION":
			return "1"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	orgID := tracker.OrganizationID("org_test")
	envelope, err := keys.Seal([]byte("org-sprites-token"), accessstore.SecretAAD(orgID, "", flySpritesToken))
	if err != nil {
		t.Fatal(err)
	}
	reader := &fakeSpriteSnapshotReader{
		secret: accessstore.Secret{
			OrganizationID:   orgID,
			Kind:             flySpritesToken,
			OrganizationSlug: "example-org",
			Envelope:         envelope,
		},
		member: postgres.SpriteMember{
			Name:                 memberName,
			State:                "provisioning",
			ProviderOrganization: "example-org",
		},
	}
	fakeDeps := fakeSpriteDeps{}
	svc := &SpriteService{deps: SpriteDeps{
		Repository:        &fakeSpriteSnapshotRepo{reader: reader},
		SecretKeys:        keys,
		SpritesHTTPClient: &http.Client{Transport: rt},
		Clock:             func() time.Time { return time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC) },
		Budget:            fakeDeps,
		Secrets:           fakeDeps,
	}}
	return svc, hubscope.NativeScope{Organization: orgID}
}

func TestLatestSpriteCheckpointID(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		payload string
		want    string
		wantErr bool
	}{
		{
			name:    "picks newest create_time regardless of order",
			payload: `[{"id":"v1","comment":"base template","create_time":"2026-12-01T10:00:00Z"},{"id":"v3","comment":"base template","create_time":"2026-12-03T10:00:00Z"},{"id":"v2","comment":"base template","create_time":"2026-12-02T10:00:00Z"}]`,
			want:    "v3",
		},
		{
			name:    "rejects empty list",
			payload: `[]`,
			wantErr: true,
		},
		{
			name:    "rejects entries without id",
			payload: `[{"id":"","create_time":"2026-12-03T10:00:00Z"}]`,
			wantErr: true,
		},
		{
			name:    "rejects invalid json",
			payload: `{bad`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := latestSpriteCheckpointID([]byte(tc.payload))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("latestSpriteCheckpointID() = %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("latestSpriteCheckpointID() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("latestSpriteCheckpointID() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseSpriteForkStream(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		stream  string
		wantErr error
	}{
		{
			name:   "fork event with sprite_name",
			stream: "{\"type\":\"info\",\"data\":\"forking\"}\n{\"type\":\"fork\",\"sprite_name\":\"runner-a\"}\n",
		},
		{
			name:   "fork event with nested sprite.name",
			stream: "{\"type\":\"fork\",\"sprite\":{\"name\":\"runner-a\"}}\n",
		},
		{
			name:    "error event fails even on HTTP 200",
			stream:  "{\"type\":\"error\",\"error\":{\"code\":\"internal_error\",\"message\":\"disk copy failed\"}}\n",
			wantErr: sprites.ErrValidation,
		},
		{
			name:    "name taken error event returns ErrNameTaken",
			stream:  "{\"type\":\"error\",\"error\":{\"code\":\"already_exists\",\"message\":\"Sprite name already exists\"}}\n",
			wantErr: sprites.ErrNameTaken,
		},
		{
			name:    "missing fork event fails",
			stream:  "{\"type\":\"info\",\"data\":\"working\"}\n",
			wantErr: sprites.ErrValidation,
		},
		{
			name:    "mismatched sprite name fails",
			stream:  "{\"type\":\"fork\",\"sprite_name\":\"other-runner\"}\n",
			wantErr: sprites.ErrValidation,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := parseSpriteForkStream([]byte(tc.stream), "runner-a")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("parseSpriteForkStream() err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseSpriteForkStream() unexpected err = %v", err)
			}
		})
	}
}

func TestCreateOrForkPoolSpriteContract(t *testing.T) {
	t.Parallel()

	t.Run("explicit checkpoint forks via Sprites 2 endpoint", func(t *testing.T) {
		t.Parallel()
		var calls []string
		svc, scope := newTestSpriteProvisionService(t, "pool-fork-1", func(req *http.Request) (*http.Response, error) {
			calls = append(calls, req.Method+" "+req.URL.String())
			if req.Header.Get("Authorization") != "Bearer org-sprites-token" {
				t.Errorf("Authorization = %q", req.Header.Get("Authorization"))
			}
			if req.Header.Get("Sprites-Api-Beta") != spritesAPIBetaVersion {
				t.Errorf("Sprites-Api-Beta = %q, want %q", req.Header.Get("Sprites-Api-Beta"), spritesAPIBetaVersion)
			}
			if req.Method == http.MethodGet {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`[{"id":"v7","comment":"golden template","create_time":"2026-12-04T00:00:00Z"}]`)),
				}, nil
			}
			var payload struct {
				ID            string `json:"id"`
				NewSpriteName string `json:"new_sprite_name"`
			}
			dec := json.NewDecoder(req.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&payload); err != nil {
				t.Errorf("decode fork request: %v", err)
			}
			if payload.ID != "v7" || payload.NewSpriteName != "pool-fork-1" {
				t.Errorf("fork payload = %+v", payload)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/x-ndjson"}},
				Body:       io.NopCloser(strings.NewReader(`{"type":"fork","sprite_name":"pool-fork-1"}` + "\n")),
			}, nil
		})
		err := svc.createOrForkPoolSprite(t.Context(), scope, "pool-fork-1", sprites.PoolSettings{
			TemplateSprite:     "golden-template",
			SourceCheckpointID: "v7",
		})
		if err != nil {
			t.Fatalf("createOrForkPoolSprite() error = %v", err)
		}
		wantCalls := []string{
			"GET https://api.sprites.dev/v1/sprites/golden-template/checkpoints",
			"POST https://api.sprites.dev/v1/sprites/golden-template/fork",
		}
		if strings.Join(calls, ",") != strings.Join(wantCalls, ",") {
			t.Fatalf("calls = %v, want %v", calls, wantCalls)
		}
	})

	t.Run("omitted checkpoint resolves latest checkpoint before forking", func(t *testing.T) {
		t.Parallel()
		var calls []string
		svc, scope := newTestSpriteProvisionService(t, "pool-fork-2", func(req *http.Request) (*http.Response, error) {
			calls = append(calls, req.Method+" "+req.URL.String())
			if req.Header.Get("Sprites-Api-Beta") != spritesAPIBetaVersion {
				t.Errorf("Sprites-Api-Beta = %q, want %q", req.Header.Get("Sprites-Api-Beta"), spritesAPIBetaVersion)
			}
			if req.Method == http.MethodGet {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`[{"id":"v1","comment":"base template","create_time":"2026-12-01T00:00:00Z"},{"id":"v2","comment":"base template","create_time":"2026-12-04T00:00:00Z"}]`)),
				}, nil
			}
			var payload struct {
				ID            string `json:"id"`
				NewSpriteName string `json:"new_sprite_name"`
			}
			dec := json.NewDecoder(req.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&payload); err != nil {
				t.Errorf("decode fork request: %v", err)
			}
			if payload.ID != "v2" || payload.NewSpriteName != "pool-fork-2" {
				t.Errorf("fork payload = %+v, want id=v2 new_sprite_name=pool-fork-2", payload)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/x-ndjson"}},
				Body:       io.NopCloser(strings.NewReader(`{"type":"fork","sprite_name":"pool-fork-2"}` + "\n")),
			}, nil
		})
		err := svc.createOrForkPoolSprite(t.Context(), scope, "pool-fork-2", sprites.PoolSettings{
			TemplateSprite: "golden-template",
		})
		if err != nil {
			t.Fatalf("createOrForkPoolSprite() error = %v", err)
		}
		wantCalls := []string{
			"GET https://api.sprites.dev/v1/sprites/golden-template/checkpoints",
			"POST https://api.sprites.dev/v1/sprites/golden-template/fork",
		}
		if strings.Join(calls, ",") != strings.Join(wantCalls, ",") {
			t.Fatalf("calls = %v, want %v", calls, wantCalls)
		}
	})

	t.Run("non-name-collision 409 does not trigger ErrNameTaken retry", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "ephemeral_disk", body: `{"code":"ephemeral_disk","message":"Cannot fork a Sprite with an ephemeral disk"}`},
			{name: "other_conflict", body: `{"code":"checkpoint_busy","message":"Checkpoint is not ready to fork"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				called := false
				svc, scope := newTestSpriteProvisionService(t, "pool-fork-3", func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodGet {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`[{"id":"v1","comment":"base template","create_time":"2026-12-01T00:00:00Z"}]`)),
						}, nil
					}
					called = true
					return &http.Response{
						StatusCode: http.StatusConflict,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})
				err := svc.createOrForkPoolSprite(t.Context(), scope, "pool-fork-3", sprites.PoolSettings{
					TemplateSprite:     "golden-template",
					SourceCheckpointID: "v1",
				})
				if !called {
					t.Fatal("expected provider fork endpoint to be called")
				}
				if err == nil || errors.Is(err, sprites.ErrNameTaken) {
					t.Fatalf("%s err = %v, want non-nil error other than ErrNameTaken", tc.name, err)
				}
			})
		}
	})

	t.Run("already_exists 409 returns ErrNameTaken", func(t *testing.T) {
		t.Parallel()
		svc, scope := newTestSpriteProvisionService(t, "pool-fork-dup", func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`[{"id":"v1","comment":"base template","create_time":"2026-12-01T00:00:00Z"}]`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusConflict,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"code":"already_exists","message":"Sprite name already exists"}`)),
			}, nil
		})
		err := svc.createOrForkPoolSprite(t.Context(), scope, "pool-fork-dup", sprites.PoolSettings{
			TemplateSprite:     "golden-template",
			SourceCheckpointID: "v1",
		})
		if !errors.Is(err, sprites.ErrNameTaken) {
			t.Fatalf("already_exists err = %v, want ErrNameTaken", err)
		}
	})

	t.Run("from-scratch path preserves POST /v1/sprites without beta header", func(t *testing.T) {
		t.Parallel()
		var calls []string
		svc, scope := newTestSpriteProvisionService(t, "pool-fresh-1", func(req *http.Request) (*http.Response, error) {
			calls = append(calls, req.Method+" "+req.URL.String())
			if req.Header.Get("Sprites-Api-Beta") != "" {
				t.Errorf("unexpected Sprites-Api-Beta header on from-scratch create: %q", req.Header.Get("Sprites-Api-Beta"))
			}
			var payload struct {
				Name string `json:"name"`
			}
			dec := json.NewDecoder(req.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&payload); err != nil {
				t.Errorf("decode create request: %v", err)
			}
			if payload.Name != "pool-fresh-1" {
				t.Errorf("create payload = %+v", payload)
			}
			return &http.Response{
				StatusCode: http.StatusCreated,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"name":"pool-fresh-1"}`)),
			}, nil
		})
		if err := svc.createOrForkPoolSprite(t.Context(), scope, "pool-fresh-1", sprites.PoolSettings{}); err != nil {
			t.Fatalf("createOrForkPoolSprite() error = %v", err)
		}
		if len(calls) != 1 || calls[0] != "POST https://api.sprites.dev/v1/sprites" {
			t.Fatalf("calls = %v", calls)
		}
	})
}

type fakeSpriteProvisionStore struct {
	tenantstore.Repository
	tenantstore.Writer
	postgres.SpriteWriter

	mu          sync.Mutex
	pool        postgres.SpritePool
	secret      accessstore.Secret
	members     map[string]postgres.SpriteMember
	enrollments map[string]runnerstore.Enrollment
	runners     map[string]runnerstore.Identity
	credentials map[string]accessstore.Credential
	machines    map[string]leasestore.Machine
}

func (s *fakeSpriteProvisionStore) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(s)
}

func (s *fakeSpriteProvisionStore) ReadTenantSnapshot(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(s)
}

func (s *fakeSpriteProvisionStore) WriteTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Writer) error) error {
	return fn(s)
}

func (s *fakeSpriteProvisionStore) LockAccessOrganization(context.Context) error { return nil }

func (s *fakeSpriteProvisionStore) SpritePoolAuthority(context.Context, time.Time) (string, error) {
	return "key_test", nil
}

func (s *fakeSpriteProvisionStore) SpritePool(context.Context) (postgres.SpritePool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pool, nil
}

func (s *fakeSpriteProvisionStore) SpriteAllocations(context.Context, tracker.ProjectID, int) ([]postgres.SpriteAllocation, error) {
	return nil, nil
}

func (s *fakeSpriteProvisionStore) SpriteMembers(_ context.Context, after string, _ int) ([]postgres.SpriteMember, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if after != "" {
		return nil, nil
	}
	out := make([]postgres.SpriteMember, 0, len(s.members))
	for _, member := range s.members {
		out = append(out, member)
	}
	return out, nil
}

func (s *fakeSpriteProvisionStore) SpriteMember(_ context.Context, name string) (postgres.SpriteMember, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	member, ok := s.members[name]
	if !ok {
		return postgres.SpriteMember{}, corestore.ErrNotFound
	}
	return member, nil
}

func (s *fakeSpriteProvisionStore) AccessSecret(context.Context, tracker.ProjectID, string) (accessstore.Secret, error) {
	return s.secret, nil
}

func (s *fakeSpriteProvisionStore) CreateRunnerEnrollment(_ context.Context, enrollment runnerstore.Enrollment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enrollments[enrollment.ID] = enrollment
	return nil
}

func (s *fakeSpriteProvisionStore) CreateRunnerSpriteMembership(_ context.Context, m runnerstore.SpriteMembership) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.members[m.Name]; exists {
		return corestore.ErrUniqueViolation
	}
	s.members[m.Name] = postgres.SpriteMember{
		OrganizationID:       m.OrganizationID,
		Name:                 m.Name,
		ProviderOrganization: m.ProviderOrganization,
		TokenProjectID:       string(m.TokenProjectID),
		EnrollmentID:         m.EnrollmentID,
		State:                m.State,
		BootstrapLog:         m.BootstrapLog,
		IdleSince:            m.IdleSince,
		CreatedAt:            m.CreatedAt,
		AllocationProjectID:  string(m.AllocationProjectID),
		AllocationRevision:   m.AllocationRevision,
	}
	return nil
}

func (s *fakeSpriteProvisionStore) RunnerSpriteMembershipByEnrollment(_ context.Context, enrollmentID string) (runnerstore.SpriteMembership, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, member := range s.members {
		if member.EnrollmentID == enrollmentID {
			return spriteMembershipRecord(member), nil
		}
	}
	return runnerstore.SpriteMembership{}, corestore.ErrNotFound
}

func (s *fakeSpriteProvisionStore) UpdateRunnerSpriteMembership(_ context.Context, m runnerstore.SpriteMembership) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.members[m.Name] = spriteMemberFromMembership(m)
	return nil
}

func (s *fakeSpriteProvisionStore) RunnerEnrollment(_ context.Context, id string) (runnerstore.Enrollment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.enrollments[id]
	if !ok {
		return runnerstore.Enrollment{}, corestore.ErrNotFound
	}
	return e, nil
}

func (s *fakeSpriteProvisionStore) RunnerIdentity(_ context.Context, id string) (runnerstore.Identity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runners[id]
	if !ok {
		return runnerstore.Identity{}, corestore.ErrNotFound
	}
	return r, nil
}

func (s *fakeSpriteProvisionStore) AccessCredential(_ context.Context, id string) (accessstore.Credential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.credentials[id]
	if !ok {
		return accessstore.Credential{}, corestore.ErrNotFound
	}
	return c, nil
}

func (s *fakeSpriteProvisionStore) Machine(_ context.Context, id string) (leasestore.Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.machines[id]
	if !ok {
		return leasestore.Machine{}, corestore.ErrNotFound
	}
	return m, nil
}

func (s *fakeSpriteProvisionStore) redeemMember(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	member := s.members[name]
	enrollment := s.enrollments[member.EnrollmentID]
	runnerID := "runner_" + name
	tokenID := "cred_" + name
	machineID := tracker.MachineID("machine_" + name)
	enrollment.RunnerID = runnerID
	s.enrollments[enrollment.ID] = enrollment
	s.runners[runnerID] = runnerstore.Identity{
		RunnerID:     runnerID,
		EnrollmentID: enrollment.ID,
		TokenID:      tokenID,
		MachineID:    machineID,
	}
	s.credentials[tokenID] = accessstore.Credential{ID: tokenID}
	s.machines[string(machineID)] = leasestore.Machine{
		ID:         string(machineID),
		Hostname:   name,
		SpriteName: name,
	}
}

type spriteTestPipeListener struct{ conn net.Conn }

func (l *spriteTestPipeListener) Accept() (net.Conn, error) {
	if l.conn == nil {
		return nil, net.ErrClosed
	}
	conn := l.conn
	l.conn = nil
	return conn, nil
}

func (l *spriteTestPipeListener) Close() error   { return nil }
func (l *spriteTestPipeListener) Addr() net.Addr { return &net.TCPAddr{} }

type spriteTestPipeBody struct {
	net.Conn
	reader *bufio.Reader
}

func (b *spriteTestPipeBody) Read(p []byte) (int, error) { return b.reader.Read(p) }

func TestCreatePoolSpriteNamedForkDistinctEnrollments(t *testing.T) {
	t.Parallel()
	keys, err := hubsecrets.FromEnvironment(func(name string) string {
		switch name {
		case "DETENT_HUB_SECRET_KEYS":
			return `{"1":"` + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32)) + `"}`
		case "DETENT_HUB_SECRET_KEY_VERSION":
			return "1"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	orgID := tracker.OrganizationID("org_test")
	aad := func(org, project, kind string) []byte {
		return accessstore.SecretAAD(tracker.OrganizationID(org), tracker.ProjectID(project), kind)
	}
	envelope, err := keys.Seal([]byte("org-sprites-token"), aad(string(orgID), "", flySpritesToken))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	store := &fakeSpriteProvisionStore{
		pool: postgres.SpritePool{
			OrganizationID: orgID,
			MinRunners:     3,
			MaxRunners:     3,
			IdleSeconds:    300,
			Revision:       1,
		},
		secret: accessstore.Secret{
			OrganizationID:   orgID,
			Kind:             flySpritesToken,
			OrganizationSlug: "example-org",
			Envelope:         envelope,
		},
		members:     map[string]postgres.SpriteMember{},
		enrollments: map[string]runnerstore.Enrollment{},
		runners:     map[string]runnerstore.Identity{},
		credentials: map[string]accessstore.Credential{},
		machines:    map[string]leasestore.Machine{},
	}

	var (
		mu          sync.Mutex
		forkCalls   []string
		createCalls []string
		scripts     = map[string]string{}
		tokenSeq    int
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sprites/golden-template/checkpoints":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"id":"v7","comment":"golden template","create_time":"2026-12-04T00:00:00Z"}]`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sprites/golden-template/fork":
			var req struct {
				ID            string `json:"id"`
				NewSpriteName string `json:"new_sprite_name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode fork body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			forkCalls = append(forkCalls, req.NewSpriteName+"@"+req.ID)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintf(w, "{\"type\":\"fork\",\"sprite_name\":%q}\n", req.NewSpriteName)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sprites":
			var req struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode create body: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			createCalls = append(createCalls, req.Name)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, "{\"name\":%q}", req.Name)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/checkpoint"):
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = io.WriteString(w, "{\"type\":\"complete\"}\n")
		case strings.HasSuffix(r.URL.Path, "/exec"):
			name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/sprites/"), "/exec")
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Errorf("accept websocket: %v", err)
				return
			}
			defer func() { _ = conn.CloseNow() }()
			var scriptBuf bytes.Buffer
			for {
				kind, data, err := conn.Read(r.Context())
				if err != nil {
					t.Errorf("read exec frame: %v", err)
					return
				}
				if kind != websocket.MessageBinary || len(data) == 0 {
					continue
				}
				if data[0] == 0 {
					scriptBuf.Write(data[1:])
				} else if data[0] == 4 {
					break
				}
			}
			mu.Lock()
			scripts[name] = scriptBuf.String()
			mu.Unlock()
			store.redeemMember(name)
			_ = conn.Write(r.Context(), websocket.MessageBinary, []byte{3, 0})
		default:
			t.Errorf("unexpected Sprites request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Upgrade") != "websocket" {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			return rec.Result(), nil
		}
		local, remote := net.Pipe()
		srv := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
		go func() { _ = srv.Serve(&spriteTestPipeListener{conn: remote}) }()
		if err := req.Write(local); err != nil {
			_ = local.Close()
			return nil, err
		}
		reader := bufio.NewReader(local)
		resp, err := http.ReadResponse(reader, req)
		if err != nil {
			_ = local.Close()
			return nil, err
		}
		resp.Body = &spriteTestPipeBody{Conn: local, reader: reader}
		return resp, nil
	})}

	fakeDeps := fakeSpriteDeps{
		accessRead: func(_ context.Context, _ tracker.OrganizationID, fn func(tenantstore.Reader) error) error {
			return fn(store)
		},
		generateToken: func() (string, error) {
			mu.Lock()
			defer mu.Unlock()
			tokenSeq++
			return fmt.Sprintf("enroll-token-%d", tokenSeq), nil
		},
	}
	svc := &SpriteService{deps: SpriteDeps{
		Repository:        store,
		AccessRepository:  store,
		SecretKeys:        keys,
		SpritesHTTPClient: client,
		Logger:            slog.New(slog.DiscardHandler),
		Version:           "v0.117.99",
		HostedPublicURL:   "https://hub.example.test",
		Clock:             func() time.Time { return now },
		Secrets:           fakeDeps,
		Budget:            fakeDeps,
		Placement:         fakeDeps,
		Runtime:           fakeDeps,
	}}
	scope := hubscope.NativeScope{Organization: orgID}
	forkSettings := sprites.PoolSettings{
		MinRunners:         3,
		MaxRunners:         3,
		IdleSeconds:        300,
		IsolationTier:      "native-trusted",
		Revision:           1,
		TemplateSprite:     "golden-template",
		SourceCheckpointID: "v7",
	}

	for _, name := range []string{"pool-fork-a", "pool-fork-b"} {
		reserved, err := svc.CreatePoolSpriteNamed(t.Context(), scope, forkSettings, true, name)
		if err != nil || !reserved {
			t.Fatalf("CreatePoolSpriteNamed(%q) = (%v, %v), want (true, nil)", name, reserved, err)
		}
	}

	mu.Lock()
	gotForks := append([]string(nil), forkCalls...)
	gotCreates := append([]string(nil), createCalls...)
	scriptA := scripts["pool-fork-a"]
	scriptB := scripts["pool-fork-b"]
	mu.Unlock()

	if len(gotForks) != 2 || len(gotCreates) != 0 {
		t.Fatalf("after 2 forks: forkCalls=%v createCalls=%v, want 2 forks and 0 creates", gotForks, gotCreates)
	}
	if gotForks[0] != "pool-fork-a@v7" || gotForks[1] != "pool-fork-b@v7" {
		t.Fatalf("forkCalls = %v", gotForks)
	}
	for name, script := range map[string]string{"pool-fork-a": scriptA, "pool-fork-b": scriptB} {
		if !strings.Contains(script, "Inherited runner identity reset started") || !strings.Contains(script, "identity.json") {
			t.Fatalf("forked member %s script missing ForkBootstrapScript reset block", name)
		}
	}
	tokenRe := regexp.MustCompile(`--token '"'"'([^']+)'"'"'`)
	matchA := tokenRe.FindStringSubmatch(scriptA)
	matchB := tokenRe.FindStringSubmatch(scriptB)
	if len(matchA) != 2 || len(matchB) != 2 || matchA[1] != "enroll-token-1" || matchB[1] != "enroll-token-2" {
		t.Fatalf("forked members did not receive distinct enrollment tokens: %q vs %q", matchA, matchB)
	}
	if store.members["pool-fork-a"].EnrollmentID == store.members["pool-fork-b"].EnrollmentID {
		t.Fatalf("forked members reused enrollment ID %q", store.members["pool-fork-a"].EnrollmentID)
	}
	if store.members["pool-fork-a"].State != "enrolled" || store.members["pool-fork-b"].State != "enrolled" {
		t.Fatalf("forked member states = %q, %q; want enrolled", store.members["pool-fork-a"].State, store.members["pool-fork-b"].State)
	}

	freshSettings := forkSettings
	freshSettings.TemplateSprite = ""
	freshSettings.SourceCheckpointID = ""
	reserved, err := svc.CreatePoolSpriteNamed(t.Context(), scope, freshSettings, true, "pool-fresh-c")
	if err != nil || !reserved {
		t.Fatalf("CreatePoolSpriteNamed(from-scratch) = (%v, %v), want (true, nil)", reserved, err)
	}
	mu.Lock()
	gotForks = append([]string(nil), forkCalls...)
	gotCreates = append([]string(nil), createCalls...)
	scriptC := scripts["pool-fresh-c"]
	mu.Unlock()
	if len(gotForks) != 2 || len(gotCreates) != 1 || gotCreates[0] != "pool-fresh-c" {
		t.Fatalf("after from-scratch: forkCalls=%v createCalls=%v", gotForks, gotCreates)
	}
	if strings.Contains(scriptC, "Inherited runner identity reset started") {
		t.Fatal("from-scratch member unexpectedly used ForkBootstrapScript reset block")
	}
}

func TestSpriteProblemStepsAuthorizedCheckouts(t *testing.T) {
	t.Parallel()
	ghFailed := runnerauth.LocalChecks{
		Checkout:        "failed",
		CheckoutMessage: "authentication failed",
		CheckoutFix:     "gh auth login --hostname github.com --git-protocol https",
	}
	ghPassed := runnerauth.LocalChecks{Checkout: "passed"}
	wantGitHub := []SpriteLoginStep{
		{Check: "github", Command: spriteGitHubLoginCommand},
		{Check: "github", Command: "gh auth setup-git"},
	}

	for _, test := range []struct {
		name         string
		runner       runnerauth.Runner
		checks       map[tracker.ProjectID]runnerauth.LocalChecks
		scopeProject tracker.ProjectID
		want         []SpriteLoginStep
	}{
		{
			name:   "authorized project with failed GitHub checkout emits both commands",
			runner: runnerauth.Runner{Routing: runnerauth.Routing{Scope: "project", ProjectIDs: []tracker.ProjectID{"prj_granted"}}},
			checks: map[tracker.ProjectID]runnerauth.LocalChecks{"prj_granted": ghFailed},
			want:   wantGitHub,
		},
		{
			name:   "unauthorized project checkout failure is ignored",
			runner: runnerauth.Runner{Routing: runnerauth.Routing{Scope: "project", ProjectIDs: []tracker.ProjectID{"prj_granted"}}},
			checks: map[tracker.ProjectID]runnerauth.LocalChecks{"prj_revoked": ghFailed, "prj_granted": ghPassed},
		},
		{
			name:         "scoped project filters out other projects checkout failures",
			runner:       runnerauth.Runner{Routing: runnerauth.Routing{Scope: "organization"}},
			checks:       map[tracker.ProjectID]runnerauth.LocalChecks{"prj_other": ghFailed, "prj_selected": ghPassed},
			scopeProject: "prj_selected",
		},
		{
			name:   "passing checkout emits no GitHub commands",
			runner: runnerauth.Runner{Routing: runnerauth.Routing{Scope: "project", ProjectIDs: []tracker.ProjectID{"prj_granted"}}},
			checks: map[tracker.ProjectID]runnerauth.LocalChecks{"prj_granted": ghPassed},
		},
		{
			name:   "aggregate-only provider failure on authorized project emits login command",
			runner: runnerauth.Runner{Routing: runnerauth.Routing{Scope: "project", ProjectIDs: []tracker.ProjectID{"prj_granted"}}},
			checks: map[tracker.ProjectID]runnerauth.LocalChecks{"prj_granted": {Checkout: "passed", Provider: "failed", ProviderKinds: []string{"claude_code"}}},
			want:   []SpriteLoginStep{{Check: "provider", Command: "claude auth login"}},
		},
		{
			name: "aggregate-only provider failure with missing executable emits install command and withholds login command",
			runner: runnerauth.Runner{
				Routing: runnerauth.Routing{Scope: "project", ProjectIDs: []tracker.ProjectID{"prj_granted"}},
				Problems: []runnerauth.Problem{{
					Code:       "backend_missing",
					ProjectID:  "prj_granted",
					Subject:    "prj_granted/claude",
					Check:      "claude --version",
					Message:    "executable not found",
					FixCommand: "npm install -g @anthropic-ai/claude-code",
				}},
			},
			checks: map[tracker.ProjectID]runnerauth.LocalChecks{"prj_granted": {Checkout: "passed", Provider: "failed", ProviderKinds: []string{"claude_code"}}},
			want:   []SpriteLoginStep{{Check: "provider_cli", Command: "npm install -g @anthropic-ai/claude-code"}},
		},
		{
			name: "unauthorized project missing executable is ignored",
			runner: runnerauth.Runner{
				Routing: runnerauth.Routing{Scope: "project", ProjectIDs: []tracker.ProjectID{"prj_granted"}},
				Problems: []runnerauth.Problem{{
					Code:       "backend_missing",
					ProjectID:  "prj_revoked",
					Subject:    "prj_revoked/claude",
					Check:      "claude --version",
					Message:    "executable not found",
					FixCommand: "npm install -g @anthropic-ai/claude-code",
				}},
			},
			checks: map[tracker.ProjectID]runnerauth.LocalChecks{"prj_revoked": {Checkout: "passed", Provider: "failed", ProviderKinds: []string{"claude_code"}}, "prj_granted": {Checkout: "passed", Provider: "passed", ProviderKinds: []string{"claude_code"}}},
		},
		{
			name: "passing provider clears missing executable install command",
			runner: runnerauth.Runner{
				Routing: runnerauth.Routing{Scope: "project", ProjectIDs: []tracker.ProjectID{"prj_granted"}},
				Problems: []runnerauth.Problem{{
					Code:       "backend_missing",
					ProjectID:  "prj_granted",
					Subject:    "prj_granted/claude",
					Check:      "claude --version",
					Message:    "executable not found",
					FixCommand: "npm install -g @anthropic-ai/claude-code",
				}},
			},
			checks: map[tracker.ProjectID]runnerauth.LocalChecks{"prj_granted": {Checkout: "passed", Provider: "passed", ProviderKinds: []string{"claude_code"}}},
		},
		{
			name:   "aggregate-only provider failure on unauthorized project is ignored",
			runner: runnerauth.Runner{Routing: runnerauth.Routing{Scope: "project", ProjectIDs: []tracker.ProjectID{"prj_granted"}}},
			checks: map[tracker.ProjectID]runnerauth.LocalChecks{"prj_revoked": {Checkout: "passed", Provider: "failed", ProviderKinds: []string{"claude_code"}}, "prj_granted": {Checkout: "passed", Provider: "passed", ProviderKinds: []string{"claude_code"}}},
		},
		{
			name:   "aggregate-only provider failure with multiple providers withholds guessed logins",
			runner: runnerauth.Runner{Routing: runnerauth.Routing{Scope: "project", ProjectIDs: []tracker.ProjectID{"prj_granted"}}},
			checks: map[tracker.ProjectID]runnerauth.LocalChecks{"prj_granted": {Checkout: "passed", Provider: "failed", ProviderKinds: []string{"codex", "claude_code"}}},
		},
		{
			name: "project-scoped retained Codex problem with signed-in Codex and failed Claude leaves only Claude login",
			runner: runnerauth.Runner{
				Routing: runnerauth.Routing{Scope: "project", ProjectIDs: []tracker.ProjectID{"prj_granted"}},
				Problems: []runnerauth.Problem{{
					Code:       "backend_missing",
					ProjectID:  "prj_granted",
					Subject:    "prj_granted/codex",
					Check:      "codex login status",
					Message:    "not signed in",
					FixCommand: "codex login --device-auth",
				}},
			},
			checks: map[tracker.ProjectID]runnerauth.LocalChecks{"prj_granted": {
				Checkout:      "passed",
				Provider:      "failed",
				ProviderKinds: []string{"codex", "claude_code"},
				BackendSignIn: []runnerauth.BackendSignIn{
					{ID: "codex", Kind: "codex", Status: runnerauth.BackendSignedIn},
					{ID: "claude", Kind: "claude_code", Status: runnerauth.BackendSignInFailed},
				},
			}},
			want: []SpriteLoginStep{{Check: "provider", Command: "claude auth login"}},
		},
		{
			name: "retained signing problem clears once SSH signing passes on unallocated runner",
			runner: runnerauth.Runner{
				Routing: runnerauth.Routing{Scope: "project", ProjectIDs: []tracker.ProjectID{"prj_granted"}},
				Problems: []runnerauth.Problem{{
					Code:    "settings_invalid",
					Check:   "commit_signing",
					Message: "Commit signing unavailable; runner commits are unsigned.",
				}},
			},
			checks: map[tracker.ProjectID]runnerauth.LocalChecks{"prj_granted": {Checkout: "passed", Provider: "passed", CommitSigning: "ssh"}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := spriteProblemSteps(test.runner, test.checks, test.scopeProject)
			if len(got) != len(test.want) {
				t.Fatalf("spriteProblemSteps() = %+v, want %+v", got, test.want)
			}
			for i := range got {
				if got[i] != test.want[i] {
					t.Fatalf("spriteProblemSteps()[%d] = %+v, want %+v", i, got[i], test.want[i])
				}
			}
		})
	}
}
