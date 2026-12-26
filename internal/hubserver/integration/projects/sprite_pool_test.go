package projects_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/budget"
	chatpkg "github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/internal/hubdeps"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectops"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/signing"
)

func TestSpritePoolPlacement(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, mode                   string
		depth, overflow, wantCreated int
		localFree                    bool
	}{
		{"local-first below threshold", "local_first", 2, 1, 0, false},
		{"local-first at threshold", "local_first", 3, 1, 1, false},
		{"local-first large queue has bounded overflow", "local_first", 15, 2, 2, false},
		{"local-first overflows beyond free local capacity", "local_first", 3, 1, 1, true},
		{"Sprites-only ignores free local", "sprites_only", 2, 0, 2, true},
		{"blended subtracts local slots", "blended", 3, 0, 2, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, scope, provider, ops := newSpritePoolFixture(t, "")
			local := placementFixtureRunner(t, f, "local-runner", "local", false, 1, "gpt-6.1-sol", "test-model")
			if !test.localFree {
				busy := f.Create(t, "already running")
				hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", local.Redemption.Credential, hubfixture.ProviderClaim(local, busy, "busy")), http.StatusOK)
			}
			for i := 2; i < test.depth; i++ {
				f.Create(t, fmt.Sprintf("extra %d", i))
			}
			placement := policy.Placement{Mode: test.mode, OverflowSlots: test.overflow}
			if test.mode == "local_first" {
				placement.TodoThreshold = 3
			}
			setPlacementFixture(t, f, placement, 2)
			if err := ops.ScaleSpritePool(t.Context(), scope, true); err != nil {
				t.Fatal(err)
			}
			if len(provider.created) != test.wantCreated {
				t.Fatalf("created=%d want=%d", len(provider.created), test.wantCreated)
			}
		})
	}
}

type spriteCreateCall struct {
	Name string `json:"name"`
}

type spriteForkCall struct {
	TemplateSprite string
	CheckpointID   string
	NewSpriteName  string
}

type spritePoolProvider struct {
	mu               sync.Mutex
	now              time.Time
	f                hubfixture.Native
	token            string
	tokens           []string
	fail             string
	nameConflicts    int
	conflictStatus   int
	deleteStatus     int
	created, deleted []string
	createCalls      []spriteCreateCall
	forkCalls        []spriteForkCall
	checkpointsBy    map[string]string
	scripts          []string
	runners          []runnerauth.Redemption
	manual           []hubfixture.Runner
	checkpoint       int
	started          chan struct{}
	deleteStarted    chan struct{}
	releaseDelete    chan struct{}
	stage            func(string)
}

func (p *spritePoolProvider) clock() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.now
}

func (p *spritePoolProvider) advanceClock(d time.Duration) {
	p.mu.Lock()
	p.now = p.now.Add(d)
	p.mu.Unlock()
}

func (p *spritePoolProvider) scriptToken(script string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, token := range p.tokens {
		if strings.Contains(script, token) {
			return token
		}
	}
	return ""
}

func newSpritePoolFixture(t *testing.T, failure string) (hubfixture.Native, hubscope.NativeScope, *spritePoolProvider, *projectops.SpriteService) {
	t.Helper()
	provider := &spritePoolProvider{fail: failure}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+spritesSecretSentinel {
			t.Error("provider did not receive the project token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v1/sprites" {
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, `{"sprites":[]}`)
				return
			}
			if r.Header.Get("Sprites-Api-Beta") != "" {
				t.Errorf("unexpected Sprites-Api-Beta header on from-scratch create: %q", r.Header.Get("Sprites-Api-Beta"))
			}
			var body spriteCreateCall
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&body); err != nil {
				t.Error(err)
				return
			}
			provider.mu.Lock()
			provider.created = append(provider.created, body.Name)
			provider.createCalls = append(provider.createCalls, body)
			provider.mu.Unlock()
			if provider.nameConflicts > 0 {
				provider.nameConflicts--
				if provider.stage != nil {
					provider.stage("create conflict")
				}
				w.WriteHeader(provider.conflictStatus)
				_, _ = io.WriteString(w, `{"error":"Sprite name already exists"}`)
				return
			}
			if provider.fail == "billing" || provider.fail == "invalid token" {
				status := http.StatusPaymentRequired
				if provider.fail == "invalid token" {
					status = http.StatusUnauthorized
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, spritesSecretSentinel)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(body)
			return
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/checkpoints") {
			if r.Header.Get("Sprites-Api-Beta") != "2026-12-01" {
				t.Errorf("checkpoints list missing Sprites-Api-Beta header: %q", r.Header.Get("Sprites-Api-Beta"))
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			spriteName := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/sprites/"), "/checkpoints")
			w.Header().Set("Content-Type", "application/json")
			provider.mu.Lock()
			custom := provider.checkpointsBy[spriteName]
			provider.mu.Unlock()
			if custom != "" {
				_, _ = io.WriteString(w, custom)
				return
			}
			_, _ = io.WriteString(w, `[{"id":"v1","comment":"base template","create_time":"2026-12-01T10:00:00Z"},{"id":"cp-ready-v1","comment":"golden template","create_time":"2026-12-01T12:00:00Z"},{"id":"v2","comment":"base template","create_time":"2026-12-02T10:00:00Z"},{"id":"cp-unlabelled","comment":"","create_time":"2026-12-03T10:00:00Z"},{"id":"cp-recovery","comment":"detent runner bootstrap v0.173.2 (recovery only)","create_time":"2026-12-04T10:00:00Z"},{"id":"cp-toolchain","comment":"toolchain update","create_time":"2026-12-05T10:00:00Z"},{"id":"cp-post-signing-template","comment":"base template","create_time":"2026-12-06T10:00:00Z"}]`)
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/fork") {
			if r.Header.Get("Sprites-Api-Beta") != "2026-12-01" {
				t.Errorf("fork missing Sprites-Api-Beta header: %q", r.Header.Get("Sprites-Api-Beta"))
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			template := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/sprites/"), "/fork")
			var req struct {
				ID            string `json:"id"`
				NewSpriteName string `json:"new_sprite_name"`
			}
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.ID == "" || req.NewSpriteName == "" {
				t.Errorf("fork request missing required fields: %+v", req)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			provider.mu.Lock()
			provider.created = append(provider.created, req.NewSpriteName)
			provider.forkCalls = append(provider.forkCalls, spriteForkCall{
				TemplateSprite: template,
				CheckpointID:   req.ID,
				NewSpriteName:  req.NewSpriteName,
			})
			provider.mu.Unlock()
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type":        "fork",
				"sprite_name": req.NewSpriteName,
			})
			return
		}
		if r.Method == http.MethodDelete {
			provider.mu.Lock()
			provider.deleted = append(provider.deleted, strings.TrimPrefix(r.URL.Path, "/v1/sprites/"))
			first := len(provider.deleted) == 1
			provider.mu.Unlock()
			if provider.deleteStarted != nil && first {
				close(provider.deleteStarted)
				select {
				case <-provider.releaseDelete:
				case <-r.Context().Done():
					return
				}
			}
			status := http.StatusNoContent
			if provider.deleteStatus != 0 {
				status = provider.deleteStatus
			}
			w.WriteHeader(status)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/checkpoint") {
			if provider.stage != nil {
				provider.stage("checkpoint")
			}
			provider.checkpoint++
			if provider.fail == "checkpoint" {
				_, _ = io.WriteString(w, `{"type":"error"}`)
			} else {
				_, _ = io.WriteString(w, `{"type":"complete","id":"fixture-baseline"}`)
			}
			return
		}
		if strings.Contains(r.URL.Path, "/services/") {
			w.WriteHeader(http.StatusOK)
			return
		}
		provider.mu.Lock()
		execFail := provider.fail == "exec-unreachable"
		provider.mu.Unlock()
		if execFail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(1 << 20)
		_, script, err := conn.Read(r.Context())
		if err != nil {
			t.Error(err)
			return
		}
		_, eof, err := conn.Read(r.Context())
		if err != nil || len(eof) != 1 || eof[0] != 4 {
			t.Errorf("stdin EOF = %v, error = %v", eof, err)
			return
		}
		if provider.stage != nil {
			provider.stage("exec")
		}
		provider.mu.Lock()
		provider.scripts = append(provider.scripts, string(script))
		failMode := provider.fail
		provider.mu.Unlock()
		if strings.Contains(string(script), "cleanup-signing") {
			if failMode == "cleanup-exec-fail" {
				_ = conn.Write(r.Context(), websocket.MessageBinary, []byte{3, 1})
				return
			}
			_ = conn.Write(r.Context(), websocket.MessageBinary, []byte{3, 0})
			return
		}
		token := provider.scriptToken(string(script))
		if token == "" || strings.Contains(r.URL.RawQuery, token) {
			t.Error("fresh enrollment must travel only through stdin")
		}
		if !strings.Contains(string(script), "https://raw.githubusercontent.com/digitaldrywood/detent/v0.117.99/scripts/sprite-runner-bootstrap.sh") || !strings.Contains(string(script), "--version 'v0.117.99'") {
			t.Error("bootstrap must use immutable source and the Hub's pinned runner release")
		}
		if provider.fail == "cancel" {
			close(provider.started)
			_, _, _ = conn.Read(r.Context())
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageBinary, append([]byte{1}, []byte("Customer setup started\nprivate-provider-secret\n")...))
		if provider.fail == "bootstrap" {
			_ = conn.Write(r.Context(), websocket.MessageBinary, []byte{3, 7})
			return
		}
		if provider.fail == "installer" {
			output := "Customer setup completed\nRunner bootstrap started\nInstalling PostgreSQL client " + token + "\nE: Version '" + spritesSecretSentinel + "' for 'postgresql-client-17' was not found\nAuthorization: Bearer private-provider-secret\nBootstrap stopped. Last completed step: GitHub CLI, ripgrep and fd installed.\n"
			_ = conn.Write(r.Context(), websocket.MessageBinary, append([]byte{1}, []byte(output[:20])...))
			_ = conn.Write(r.Context(), websocket.MessageBinary, append([]byte{1}, []byte(output[20:])...))
			_ = conn.Write(r.Context(), websocket.MessageBinary, append([]byte{1}, []byte(strings.Repeat("E: Failed to fetch https://private-provider-secret\n", 1000))...))
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"exit","exit_code":100}`))
			return
		}
		name := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/sprites/"), "/")[0]
		binding := runnerauth.NewBinding()
		credential, err := apikey.GenerateToken()
		if err != nil {
			t.Error(err)
			return
		}
		registration := strings.ReplaceAll(string(script), `'"'"'`, "'")
		tier := "native-trusted"
		if strings.Contains(registration, "--isolation-tier 'sandbox'") {
			tier = "sandbox"
		}
		if !strings.Contains(registration, "--isolation-tier '"+tier+"'") {
			t.Error("registration must carry pool access tier")
		}
		redemption := runnerauth.Redemption{IsolationTier: tier, Binding: binding, Credential: credential, Hostname: name, SpriteName: name, DisplayName: name, Capacity: 1, Version: "fixture"}
		response := hubfixture.Request(t, provider.f.Hub.Handler(), http.MethodPost, "/api/v2/organizations/"+string(provider.f.Project.OrganizationID)+"/runner-enrollments/redeem", token, redemption)
		if response.Code != http.StatusCreated {
			t.Errorf("bootstrap enrollment = %d: %s", response.Code, response.Body.String())
			return
		}
		provider.mu.Lock()
		provider.runners = append(provider.runners, redemption)
		provider.mu.Unlock()
		if provider.stage != nil {
			provider.stage("registered")
		}
		_ = conn.Write(r.Context(), websocket.MessageBinary, append([]byte{1}, []byte("Customer setup completed\nRunner bootstrap completed\n")...))
		_ = conn.Write(r.Context(), websocket.MessageBinary, []byte{3, 0})
	})
	client := &http.Client{Transport: spritesTestTransport(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("Upgrade") != "websocket" {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			return recorder.Result(), nil
		}
		local, remote := net.Pipe()
		server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
		go func() { _ = server.Serve(&spritePipeListener{conn: remote}) }()
		if err := request.Write(local); err != nil {
			_ = local.Close()
			return nil, err
		}
		reader := bufio.NewReader(local)
		response, err := http.ReadResponse(reader, request)
		if err != nil {
			_ = local.Close()
			return nil, err
		}
		response.Body = &spritePipeBody{Conn: local, reader: reader}
		return response, nil
	})}
	generateToken := func() (string, error) {
		token, err := apikey.GenerateToken()
		provider.mu.Lock()
		provider.token = token
		provider.tokens = append(provider.tokens, token)
		provider.mu.Unlock()
		return token, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	provider.now = now
	keys := hubfixture.SecretKeys(t)
	h := hubfixture.OpenDeps(t, hubfixture.Config{
		Clock: provider.clock,
	}, hubdeps.Deps{GenerateToken: generateToken})
	f := hubfixture.NewNative(t, h, h.Primary, "Example sprite pool")
	scope := placementFixtureScope(t, f)
	envelope, err := keys.Seal([]byte(spritesSecretSentinel), accessstore.SecretAAD(scope.Organization, "", flySpritesToken))
	if err != nil {
		t.Fatal(err)
	}
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		return w.StoreAccessSecret(t.Context(), accessstore.Secret{
			OrganizationID:   scope.Organization,
			Kind:             flySpritesToken,
			OrganizationSlug: "detent-test",
			Envelope:         envelope,
			UpdatedAt:        now,
		}, accessstore.SecretAudit{
			OrganizationID: scope.Organization,
			Actor:          scope.Credential.ID,
			Kind:           flySpritesToken,
			Event:          "set",
			KeyVersion:     envelope.Version,
			RecordedAt:     now,
		})
	})
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
	f.Create(t, "first")
	f.Create(t, "second")
	if failure == "installer" {
		for _, name := range []string{"existing-one", "existing-two"} {
			r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
			r.Redemption.Hostname, r.Redemption.SpriteName, r.Redemption.DisplayName = name, name, name
			r.Enroll(t)
			placementFixtureHeartbeat(t, f, r.Binding.RunnerID, now.Add(-time.Hour))
			provider.manual = append(provider.manual, r)
		}
	}
	setPlacementFixture(t, f, policy.Placement{Mode: "blended"}, 2)
	f.Hub.Config.SecretKeys = keys
	f.Hub.Config.SpritesHTTPClient = client
	f.Hub.Config.Version = "v0.117.99"
	f.Hub.Config.Hosted = &hostedplans.HostedConfig{OrganizationID: string(f.Project.OrganizationID), PublicURL: "https://hub.example.test"}
	provider.f = f
	ops := testSpriteOpsWith(f.Hub, generateToken)
	return f, scope, provider, ops
}

type spritePipeListener struct{ conn net.Conn }

func (l *spritePipeListener) Accept() (net.Conn, error) {
	if l.conn == nil {
		return nil, net.ErrClosed
	}
	conn := l.conn
	l.conn = nil
	return conn, nil
}

func (*spritePipeListener) Close() error   { return nil }
func (*spritePipeListener) Addr() net.Addr { return &net.TCPAddr{} }

type spritePipeBody struct {
	net.Conn
	reader *bufio.Reader
}

func (b *spritePipeBody) Read(data []byte) (int, error) { return b.reader.Read(data) }

func TestSpritePoolLifecycle(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, failure               string
		wantCreated, wantCheckpoint int
		heartbeat                   bool
		setup                       *bool
		emptyBootstrap              bool
		tier                        string
		names                       []string
	}{
		{"sandbox pool", "", 2, 2, false, nil, false, "sandbox", nil},
		{"two independent connected members survive idle sweep", "", 2, 2, false, nil, false, "", nil},
		{"project heartbeat preserves idle members", "", 2, 2, true, nil, false, "", nil},
		{"bootstrap failure never deletes provider Sprite", "bootstrap", 1, 0, false, nil, false, "", nil},
		{"installer failure retains bounded safe diagnostics", "installer", 1, 0, false, nil, false, "", nil},
		{"checkpoint failure never deletes provider Sprite", "checkpoint", 1, 1, false, nil, false, "", nil},
		{"billing failure is retained for onboarding", "billing", 1, 0, false, nil, false, "", nil},
		{"token rejection is retained for onboarding", "invalid token", 1, 0, false, nil, false, "", nil},
		{"empty bootstrap with declared setup", "", 2, 2, false, new(true), true, "", nil},
		{"empty bootstrap without setup", "", 2, 2, false, new(false), true, "", nil},
		{"legacy hex names survive reconciliation", "", 2, 2, false, nil, false, "", []string{"detent-0123456789abcdef0123456789abcdef", "detent-fedcba9876543210fedcba9876543210"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, scope, provider, ops := newSpritePoolFixture(t, test.failure)
			if test.tier != "" {
				spriteFixtureExec(t, f, `UPDATE organization_sprite_pools SET isolation_tier=$1 WHERE organization_id=$2`, test.tier, scope.Organization)
			}
			if test.emptyBootstrap {
				spriteFixtureExec(t, f, `UPDATE organization_sprite_pools SET bootstrap_object_key=NULL WHERE organization_id=$1`, scope.Organization)
			}
			var err error
			if test.names != nil {
				view, readErr := ops.ReadSpritePool(t.Context(), scope)
				if readErr != nil {
					t.Fatal(readErr)
				}
				for _, name := range test.names {
					created, createErr := ops.CreatePoolSpriteNamed(t.Context(), scope, view.PoolSettings, true, name)
					if !created || createErr != nil {
						t.Fatalf("legacy member: created=%t err=%v", created, createErr)
					}
				}
				if err = ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
					t.Fatal(err)
				}
			} else {
				err = ops.ScaleSpritePool(t.Context(), scope, true)
			}
			if (err != nil) != (test.failure != "") {
				t.Fatalf("scale error = %v", err)
			}
			view, err := ops.ReadSpritePool(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			for _, member := range view.Members {
				if test.names == nil && !strings.HasPrefix(member.Name, "sprite-") || !sprites.ValidSlug(member.Name) {
					t.Fatalf("invalid new member name %q", member.Name)
				}
				if strings.Contains(member.BootstrapLog, provider.token) || strings.Contains(member.BootstrapLog, "private-provider-secret") || strings.Contains(member.BootstrapLog, spritesSecretSentinel) {
					t.Fatal("secret appeared in the retained bootstrap log")
				}
				if test.failure == "" && (member.State != "enrolled" || member.RunnerID == "") {
					t.Fatalf("successful member = %+v", member)
				}
				if test.failure == "installer" {
					for _, want := range []string{"Runner installer: installing PostgreSQL client", "Runner installer: APT requested package version unavailable", "Runner installer stopped after: GitHub CLI, ripgrep and fd installed", "Bootstrap exited with code 100", "Bootstrap did not complete"} {
						if !strings.Contains(member.BootstrapLog, want) {
							t.Fatalf("missing %q in %s", want, member.BootstrapLog)
						}
					}
					if len(member.BootstrapLog) > 8500 {
						t.Fatalf("unbounded bootstrap log: %d bytes", len(member.BootstrapLog))
					}
				}
				if test.failure == "" {
					token, tokenErr := ops.PoolSpriteToken(t.Context(), scope, member.Name)
					if tokenErr != nil || string(token) != spritesSecretSentinel {
						t.Fatalf("member token lookup failed: %v", tokenErr)
					}
					clear(token)
					r, err := readSpriteRunnerFixture(t, f, member.RunnerID)
					if err != nil || r.IsolationTier != view.IsolationTier {
						t.Fatalf("provisioned tier=%q pool=%q err=%v", r.IsolationTier, view.IsolationTier, err)
					}
				}
				if test.failure == "billing" && !strings.Contains(member.BootstrapLog, "billing enabled") || test.failure == "invalid token" && !strings.Contains(member.BootstrapLog, "replace it through") {
					t.Fatalf("missing safe failure guidance: %s", member.BootstrapLog)
				}
			}
			if test.setup != nil {
				for _, runner := range provider.runners {
					checks := runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", RunnerSetupDeclared: test.setup}
					response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/machines/"+string(runner.MachineID)+"/heartbeat", runner.Credential, map[string]any{"display_name": runner.DisplayName, "capacity": runner.Capacity, "version": runner.Version, "sprite_name": runner.SpriteName, "local_checks": checks})
					hubfixture.RequireStatus(t, response, http.StatusOK)
				}
			}
			responseView, err := ops.SpritePoolResponse(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(responseView)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), spritesSecretSentinel) || strings.Contains(string(encoded), "private-provider-secret") {
				t.Fatal("sprite pool response exposed private setup or credentials")
			}
			declaration := responseView.RunnerSetupDeclared
			if (declaration == nil) != (test.setup == nil) || declaration != nil && *declaration != *test.setup {
				t.Fatalf("setup declaration = %v, want %v", declaration, test.setup)
			}
			connected := 0
			for _, member := range responseView.Members {
				if member.RunnerID != "" && member.State == "enrolled" {
					r, err := ops.SpritePoolRunner(t.Context(), scope, member.RunnerID)
					if err != nil {
						t.Fatal(err)
					}
					if r.State == "active" && r.ConnectionHealth == "online" {
						connected++
					}
					if len(r.ProviderCapacity) != 0 {
						t.Fatal("enrollment without provider reports was claimed ready")
					}
				}
			}
			wantConnected := 0
			if test.failure == "" {
				wantConnected = 2
			}
			if connected != wantConnected {
				t.Fatalf("connected=%v, want %d", connected, wantConnected)
			}
			if test.failure == "" {
				setSpriteIssuesArchived(t, f, true)
				setSpriteMembersIdleSince(t, f, f.Hub.Config.Clock().Add(-time.Hour))
				if test.heartbeat {
					runner := provider.runners[0]
					response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/machines/"+string(runner.MachineID)+"/heartbeat", runner.Credential, map[string]any{"display_name": runner.DisplayName, "capacity": runner.Capacity, "version": runner.Version, "sprite_name": runner.SpriteName})
					hubfixture.RequireStatus(t, response, http.StatusOK)
				}
				if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
					t.Fatal(err)
				}
			}
			if len(provider.created) != test.wantCreated || len(provider.deleted) != 0 || provider.checkpoint != test.wantCheckpoint {
				t.Fatalf("provider created=%d deleted=%d checkpoint=%d", len(provider.created), len(provider.deleted), provider.checkpoint)
			}
			for _, runner := range provider.manual {
				response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/machines/"+string(runner.Binding.MachineID)+"/heartbeat", runner.Redemption.Credential, map[string]any{"display_name": runner.Redemption.Hostname, "capacity": 1, "version": "fixture"})
				hubfixture.RequireStatus(t, response, http.StatusOK)
			}
			view, err = ops.ReadSpritePool(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			wantState := "enrolled"
			if test.failure != "" {
				wantState = "deleting"
			}
			for _, member := range view.Members {
				if member.State != wantState {
					t.Fatalf("final member state = %s, want %s", member.State, wantState)
				}
			}
			if test.failure != "" {
				provider.fail = ""
				if err := ops.ScaleSpritePool(context.Background(), scope, true); err != nil {
					t.Fatalf("next native scale-up failed: %v", err)
				}
				if len(provider.created) != 2 || len(provider.deleted) != 0 {
					t.Fatalf("next scale-up created=%d deleted=%d, want 2/0", len(provider.created), len(provider.deleted))
				}
			}
		})
	}
}

func TestSpritePoolNameCollisions(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		conflicts int
		status    int
		stored    bool
		retired   bool
	}{
		{"free pair", 0, 0, false, false},
		{"deleted member name is reserved", 0, 0, true, false},
		{"provider bad request collision", 1, http.StatusBadRequest, false, false},
		{"provider conflict collision", 1, http.StatusConflict, false, false},
		{"retired conflict never deletes the existing Sprite", 1, http.StatusConflict, false, true},
		{"provider collisions get suffix", 5, http.StatusBadRequest, false, false},
		{"provider collisions are bounded", 10, http.StatusBadRequest, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, scope, provider, ops := newSpritePoolFixture(t, "")
			provider.nameConflicts, provider.conflictStatus = test.conflicts, test.status
			if test.retired {
				provider.stage = func(stage string) {
					if stage == "create conflict" {
						name := provider.created[len(provider.created)-1]
						if err := ops.RetirePoolSpriteReservation(t.Context(), scope, name, "reservation retired\n", false); err != nil {
							t.Error(err)
						}
					}
				}
			}
			if test.stored {
				historical := hubfixture.PrepareRunner(t, f, runnerauth.Read)
				createSpriteMemberFixture(t, f, runnerstore.SpriteMembership{Name: "sprite-bright-badger", ProviderOrganization: "detent-test", EnrollmentID: historical.Enrollment.ID, State: "deleted"})
			}
			view, err := ops.ReadSpritePool(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			if test.stored {
				created, err := ops.CreatePoolSpriteNamed(t.Context(), scope, view.PoolSettings, true, "sprite-bright-badger")
				if created || !errors.Is(err, sprites.ErrNameTaken) || len(provider.created) != 0 {
					t.Fatalf("insert collision was not retried: created=%t err=%v", created, err)
				}
			}
			draws := 0
			names := sprites.NewNameGenerator(func(n int) int {
				value := draws / 2
				draws++
				return value % n
			})
			for range 2 {
				created, err := ops.CreatePoolSpriteWithNames(t.Context(), scope, view.PoolSettings, true, names)
				if test.conflicts == 10 {
					if !created || !errors.Is(err, sprites.ErrNamesExhausted) || len(provider.created) != 10 {
						t.Fatalf("unbounded conflict handling: created=%t err=%v calls=%d", created, err, len(provider.created))
					}
					break
				}
				if !created || err != nil {
					t.Fatalf("provision after collision: created=%t err=%v", created, err)
				}
			}
			if len(provider.deleted) != 0 {
				t.Fatalf("deleted a provider-owned name: %v", provider.deleted)
			}
			seen := make(map[string]bool)
			for i, name := range provider.created {
				if seen[name] || test.stored && name == "sprite-bright-badger" {
					t.Fatalf("reused taken name %q", name)
				}
				seen[name] = true
				if i < test.conflicts {
					var state string
					var revoked bool
					if err := f.Hub.Admin.QueryRowContext(t.Context(), `SELECT m.state,e.revoked_at IS NOT NULL FROM runner_sprite_memberships m JOIN runner_enrollments e ON e.organization_id=m.organization_id AND e.id=m.enrollment_id WHERE m.organization_id=$1 AND m.name=$2`, scope.Organization, name).Scan(&state, &revoked); err != nil {
						t.Fatal(err)
					}
					if state != "deleted" || !revoked {
						t.Fatalf("conflicted reservation state=%q revoked=%t", state, revoked)
					}
				}
			}
			if test.conflicts != 10 {
				if len(provider.runners) != 2 || provider.checkpoint != 2 {
					t.Fatalf("usable members=%d checkpoints=%d, want two", len(provider.runners), provider.checkpoint)
				}
				if test.conflicts == 5 && strings.Count(provider.created[5], "-") != 3 {
					t.Fatalf("missing collision suffix: %q", provider.created[5])
				}
			}
		})
	}
}

func TestSpritePoolCapacity(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                            string
		runners                         int
		reports, paused, wake, separate bool
		wantFree, wantPending           int
	}{
		{name: "unauthenticated enrollment is not ready", runners: 1},
		{name: "provider bounds reported local capacity", runners: 1, reports: true, wantFree: 1},
		{name: "shared subscription is counted once", runners: 2, reports: true, wantFree: 1},
		{name: "explicit independent accounts add capacity", runners: 2, reports: true, separate: true, wantFree: 2},
		{name: "paused member contributes no ready capacity", runners: 1, reports: true, paused: true},
		{name: "waking a paused member avoids creating a replacement", runners: 1, reports: true, paused: true, wake: true, wantPending: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, scope, _, ops := newSpritePoolFixture(t, "")
			for i := range test.runners {
				r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat)
				r.Redemption.SpriteName = r.Redemption.Hostname
				r.Enroll(t)
				if test.reports {
					report := hubfixture.CapacityReport(f.Hub.Config.Clock())
					report.Models = []string{"gpt-6.1-sol"}
					if test.separate {
						report.SharedAccountAlias = string(rune('a' + i))
					}
					placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
						return w.ReplaceRunnerProviderReports(t.Context(), r.Binding.RunnerID, []providercapacity.Report{report})
					})
				}
				if test.paused {
					placementFixtureHeartbeat(t, f, r.Binding.RunnerID, f.Hub.Config.Clock().Add(-time.Minute))
				}
			}
			if test.wake {
				if _, err := ops.WakeSpriteRunners(t.Context(), scope, "Todo"); err != nil {
					t.Fatal(err)
				}
			}
			view, err := ops.ReadSpritePool(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			input, _, err := ops.SpritePoolSnapshot(t.Context(), scope, view)
			if err != nil {
				t.Fatal(err)
			}
			if input.Free != test.wantFree || input.Pending != test.wantPending {
				t.Fatalf("capacity free=%d pending=%d, want free=%d pending=%d", input.Free, input.Pending, test.wantFree, test.wantPending)
			}
		})
	}
}

func TestSpritePoolFreshAuthority(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, change string
		wantError    bool
	}{
		{"removed project token", "secret", true},
		{"revoked configuring administrator", "actor", false},
		{"disabled pool", "disable", false},
		{"project boundary", "project", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, scope, provider, ops := newSpritePoolFixture(t, "")
			switch test.change {
			case "secret":
				spriteFixtureExec(t, f, `DELETE FROM organization_secrets WHERE organization_id=$1`, scope.Organization)
			case "actor":
				placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
					pool, err := w.(postgres.SpriteReader).SpritePool(t.Context())
					if err != nil {
						return err
					}
					return w.RevokeAccessCredential(t.Context(), pool.ConfiguredBy, f.Hub.Config.Clock())
				})
			case "disable":
				spriteFixtureExec(t, f, `UPDATE organization_sprite_pools SET max_runners=0 WHERE organization_id=$1`, scope.Organization)
			case "project":
				scope.Organization = "org_foreign"
			}
			err := ops.ScaleSpritePool(t.Context(), scope, true)
			if (err != nil) != test.wantError {
				t.Fatalf("scale error=%v", err)
			}
			if len(provider.created) != 0 || len(provider.deleted) != 0 {
				t.Fatal("provider called without current project authority")
			}
		})
	}
}

func TestSpritePoolCancelledBootstrap(t *testing.T) {
	t.Parallel()
	_, scope, provider, ops := newSpritePoolFixture(t, "cancel")
	provider.started = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- ops.ScaleSpritePool(ctx, scope, true) }()
	select {
	case <-provider.started:
	case <-testenv.WaitContext(t, t.Context()).Done():
		t.Fatal("bootstrap did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled bootstrap succeeded")
		}
	case <-testenv.WaitContext(t, t.Context()).Done():
		t.Fatal("cancelled bootstrap did not join")
	}
	view, err := ops.ReadSpritePool(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Members) != 1 || view.Members[0].State != "deleting" || len(provider.deleted) != 0 {
		t.Fatalf("cancelled lifecycle=%+v deleted=%d", view.Members, len(provider.deleted))
	}
	provider.fail = ""
	if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
		t.Fatal(err)
	}
	if len(provider.deleted) != 0 {
		t.Fatalf("reconciler auto-deleted cancelled member: %v", provider.deleted)
	}
	view, err = ops.ReadSpritePool(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Members) != 1 || view.Members[0].State != "deleting" {
		t.Fatalf("reconciler mutated previously queued deleting member: %+v", view.Members)
	}
}

func TestSpritePoolDeletionBoundaries(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, change string
		managed      bool
	}{
		{"active host lease survives", "busy", false},
		{"updated floor is preserved", "floor", false},
		{"idle threshold is respected", "recent", false},
		{"expired interrupted bootstrap never calls provider DELETE", "expired", false},
		{"token from another provider organization never deletes members", "organization", false},
		{"project host lease survives desired zero", "busy", true},
		{"updated project desired count is preserved", "floor", true},
		{"lower shared ceiling preserves project members", "busy ceiling", true},
		{"direct DeletePoolSprite is forbidden", "retiring", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, scope, provider, ops := newSpritePoolFixture(t, "")
			if test.managed {
				setSpriteAllocationFixture(t, f, 2, 0)
			}
			if err := ops.ScaleSpritePool(t.Context(), scope, true); err != nil {
				t.Fatal(err)
			}
			setSpriteIssuesArchived(t, f, true)
			setSpriteMembersIdleSince(t, f, f.Hub.Config.Clock().Add(-time.Hour))
			if test.managed && test.change != "busy ceiling" && test.change != "retiring" {
				setSpriteAllocationFixture(t, f, 0, 1)
			}
			switch test.change {
			case "busy", "busy ceiling":
				if test.change == "busy ceiling" {
					spriteFixtureExec(t, f, `UPDATE organization_sprite_pools SET max_runners=0 WHERE organization_id=$1`, scope.Organization)
				}
				now := f.Hub.Config.Clock()
				insertSpriteLeaseFixture(t, f, "lease-busy", "session-busy", "", now, now.Add(time.Hour))
			case "floor":
				if test.managed {
					setSpriteAllocationFixture(t, f, 1, 2)
					break
				}
				spriteFixtureExec(t, f, `UPDATE organization_sprite_pools SET min_runners=1 WHERE organization_id=$1`, scope.Organization)
			case "recent":
				setSpriteMembersIdleSince(t, f, f.Hub.Config.Clock())
			case "expired":
				spriteFixtureExec(t, f, `UPDATE runner_sprite_memberships SET state='bootstrapping' WHERE organization_id=$1`, scope.Organization)
				spriteFixtureExec(t, f, `UPDATE runner_enrollments SET created_at=LEAST(created_at,$1::timestamptz-interval '1 hour'),expires_at=$1 WHERE organization_id=$2 AND id IN (SELECT enrollment_id FROM runner_sprite_memberships WHERE organization_id=$2)`, f.Hub.Config.Clock().Add(-time.Minute), scope.Organization)
			case "organization":
				spriteFixtureExec(t, f, `UPDATE organization_secrets SET organization_slug='another-org' WHERE organization_id=$1`, scope.Organization)
			case "retiring":
				spriteFixtureExec(t, f, `UPDATE organization_sprite_pools SET max_runners=1 WHERE organization_id=$1`, scope.Organization)
				view, err := ops.ReadSpritePool(t.Context(), scope)
				if err != nil {
					t.Fatal(err)
				}
				spriteFixtureExec(t, f, `UPDATE runner_sprite_memberships SET state='deleting' WHERE organization_id=$1 AND name=$2`, scope.Organization, view.Members[0].Name)
				if err := ops.DeletePoolSprite(t.Context(), scope, view.Members[1]); !errors.Is(err, sprites.ErrDeleteForbidden) {
					t.Fatalf("DeletePoolSprite err=%v, want %v", err, sprites.ErrDeleteForbidden)
				}
				if len(provider.deleted) != 0 {
					t.Fatal("DeletePoolSprite issued provider DELETE")
				}
				return
			}
			if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
				t.Fatalf("scale error=%v", err)
			}
			if len(provider.deleted) != 0 {
				t.Fatalf("deleted=%d, want 0 (%v)", len(provider.deleted), provider.deleted)
			}
		})
	}
}

func TestSpriteNoAutomaticDeletion(t *testing.T) {
	t.Parallel()
	t.Run("2 to 0 count reduction preserves named Sprites enrollments and runner state", func(t *testing.T) {
		t.Parallel()
		f, scope, provider, ops := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, f, 2, 0)
		if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
			t.Fatal(err)
		}
		initial := projectSpriteMembers(t, f, ops, scope)
		if len(initial) != 2 {
			t.Fatalf("initial members=%d, want 2", len(initial))
		}
		setSpriteMembersIdleSince(t, f, f.Hub.Config.Clock().Add(-2*time.Hour))
		setSpriteAllocationFixture(t, f, 0, 1)
		for range 2 {
			if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
				t.Fatal(err)
			}
		}
		if len(provider.deleted) != 0 {
			t.Fatalf("2->0 issued provider DELETE: %v", provider.deleted)
		}
		preserved := projectSpriteMembers(t, f, ops, scope)
		if len(preserved) != 2 {
			t.Fatalf("preserved members=%d, want 2", len(preserved))
		}
		for i, member := range preserved {
			if member.Name != initial[i].Name || member.EnrollmentID != initial[i].EnrollmentID || member.State != "enrolled" {
				t.Fatalf("member %d mutated: got %+v, want %+v", i, member, initial[i])
			}
			identity, err := readSpriteRunnerIdentityFixture(t, f, member.RunnerID)
			if err != nil || identity.State != "active" {
				t.Fatalf("runner %s state=%q err=%v, want active", member.RunnerID, identity.State, err)
			}
			allowed, err := ops.SpriteAllocationRunnerAllowed(t.Context(), scope, member.RunnerID)
			if err != nil || allowed {
				t.Fatalf("desired=0 allowed=%t err=%v, want false", allowed, err)
			}
		}
		setSpriteAllocationFixture(t, f, 2, 2)
		if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
			t.Fatal(err)
		}
		if len(provider.created) != 2 || len(provider.deleted) != 0 {
			t.Fatalf("0->2 created=%d deleted=%d, want 2/0", len(provider.created), len(provider.deleted))
		}
	})

	t.Run("reconcile never finalizes previously queued deleting rows or deletes on 404", func(t *testing.T) {
		t.Parallel()
		f, scope, provider, ops := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, f, 1, 0)
		if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
			t.Fatal(err)
		}
		member := projectSpriteMembers(t, f, ops, scope)[0]
		spriteFixtureExec(t, f, `UPDATE runner_sprite_memberships SET state='deleting' WHERE organization_id=$1 AND name=$2`, scope.Organization, member.Name)
		provider.deleteStatus = http.StatusNotFound
		for range 2 {
			if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
				t.Fatal(err)
			}
		}
		if len(provider.deleted) != 0 {
			t.Fatalf("reconcile issued provider DELETE for queued deleting row: %v", provider.deleted)
		}
		view, err := ops.ReadSpritePool(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		var queued *projectops.SpritePoolMember
		for i := range view.Members {
			if view.Members[i].Name == member.Name {
				queued = &view.Members[i]
				break
			}
		}
		if queued == nil || queued.State != "deleting" {
			t.Fatalf("queued deleting row transitioned unexpectedly: %+v", queued)
		}
		identity, err := readSpriteRunnerIdentityFixture(t, f, member.RunnerID)
		if err != nil || identity.State != "active" {
			t.Fatalf("runner identity revoked or drained: state=%q err=%v", identity.State, err)
		}
	})

	t.Run("auth boundary denies nonhuman and implicit deletion calls", func(t *testing.T) {
		t.Parallel()
		f, scope, provider, ops := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, f, 1, 0)
		if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
			t.Fatal(err)
		}
		member := projectSpriteMembers(t, f, ops, scope)[0]
		for _, caller := range []struct {
			name  string
			scope hubscope.NativeScope
		}{
			{"controller", scope},
			{"api key", hubscope.NativeScope{Organization: scope.Organization, Project: scope.Project, Credential: hubapi.APICredential{ID: "key_1", HostedKeyKind: "api_key"}}},
			{"mcp key", hubscope.NativeScope{Organization: scope.Organization, Project: scope.Project, Credential: hubapi.APICredential{ID: "mcp_1", HostedKeyKind: "mcp"}}},
			{"agent", hubscope.NativeScope{Organization: scope.Organization, Project: scope.Project, Credential: hubapi.APICredential{ID: "agent_1", Agent: "worker-agent"}}},
			{"runner", hubscope.NativeScope{Organization: scope.Organization, Project: scope.Project, Credential: hubapi.APICredential{ID: "run_1", Runner: runnerauth.Identity{Binding: runnerauth.Binding{RunnerID: member.RunnerID}}}}},
		} {
			err := ops.DeletePoolSprite(t.Context(), caller.scope, member)
			if !errors.Is(err, sprites.ErrDeleteForbidden) {
				t.Fatalf("%s: err=%v, want %v", caller.name, err, sprites.ErrDeleteForbidden)
			}
		}
		if len(provider.deleted) != 0 {
			t.Fatalf("forbidden callers issued provider DELETE: %v", provider.deleted)
		}
		after := projectSpriteMembers(t, f, ops, scope)
		if len(after) != 1 || after[0].State != "enrolled" {
			t.Fatalf("member mutated after forbidden delete: %+v", after)
		}
	})
}

func spriteFixtureExec(t *testing.T, f hubfixture.Native, query string, args ...any) {
	t.Helper()
	if _, err := f.Hub.Admin.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func setSpriteIssuesArchived(t *testing.T, f hubfixture.Native, archived bool) {
	t.Helper()
	rows, err := f.Hub.Admin.QueryContext(t.Context(), `SELECT id FROM issues WHERE organization_id=$1 AND project_id=$2 ORDER BY id`, f.Project.OrganizationID, f.Project.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		spriteFixtureExec(t, f, `UPDATE issues SET archived=$1 WHERE organization_id=$2 AND project_id=$3 AND id=$4`, archived, f.Project.OrganizationID, f.Project.ID, id)
	}
}

func setSpriteMembersIdleSince(t *testing.T, f hubfixture.Native, at time.Time) {
	t.Helper()
	rows, err := f.Hub.Admin.QueryContext(t.Context(), `SELECT name FROM runner_sprite_memberships WHERE organization_id=$1 ORDER BY name`, f.Project.OrganizationID)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		spriteFixtureExec(t, f, `UPDATE runner_sprite_memberships SET idle_since=$1 WHERE organization_id=$2 AND name=$3`, at, f.Project.OrganizationID, name)
	}
}

func insertSpriteLeaseFixture(t *testing.T, f hubfixture.Native, lease, session, runner string, acquired, expires time.Time) {
	t.Helper()
	if !expires.After(acquired) {
		acquired = expires.Add(-time.Hour)
	}
	query := `INSERT INTO leases(organization_id,lease_id,issue_id,machine_id,session_id,work_item_revision,acquired_at,renewed_at,expires_at)
SELECT i.organization_id,$1::text,i.id,r.machine_id,$2::text,i.revision,$3::timestamptz,$3::timestamptz,$4::timestamptz
FROM issues i JOIN runner_identities r ON r.organization_id=i.organization_id
WHERE i.organization_id=$5 AND i.project_id=$6`
	args := []any{lease, session, acquired, expires, f.Project.OrganizationID, f.Project.ID}
	if runner != "" {
		query += ` AND r.runner_id=$7`
		args = append(args, runner)
	}
	spriteFixtureExec(t, f, query+` LIMIT 1`, args...)
}

func createSpriteMemberFixture(t *testing.T, f hubfixture.Native, member runnerstore.SpriteMembership) {
	t.Helper()
	now := f.Hub.Config.Clock()
	member.OrganizationID, member.IdleSince, member.CreatedAt = f.Project.OrganizationID, now, now
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		return w.CreateRunnerSpriteMembership(t.Context(), member)
	})
}

func setSpriteAllocationFixture(t *testing.T, f hubfixture.Native, desired int, revision tracker.Revision) projectops.ProjectSpriteAllocation {
	t.Helper()
	scope := placementFixtureScope(t, f)
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		owner := w.(postgres.SpriteWriter)
		if _, err := owner.SpritePool(t.Context()); err != nil {
			return err
		}
		if err := w.LockWorkItemProject(t.Context(), scope.Project); err != nil {
			return err
		}
		row, err := owner.SpriteAllocation(t.Context(), scope.Project)
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if tracker.Revision(row.Revision) != revision {
			return hubapi.NativeConflict(tracker.Revision(row.Revision))
		}
		row.OrganizationID, row.ProjectID, row.DesiredCount, row.ConfiguredBy = scope.Organization, scope.Project, int32(desired), scope.Credential.ID
		if row.RequestedAt.IsZero() {
			row.RequestedAt = f.Hub.Config.Clock()
		}
		_, err = owner.PutSpriteAllocation(t.Context(), row, int64(revision))
		return err
	})
	result, err := readSpriteAllocationFixture(t, f, scope)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func readSpriteAllocationFixture(t *testing.T, f hubfixture.Native, scope hubscope.NativeScope) (projectops.ProjectSpriteAllocation, error) {
	t.Helper()
	return testSpriteOps(f.Hub).ReadProjectSpriteAllocation(t.Context(), scope)
}

func readSpriteRunnerFixture(t *testing.T, f hubfixture.Native, id string) (runnerauth.Runner, error) {
	t.Helper()
	var result runnerauth.Runner
	err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		owner, ok := r.(runnerstore.RoutingReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		now := f.Hub.Config.Clock()
		record, err := owner.RunnerRoutingRecord(t.Context(), id, now)
		if err != nil {
			return err
		}
		urgent, err := r.RunnerUrgentUpdate(t.Context())
		if err != nil {
			return err
		}
		result = testRunnerFromRoutingRecord(record, now, urgent)
		return nil
	})
	return result, err
}

func readSpriteRunnerIdentityFixture(t *testing.T, f hubfixture.Native, id string) (runnerstore.Identity, error) {
	t.Helper()
	var result runnerstore.Identity
	err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		result, err = r.RunnerIdentity(t.Context(), id)
		return err
	})
	return result, err
}

func setSpriteMemberChecks(t *testing.T, f hubfixture.Native, checks runnerauth.LocalChecks) {
	t.Helper()
	checks.ObservedAt = f.Hub.Config.Clock()
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		members, err := w.(postgres.SpriteReader).SpritePoolMembers(t.Context())
		if err != nil {
			return err
		}
		for _, member := range members {
			if member.AllocationProjectID != string(f.Project.ID) || member.RunnerID == "" {
				continue
			}
			if err := w.ReplaceRunnerLocalChecks(t.Context(), member.RunnerID, f.Project.ID, checks); err != nil {
				return err
			}
		}
		return nil
	})
}

func TestSpritePoolOperatorTools(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	adminMCP := hubfixture.MCP(t, f.Hub.Handler(), hubfixture.MCPPath(f.Project.OrganizationID), hubfixture.AdminToken)
	operatorMCP := hubfixture.MCP(t, f.Hub.Handler(), hubfixture.MCPPath(f.Project.OrganizationID), f.Token)
	callers := map[string]func(string, string, any) hubfixture.MCPReply{"admin": adminMCP, "operator": operatorMCP}
	project := string(f.Project.ID)
	for _, test := range []struct {
		name, caller, tool, arguments string
		wantErr                       error
		message                       string
		revision                      int64
		desired                       int
	}{
		{name: "organization pool read", caller: "admin", tool: operatortool.GetSpritePool, arguments: `{}`},
		{name: "operator cannot configure", caller: "operator", tool: operatortool.UpdateSpritePool, arguments: `{"project_id":"` + project + `","request_id":"operator","input":{"min_runners":0,"max_runners":0,"revision":0}}`, wantErr: operatortool.ErrAccessDenied},
		{name: "sandbox refused with reason", caller: "admin", tool: operatortool.UpdateSpritePool, arguments: `{"request_id":"sandbox","input":{"min_runners":0,"max_runners":0,"revision":0,"isolation_tier":"sandbox"}}`, message: sprites.SandboxUnavailableReason},
		{name: "configure organization pool", caller: "admin", tool: operatortool.UpdateSpritePool, arguments: `{"request_id":"configure","input":{"min_runners":0,"max_runners":0,"idle_seconds":600,"revision":0}}`, revision: 1},
		{name: "stale pool revision", caller: "admin", tool: operatortool.UpdateSpritePool, arguments: `{"request_id":"stale","input":{"min_runners":0,"max_runners":0,"revision":0}}`, wantErr: mutation.ErrConflict},
		{name: "project pool read", caller: "operator", tool: operatortool.GetSpritePool, arguments: `{"project_id":"` + project + `"}`, revision: 1},
		{name: "operator cannot allocate", caller: "operator", tool: operatortool.UpdateProjectSpriteAllocation, arguments: `{"project_id":"` + project + `","request_id":"operator","input":{"expected_revision":"0","desired_count":2}}`, wantErr: operatortool.ErrAccessDenied},
		{name: "allocate project Sprites", caller: "admin", tool: operatortool.UpdateProjectSpriteAllocation, arguments: `{"project_id":"` + project + `","request_id":"allocate","input":{"expected_revision":"0","desired_count":2}}`, revision: 1, desired: 2},
		{name: "project allocation read", caller: "operator", tool: operatortool.GetProjectSpriteAllocation, arguments: `{"project_id":"` + project + `"}`, revision: 1, desired: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			var args map[string]any
			if err := json.Unmarshal([]byte(test.arguments), &args); err != nil {
				t.Fatal(err)
			}
			reply := callers[test.caller]("tools/call", test.tool, args)
			if test.wantErr != nil || test.message != "" {
				raw := hubfixture.MCPData(t, reply, true)
				if test.wantErr != nil && !strings.Contains(string(reply.Result), test.wantErr.Error()) {
					t.Fatalf("refusal = %s, want %q", reply.Result, test.wantErr.Error())
				}
				if test.message != "" && !strings.Contains(string(raw), test.message) {
					t.Fatalf("refusal = %s, want %q", raw, test.message)
				}
				return
			}
			raw := hubfixture.MCPData(t, reply, false)
			if test.tool == operatortool.UpdateSpritePool || test.tool == operatortool.UpdateProjectSpriteAllocation {
				var action chatpkg.Action
				if err := json.Unmarshal(raw, &action); err != nil || action.Status != chatpkg.ActionSucceeded {
					t.Fatalf("action = %s, %v", raw, err)
				}
				raw = json.RawMessage(action.Result)
			} else {
				var page struct {
					Data json.RawMessage `json:"data"`
				}
				if err := json.Unmarshal(raw, &page); err != nil {
					t.Fatal(err)
				}
				raw = page.Data
			}
			var got struct {
				Revision     json.Number `json:"revision"`
				DesiredCount int         `json:"desired_count"`
				IdleSeconds  int         `json:"idle_seconds"`
				Members      []any       `json:"members"`
			}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if got.Revision.String() != strconv.FormatInt(test.revision, 10) || got.DesiredCount != test.desired {
				t.Fatalf("%s = %s", test.tool, raw)
			}
			if test.tool == operatortool.GetSpritePool && test.revision == 1 && (got.IdleSeconds != 600 || got.Members == nil) {
				t.Fatalf("pool read did not return the saved settings view: %s", raw)
			}
		})
	}
	var browser projectops.SpritePoolView
	hubfixture.Decode(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, f.Base+"/sprite-pool", hubfixture.AdminToken, nil), &browser)
	if browser.Revision != 1 || browser.IdleSeconds != 600 {
		t.Fatalf("Settings view after MCP update = %+v", browser.PoolSettings)
	}
}

func TestProjectSpriteAllocationLifecycle(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"oldest", "project ID tie"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			f, scope, provider, ops := newSpritePoolFixture(t, "")
			later := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "later")
			setSpriteAllocationFixture(t, f, 3, 0)
			setSpriteAllocationFixture(t, later, 3, 0)
			first, second := f, later
			if order == "oldest" {
				spriteFixtureExec(t, f, `UPDATE project_sprite_allocations SET requested_at=$1 WHERE organization_id=$2 AND project_id=$3`, f.Hub.Config.Clock().Add(-time.Hour), scope.Organization, later.Project.ID)
				first, second = later, f
			} else {
				spriteFixtureExec(t, f, `UPDATE project_sprite_allocations SET requested_at=$1 WHERE organization_id=$2`, f.Hub.Config.Clock(), scope.Organization)
				if later.Project.ID < f.Project.ID {
					first, second = later, f
				}
			}
			if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
				t.Fatal(err)
			}
			read := func(project hubfixture.Native) projectops.ProjectSpriteAllocation {
				t.Helper()
				allocation, err := readSpriteAllocationFixture(t, f, hubscope.NativeScope{Organization: scope.Organization, Project: project.Project.ID})
				if err != nil {
					t.Fatal(err)
				}
				return allocation
			}
			if a, b := read(first), read(second); a.AllocatedCount != 2 || a.Shortfall != 1 || b.AllocatedCount != 0 || b.Shortfall != 3 {
				t.Fatalf("first=%+v second=%+v", a, b)
			}
			if len(provider.created) != 2 {
				t.Fatalf("created=%d", len(provider.created))
			}
			setSpriteMemberChecks(t, first, spriteMemberReady)
			for _, runner := range provider.runners {
				for _, project := range []hubfixture.Native{first, second} {
					allowed, err := ops.SpriteAllocationRunnerAllowed(t.Context(), hubscope.NativeScope{Organization: scope.Organization, Project: project.Project.ID}, runner.RunnerID)
					if err != nil || allowed != (project.Project.ID == first.Project.ID) {
						t.Fatalf("claim project=%s allowed=%t err=%v", project.Project.ID, allowed, err)
					}
				}
				identity, err := readSpriteRunnerIdentityFixture(t, f, runner.RunnerID)
				if err != nil || identity.Scope != "projects" {
					t.Fatalf("runner scope=%s err=%v", identity.Scope, err)
				}
			}
			setSpriteAllocationFixture(t, first, 1, 1)
			setSpriteMembersIdleSince(t, f, f.Hub.Config.Clock().Add(-time.Hour))
			if err := ops.ScaleSpritePool(t.Context(), scope, true); err != nil {
				t.Fatal(err)
			}
			if a, b := read(first), read(second); a.AllocatedCount != 2 || b.AllocatedCount != 0 || b.Shortfall != 3 {
				t.Fatalf("after lowering first desired count first=%+v second=%+v", a, b)
			}
			if len(provider.created) != 2 || len(provider.deleted) != 0 {
				t.Fatalf("created=%d deleted=%d", len(provider.created), len(provider.deleted))
			}
			spriteFixtureExec(t, f, `UPDATE organization_sprite_pools SET max_runners=1 WHERE organization_id=$1`, scope.Organization)
			setSpriteMembersIdleSince(t, f, f.Hub.Config.Clock().Add(-time.Hour))
			if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
				t.Fatal(err)
			}
			if a, b := read(first), read(second); a.AllocatedCount != 2 || b.AllocatedCount != 0 || b.Shortfall != 3 || a.DesiredCount != 1 || b.DesiredCount != 3 {
				t.Fatalf("lowered shared ceiling first=%+v second=%+v", a, b)
			}
			if len(provider.created) != 2 || len(provider.deleted) != 0 {
				t.Fatalf("lowered ceiling created=%d deleted=%d", len(provider.created), len(provider.deleted))
			}
		})
	}
}

func TestProjectSpriteBudgetSelection(t *testing.T) {
	t.Parallel()
	for _, managed := range []bool{true, false} {
		name := "eligible organization demand"
		if managed {
			name = "eligible project request"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, scope, provider, ops := newSpritePoolFixture(t, "")
			later := hubfixture.NewNative(t, f.Hub, f.Project.OrganizationID, "later")
			setSpriteAllocationFixture(t, f, 2, 0)
			placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
				return w.SetBillingMonthlyPolicy(t.Context(), billingstore.MonthlyPolicy{
					OrganizationID: scope.Organization,
					ProjectID:      f.Project.ID,
					Policy:         budget.MonthlyPolicy{Enabled: true, Mode: budget.HardStop, SpriteMicros: new(int64)},
					UpdatedAt:      f.Hub.Config.Clock(),
				}, 0)
			})
			if managed {
				setSpriteAllocationFixture(t, later, 2, 0)
			} else {
				hubfixture.ApprovePolicy(t, f.Hub, later.Base+"/policy", hubfixture.Policy())
				later.Create(t, "later first")
				later.Create(t, "later second")
			}
			spriteFixtureExec(t, f, `UPDATE project_sprite_allocations SET requested_at=$1 WHERE organization_id=$2 AND project_id=$3`, f.Hub.Config.Clock().Add(-time.Hour), scope.Organization, f.Project.ID)
			if err := ops.ScaleSpritePool(t.Context(), scope, true); err != nil {
				t.Fatal(err)
			}
			oldest, err := readSpriteAllocationFixture(t, f, scope)
			if err != nil || oldest.AllocatedCount != 0 || oldest.Shortfall != 2 {
				t.Fatalf("budget-blocked allocation=%+v err=%v", oldest, err)
			}
			view, err := ops.ReadSpritePoolController(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			owner := tracker.ProjectID("")
			if managed {
				owner = later.Project.ID
			}
			for _, member := range view.Members {
				if member.AllocationProjectID != owner {
					t.Fatalf("member allocated to %q, want %q", member.AllocationProjectID, owner)
				}
			}
			if len(provider.created) != 2 || len(provider.deleted) != 0 {
				t.Fatalf("created=%d deleted=%d", len(provider.created), len(provider.deleted))
			}
		})
	}
}

func TestProjectSpriteConcurrentReservations(t *testing.T) {
	f, scope, provider, ops := newSpritePoolFixture(t, "")
	setSpriteAllocationFixture(t, f, 4, 0)
	spriteFixtureExec(t, f, `UPDATE organization_sprite_pools SET max_runners=1 WHERE organization_id=$1`, scope.Organization)
	start := make(chan struct{})
	results := make(chan error, 4)
	for range 4 {
		go func() { <-start; results <- ops.ScaleSpritePool(t.Context(), scope, true) }()
	}
	close(start)
	for range 4 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if len(provider.created) != 1 {
		t.Fatalf("concurrent reservations created %d", len(provider.created))
	}
	allocation := setSpriteAllocationFixture(t, f, 0, 1)
	if allocation.AllocatedCount != 1 || allocation.DesiredCount != 0 {
		t.Fatalf("allocation=%+v", allocation)
	}
	for _, runner := range provider.runners {
		allowed, err := ops.SpriteAllocationRunnerAllowed(t.Context(), scope, runner.RunnerID)
		if err != nil || allowed {
			t.Fatalf("desired zero allowed=%t err=%v", allowed, err)
		}
	}
}

func TestProjectSpriteAllocationLimits(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                                              string
		organizationMembers, providerLimit, wantAllocated int
	}{
		{"organization allocations retain the shared ceiling", 2, 0, 1},
		{"reported provider limit includes every reservation", 0, 2, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, scope, provider, ops := newSpritePoolFixture(t, "")
			spriteFixtureExec(t, f, `UPDATE organization_sprite_pools SET min_runners=$1,max_runners=3 WHERE organization_id=$2`, test.organizationMembers, scope.Organization)
			if test.organizationMembers > 0 {
				if err := ops.ScaleSpritePool(t.Context(), scope, true); err != nil {
					t.Fatal(err)
				}
			}
			var manual hubfixture.Runner
			if test.providerLimit > 0 {
				manual = placementFixtureRunner(t, f, "manual-sprite", "sprite", true, test.providerLimit, "gpt-6.1-sol")
			}
			setSpriteAllocationFixture(t, f, 4, 0)
			if err := ops.ScaleSpritePool(t.Context(), scope, true); err != nil {
				t.Fatal(err)
			}
			allocation, err := readSpriteAllocationFixture(t, f, scope)
			if err != nil || allocation.AllocatedCount != test.wantAllocated || allocation.Shortfall != 4-test.wantAllocated {
				t.Fatalf("allocation=%+v err=%v", allocation, err)
			}
			view, err := ops.ReadSpritePool(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			organizationCount := 0
			for _, member := range view.Members {
				if member.AllocationProjectID == "" && member.State != "deleted" {
					organizationCount++
				}
			}
			if organizationCount != test.organizationMembers {
				t.Fatalf("organization allocation changed to %d", organizationCount)
			}
			if test.providerLimit > 0 {
				allowed, err := ops.SpriteAllocationRunnerAllowed(t.Context(), scope, manual.Binding.RunnerID)
				if err != nil || !allowed {
					t.Fatalf("manual runner allowed=%t err=%v", allowed, err)
				}
			}
			if len(provider.deleted) != 0 {
				t.Fatal("scaling a project retired a different allocation")
			}
		})
	}
}

func TestHostedProjectSpriteAllocationAuthority(t *testing.T) {
	t.Parallel()
	h, project, _ := hubfixture.OpenHostedSecurity(t)
	organization := h.Primary
	owner := h.User(t, "owner", "owner", "owner@example.test", "write", "")
	if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		member, err := w.AccessMember(t.Context(), owner.Identity.Subject)
		if err != nil {
			return err
		}
		_, err = w.(postgres.SpriteWriter).PutSpritePool(t.Context(), postgres.SpritePool{OrganizationID: organization, MaxRunners: 2, IdleSeconds: 300, ConfiguredBy: member.PrincipalID, IsolationTier: "native-trusted", PlacementMode: "blended"}, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodPut, "/api/v2/organizations/"+string(organization)+"/projects/"+string(project)+"/sprite-pool/allocation", map[string]any{"idempotency_key": "allocate", "expected_revision": "0", "desired_count": 2}), http.StatusOK)
	scope := hubscope.NativeScope{Organization: organization, Project: project}
	ops := testSpriteOps(h.Hub)
	authority := func() (bool, error) {
		var allowed bool
		err := h.Repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			allowed, err = ops.ProjectSpriteAllocationAuthority(t.Context(), r, scope)
			return err
		})
		return allowed, err
	}
	allowed, err := authority()
	if err != nil || !allowed {
		t.Fatalf("configuring owner allowed=%t err=%v", allowed, err)
	}
	if _, err := h.Admin.ExecContext(t.Context(), `UPDATE hosted_members SET role='member' WHERE organization_id=$1 AND user_id=$2 AND $3::text<>''`, organization, owner.Identity.Subject, project); err != nil {
		t.Fatal(err)
	}
	allowed, err = authority()
	if err != nil || allowed {
		t.Fatalf("demoted configuring owner allowed=%t err=%v", allowed, err)
	}
}

func projectSpriteMembers(t *testing.T, f hubfixture.Native, ops *projectops.SpriteService, scope hubscope.NativeScope) []projectops.SpritePoolMember {
	t.Helper()
	view, err := ops.ReadSpritePool(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := ops.DescribeSpritePoolMembers(t.Context(), scope, view.Members); err != nil {
		t.Fatal(err)
	}
	var members []projectops.SpritePoolMember
	for _, member := range view.Members {
		if member.AllocationProjectID == f.Project.ID && member.State != "deleted" {
			members = append(members, member)
		}
	}
	return members
}

func TestProjectSpriteScaleSequence(t *testing.T) {
	t.Parallel()
	f, scope, provider, ops := newSpritePoolFixture(t, "")
	spriteFixtureExec(t, f, `UPDATE organization_sprite_pools SET max_runners=3 WHERE organization_id=$1`, scope.Organization)
	revision := tracker.Revision(0)
	for _, step := range []struct{ desired, members, created int }{{1, 1, 1}, {3, 3, 3}, {1, 3, 3}, {0, 3, 3}, {2, 3, 3}} {
		revision = setSpriteAllocationFixture(t, f, step.desired, revision).Revision
		if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
			t.Fatal(err)
		}
		members := projectSpriteMembers(t, f, ops, scope)
		for _, member := range members {
			if member.State != "enrolled" || member.Status != "awaiting_setup" {
				t.Fatalf("desired %d left member %+v", step.desired, member)
			}
		}
		if len(members) != step.members || len(provider.created) != step.created || len(provider.deleted) != 0 {
			t.Fatalf("desired %d: members=%d created=%d deleted=%d", step.desired, len(members), len(provider.created), len(provider.deleted))
		}
	}
	seen := map[string]bool{}
	for _, name := range provider.created {
		if seen[name] {
			t.Fatalf("duplicate member %s", name)
		}
		seen[name] = true
	}
}

func TestProjectSpriteLateProvisioning(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		stage      string
		checkpoint int
	}{
		{"registered", 0},
		{"checkpoint", 1},
	} {
		t.Run(test.stage, func(t *testing.T) {
			t.Parallel()
			f, scope, provider, ops := newSpritePoolFixture(t, "")
			setSpriteAllocationFixture(t, f, 1, 0)
			provider.stage = func(stage string) {
				if stage == test.stage {
					setSpriteAllocationFixture(t, f, 0, 1)
				}
			}
			if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
				t.Fatal(err)
			}
			provider.stage = nil
			if len(provider.created) != 1 || len(provider.deleted) != 0 || provider.checkpoint != test.checkpoint || len(provider.runners) != 1 {
				t.Fatalf("created=%d deleted=%d checkpoint=%d runners=%d", len(provider.created), len(provider.deleted), provider.checkpoint, len(provider.runners))
			}
			if members := projectSpriteMembers(t, f, ops, scope); len(members) != 1 || members[0].State != "deleting" {
				t.Fatalf("late completion state=%+v", members)
			}
			setSpriteAllocationFixture(t, f, 1, 2)
			setSpriteMemberChecks(t, f, spriteMemberReady)
			allowed, err := ops.SpriteAllocationRunnerAllowed(t.Context(), scope, provider.runners[0].RunnerID)
			if err != nil || allowed {
				t.Fatalf("late member allowed=%t err=%v", allowed, err)
			}
			allocation, err := readSpriteAllocationFixture(t, f, scope)
			if err != nil || allocation.ProvisionFailures != 0 {
				t.Fatalf("stale reservation counted as failure: %+v err=%v", allocation, err)
			}
		})
	}
}

func TestProjectSpriteDrain(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		expired bool
		retire  func(t *testing.T, f hubfixture.Native, runner string)
	}{
		{name: "active work publishes before deletion", retire: func(t *testing.T, f hubfixture.Native, _ string) {
			spriteFixtureExec(t, f, `UPDATE leases SET released_at=$1 WHERE organization_id=$2 AND lease_id='lease-drain'`, f.Hub.Config.Clock(), f.Project.OrganizationID)
		}},
		{name: "expired lease on an offline member waits for audited retirement", expired: true, retire: func(t *testing.T, f hubfixture.Native, runner string) {
			response := hubfixture.Request(t, f.Hub.Handler(), http.MethodDelete, "/api/v2/organizations/"+string(f.Project.OrganizationID)+"/runners/"+runner, hubfixture.AdminToken, nil)
			hubfixture.RequireStatus(t, response, http.StatusNoContent)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, scope, provider, ops := newSpritePoolFixture(t, "")
			setSpriteAllocationFixture(t, f, 1, 0)
			if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
				t.Fatal(err)
			}
			setSpriteMemberChecks(t, f, spriteMemberReady)
			member := projectSpriteMembers(t, f, ops, scope)[0]
			now := f.Hub.Config.Clock()
			expires := now.Add(time.Hour)
			if test.expired {
				expires = now.Add(-time.Hour)
				placementFixtureHeartbeat(t, f, member.RunnerID, now.Add(-time.Hour))
			}
			insertSpriteLeaseFixture(t, f, "lease-drain", "session-drain", member.RunnerID, now, expires)
			placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
				return w.AssignRunnerLease(t.Context(), runnerstore.LeaseAssignment{OrganizationID: scope.Organization, LeaseID: "lease-drain", RunnerID: member.RunnerID, AssignedAt: now})
			})
			setSpriteAllocationFixture(t, f, 0, 1)
			for range 2 {
				if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
					t.Fatal(err)
				}
			}
			members := projectSpriteMembers(t, f, ops, scope)
			if len(members) != 1 || members[0].State != "enrolled" || len(provider.deleted) != 0 {
				t.Fatalf("desired zero mutated member=%+v deleted=%d", members, len(provider.deleted))
			}
			identity, err := readSpriteRunnerIdentityFixture(t, f, member.RunnerID)
			if err != nil || identity.State != "active" {
				t.Fatalf("runner state=%q err=%v", identity.State, err)
			}
			test.retire(t, f, member.RunnerID)
			if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
				t.Fatal(err)
			}
			if len(provider.deleted) != 0 {
				t.Fatalf("after recovery auto-deleted member: deleted=%v", provider.deleted)
			}
		})
	}
}

func TestProjectSpriteProvisioningRecovery(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		rewrite bool
	}{
		{"failed provisioning keeps making progress", false},
		{"a rewrite during an attempt preserves current failures", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, scope, provider, ops := newSpritePoolFixture(t, "bootstrap")
			allocation := setSpriteAllocationFixture(t, f, 1, 0)
			if test.rewrite {
				var rewrite sync.Once
				provider.stage = func(stage string) {
					if stage == "exec" {
						rewrite.Do(func() { setSpriteAllocationFixture(t, f, 1, allocation.Revision) })
					}
				}
				_ = ops.ScaleSpritePool(t.Context(), scope, false)
				provider.stage = nil
				rewritten, err := readSpriteAllocationFixture(t, f, scope)
				if err != nil || rewritten.Revision != 2 || rewritten.ProvisionFailures != 0 {
					t.Fatalf("old attempt charged the rewritten request: %+v err=%v", rewritten, err)
				}
			}
			for range 5 {
				_ = ops.ScaleSpritePool(t.Context(), scope, false)
			}
			provider.fail = ""
			if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
				t.Fatal(err)
			}
			wantFailures := 1
			if test.rewrite {
				wantFailures = 0
			}
			held, err := readSpriteAllocationFixture(t, f, scope)
			if err != nil || held.ProvisionFailures != wantFailures || held.Shortfall != 0 || len(provider.created) != 1 || len(provider.deleted) != 0 {
				t.Fatalf("allocation=%+v created=%d deleted=%d err=%v", held, len(provider.created), len(provider.deleted), err)
			}
			members := projectSpriteMembers(t, f, ops, scope)
			if len(members) != 1 || members[0].State != "deleting" {
				t.Fatalf("failed reservation was mutated or duplicated: %+v", members)
			}
		})
	}
	t.Run("Hub restart releases an interrupted reservation", func(t *testing.T) {
		t.Parallel()
		f, scope, provider, ops := newSpritePoolFixture(t, "")
		setSpriteAllocationFixture(t, f, 1, 0)
		if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
			t.Fatal(err)
		}
		interrupted := projectSpriteMembers(t, f, ops, scope)[0]
		spriteFixtureExec(t, f, `UPDATE runner_sprite_memberships SET state='bootstrapping' WHERE organization_id=$1 AND name=$2`, scope.Organization, interrupted.Name)
		spriteFixtureExec(t, f, `UPDATE runner_enrollments SET created_at=LEAST(created_at,$1::timestamptz-interval '1 hour'),expires_at=$1 WHERE organization_id=$2 AND id=$3`, f.Hub.Config.Clock().Add(-time.Minute), scope.Organization, interrupted.EnrollmentID)
		if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
			t.Fatal(err)
		}
		members := projectSpriteMembers(t, f, ops, scope)
		if len(members) != 1 || members[0].Name != interrupted.Name || members[0].State != "deleting" || len(provider.created) != 1 || len(provider.deleted) != 0 {
			t.Fatalf("members=%+v created=%v deleted=%v", members, provider.created, provider.deleted)
		}
		allocation, err := readSpriteAllocationFixture(t, f, scope)
		if err != nil || allocation.ProvisionFailures != 1 {
			t.Fatalf("allocation=%+v err=%v", allocation, err)
		}
	})
}

func TestProjectSpriteLoginReadiness(t *testing.T) {
	t.Parallel()
	commitSigningProblem := runnerauth.Problem{
		Code:    "settings_invalid",
		Check:   "commit_signing",
		Message: "Commit signing unavailable; runner commits are unsigned.",
		FixHint: "Restore a signing key usable without pinentry; startup-unavailable signing requires a runner restart.",
	}
	for _, test := range []struct {
		name               string
		checks             *runnerauth.LocalChecks
		backendIDs         []string
		problems           []runnerauth.Problem
		tags               []string
		remoteCheckStatus  string
		remoteCheckFailure string
		unallocated        bool
		heartbeatAgo       time.Duration
		wakeFailed         bool
		allowed            bool
		status             string
		steps              []projectops.SpriteLoginStep
		afterChecks        *runnerauth.LocalChecks
		afterStatus        string
		afterSteps         []projectops.SpriteLoginStep
	}{
		{name: "no setup observation withholds unknown provider and GitHub commands", status: "awaiting_setup"},
		{name: "unobserved isolation IDs cannot identify the provider kind", backendIDs: []string{"design", "codex"}, status: "awaiting_setup"},
		{name: "missing Claude executable with failed sign-in", checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"claude_code"}, BackendSignIn: []runnerauth.BackendSignIn{{ID: "design", Kind: "claude_code", Status: runnerauth.BackendSignInFailed}}}, problems: []runnerauth.Problem{{Code: "backend_missing", Subject: "design", Check: "claude --version", FixHint: "Install the Claude CLI.", Message: "A configured agent backend is unavailable.", FixCommand: "npm install -g @anthropic-ai/claude-code"}}, status: "awaiting_setup", steps: []projectops.SpriteLoginStep{{Check: "provider_cli", Command: "npm install -g @anthropic-ai/claude-code"}}, afterChecks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"claude_code"}, BackendSignIn: []runnerauth.BackendSignIn{{ID: "design", Kind: "claude_code", Status: runnerauth.BackendSignInFailed}}}, afterStatus: "awaiting_login", afterSteps: []projectops.SpriteLoginStep{{Check: "provider", Command: "detent hub runner login design"}}},
		{name: "legacy failed provider check with missing CLI cannot identify a login", checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"claude_code"}}, problems: []runnerauth.Problem{{Code: "backend_missing", Subject: "design", Check: "claude --version", FixHint: "Install the Claude CLI.", Message: "A configured agent backend is unavailable."}}, status: "awaiting_setup"},
		{name: "legacy failed provider check with multiple providers withholds guessed logins", checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"codex", "claude_code"}}, status: "awaiting_setup"},
		{name: "provider sign-in pending", checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"claude_code"}}, status: "awaiting_login", steps: []projectops.SpriteLoginStep{{Check: "provider", Command: "claude auth login"}}},
		{name: "mixed signed-in Codex and timed-out Claude probe produces no login instruction", checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "pending", ProviderKinds: []string{"codex", "claude_code"}, BackendSignIn: []runnerauth.BackendSignIn{{ID: "codex", Kind: "codex", Status: runnerauth.BackendSignedIn}, {ID: "claude", Kind: "claude_code", Status: runnerauth.BackendSignInUnknown}}}, allowed: true, status: "awaiting_setup"},
		{name: "retained Codex sign-in problem with signed-in Codex and failed Claude leaves only Claude login", checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"codex", "claude_code"}, BackendSignIn: []runnerauth.BackendSignIn{{ID: "codex", Kind: "codex", Status: runnerauth.BackendSignedIn}, {ID: "claude", Kind: "claude_code", Status: runnerauth.BackendSignInFailed}}}, problems: []runnerauth.Problem{{Code: "backend_missing", Subject: "codex", Check: "codex login status", FixHint: "Sign in on this runner.", Message: "not signed in", FixCommand: "codex login --device-auth"}}, allowed: true, status: "awaiting_login", steps: []projectops.SpriteLoginStep{{Check: "provider", Command: "detent hub runner login claude"}}},
		{name: "antigravity sign-in pending with configured home", checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"antigravity"}, BackendSignIn: []runnerauth.BackendSignIn{{ID: "antigravity", Kind: "antigravity", Status: runnerauth.BackendSignInFailed, Home: "/var/tmp/detent-agy-home"}}}, status: "awaiting_login", steps: []projectops.SpriteLoginStep{{Check: "provider", Command: "detent hub runner login antigravity"}}},
		{name: "GitHub sign-in pending", checks: &runnerauth.LocalChecks{Checkout: "failed", CheckoutMessage: "authentication failed", CheckoutFix: "gh auth login --hostname github.com --git-protocol https", Doctor: "pending", Provider: "passed", ProviderKinds: []string{"codex"}}, status: "awaiting_login", steps: []projectops.SpriteLoginStep{{Check: "github", Command: "gh auth login --hostname github.com --git-protocol https"}, {Check: "github", Command: "gh auth setup-git"}}},
		{name: "GitHub clone timeout does not request sign-in", checks: &runnerauth.LocalChecks{Checkout: "failed", CheckoutMessage: "checkout timed out", CheckoutFix: "Repository checkout timed out; check repository size, network throughput and git server availability", Doctor: "pending", Provider: "passed", ProviderKinds: []string{"codex"}}, status: "awaiting_setup"},
		{name: "doctor failure after logins", checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "failed", Provider: "passed", ProviderKinds: []string{"codex"}}, status: "awaiting_setup"},
		{name: "verified logins", checks: &spriteMemberReady, allowed: true, status: "ready"},
		{name: "signing-only failure", checks: &spriteMemberReady, problems: []runnerauth.Problem{commitSigningProblem}, allowed: true, status: "awaiting_login", steps: []projectops.SpriteLoginStep{{Check: "signing", Command: signing.SetupSigningCommand}}},
		{name: "retained signing problem clears once SSH signing passes", checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", CommitSigning: "ssh", ProviderKinds: []string{"codex"}}, problems: []runnerauth.Problem{commitSigningProblem}, allowed: true, status: "ready"},
		{name: "login and signing both pending", checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"claude_code"}}, problems: []runnerauth.Problem{commitSigningProblem}, status: "awaiting_login", steps: []projectops.SpriteLoginStep{{Check: "provider", Command: "claude auth login"}, {Check: "signing", Command: signing.SetupSigningCommand}}},
		{name: "unallocated member with provider sign-in problem", unallocated: true, checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"codex"}, BackendSignIn: []runnerauth.BackendSignIn{{ID: "codex", Kind: "codex", Status: runnerauth.BackendSignInFailed}}}, status: "awaiting_login", steps: []projectops.SpriteLoginStep{{Check: "provider", Command: "detent hub runner login codex"}}},
		{name: "unallocated member with retained Codex sign-in problem, signed-in Codex and failed Claude leaves only Claude login", unallocated: true, checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"codex", "claude_code"}, BackendSignIn: []runnerauth.BackendSignIn{{ID: "codex", Kind: "codex", Status: runnerauth.BackendSignedIn}, {ID: "claude", Kind: "claude_code", Status: runnerauth.BackendSignInFailed}}}, problems: []runnerauth.Problem{{Code: "backend_missing", Subject: "codex", Check: "codex login status", FixHint: "Sign in on this runner.", Message: "not signed in", FixCommand: "codex login --device-auth"}}, status: "awaiting_login", steps: []projectops.SpriteLoginStep{{Check: "provider", Command: "detent hub runner login claude"}}},
		{name: "unallocated member with aggregate-only provider failure clears when provider passes", unallocated: true, checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"claude_code"}}, status: "awaiting_login", steps: []projectops.SpriteLoginStep{{Check: "provider", Command: "claude auth login"}}, afterChecks: &spriteMemberReady, afterStatus: "ready"},
		{name: "unallocated member with GitHub checkout authentication failure clears when checkout passes", unallocated: true, checks: &runnerauth.LocalChecks{Checkout: "failed", CheckoutMessage: "authentication failed", CheckoutFix: "gh auth login --hostname github.com --git-protocol https", Doctor: "passed", Provider: "passed", ProviderKinds: []string{"codex"}}, status: "awaiting_login", steps: []projectops.SpriteLoginStep{{Check: "github", Command: "gh auth login --hostname github.com --git-protocol https"}, {Check: "github", Command: "gh auth setup-git"}}, afterChecks: &spriteMemberReady, afterStatus: "ready"},
		{name: "unallocated member with missing Claude executable emits install command and clears when ready", unallocated: true, checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"claude_code"}, BackendSignIn: []runnerauth.BackendSignIn{{ID: "design", Kind: "claude_code", Status: runnerauth.BackendSignInFailed}}}, problems: []runnerauth.Problem{{Code: "backend_missing", Subject: "design", Check: "claude --version", FixHint: "Install the Claude CLI.", Message: "A configured agent backend is unavailable.", FixCommand: "npm install -g @anthropic-ai/claude-code"}}, status: "awaiting_setup", steps: []projectops.SpriteLoginStep{{Check: "provider_cli", Command: "npm install -g @anthropic-ai/claude-code"}}, afterChecks: &spriteMemberReady, afterStatus: "ready"},
		{name: "Pi backend without authentication status", checks: &runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "pending", ProviderKinds: []string{"pi_agent"}}, allowed: true, status: "ready"},
		{name: "verified sleeping member", checks: &spriteMemberReady, heartbeatAgo: time.Minute, allowed: true, status: "sleeping"},
		{name: "failed wake is unreachable", checks: &spriteMemberReady, heartbeatAgo: time.Minute, wakeFailed: true, allowed: true, status: "unreachable"},
		{
			name:              "check-worker serving active remote check job without logins",
			problems:          []runnerauth.Problem{{Code: "backend_missing", Subject: "native/antigravity", Message: "not signed in", Check: "agy", FixHint: "Sign in", FixCommand: "agy"}},
			remoteCheckStatus: tracker.RemoteCheckJobStatusRunning,
			status:            "ready",
		},
		{
			name:              "check-worker with completed remote check job sleeping",
			remoteCheckStatus: tracker.RemoteCheckJobStatusCompleted,
			heartbeatAgo:      time.Minute,
			status:            "sleeping",
		},
		{
			name:               "check-worker with instance-failed remote check job still awaits setup",
			remoteCheckStatus:  tracker.RemoteCheckJobStatusFailed,
			remoteCheckFailure: tracker.RemoteCheckFailureInstance,
			status:             "awaiting_setup",
		},
		{
			name:     "check-worker tagged remote_check without logins",
			problems: []runnerauth.Problem{{Code: "backend_missing", Subject: "native/antigravity", Message: "not signed in", Check: "agy", FixHint: "Sign in", FixCommand: "agy"}},
			tags:     []string{"remote_check"},
			status:   "ready",
		},
		{
			name:              "check-worker failed wake is unreachable",
			remoteCheckStatus: tracker.RemoteCheckJobStatusRunning,
			heartbeatAgo:      time.Minute,
			wakeFailed:        true,
			status:            "unreachable",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, scope, provider, ops := newSpritePoolFixture(t, "")
			setSpriteAllocationFixture(t, f, 1, 0)
			if err := ops.ScaleSpritePool(t.Context(), scope, false); err != nil {
				t.Fatal(err)
			}
			runner := provider.runners[0]
			if test.checks != nil || len(test.problems) > 0 || len(test.backendIDs) > 0 {
				body := map[string]any{"display_name": runner.DisplayName, "capacity": runner.Capacity, "version": runner.Version, "sprite_name": runner.SpriteName}
				if test.checks != nil {
					body["local_checks"] = test.checks
				}
				if len(test.backendIDs) > 0 {
					report := make(map[string][]string)
					for _, id := range test.backendIDs {
						report[string(scope.Project)+"/"+id] = []string{"native-trusted"}
					}
					body["backend_isolation"] = report
				}
				if len(test.problems) > 0 {
					body["problems"] = test.problems
				}
				response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/machines/"+string(runner.MachineID)+"/heartbeat", runner.Credential, body)
				hubfixture.RequireStatus(t, response, http.StatusOK)
			}
			if len(test.tags) > 0 {
				if err := f.Hub.Repository.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
					identity, err := w.RunnerIdentity(t.Context(), runner.RunnerID)
					if err != nil {
						return err
					}
					identity.Tags = test.tags
					return w.UpdateRunnerRouting(t.Context(), identity.Revision, identity)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if test.remoteCheckStatus != "" {
				spriteFixtureExec(t, f, `INSERT INTO remote_check_jobs (organization_id, project_id, job_id, idempotency_key, head_sha, command, status, claimed_by_runner_id, failure_attribution, attempt, max_attempts, created_at, updated_at) VALUES ($1, $2, 'chk_readiness', 'idem_readiness', 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'make pr-gate', $3, $4, $5, 1, 2, $6, $6)`, scope.Organization, scope.Project, test.remoteCheckStatus, runner.RunnerID, test.remoteCheckFailure, f.Hub.Config.Clock())
			}
			heartbeat := f.Hub.Config.Clock().Add(-test.heartbeatAgo)
			spriteFixtureExec(t, f, `UPDATE runner_identities SET last_heartbeat_at=$1 WHERE organization_id=$2 AND machine_id=$3`, heartbeat, scope.Organization, runner.MachineID)
			if test.wakeFailed {
				spriteFixtureExec(t, f, `UPDATE machines SET sprite_wake_failed_at=$1 WHERE organization_id=$2 AND id=$3`, heartbeat.Add(time.Second), scope.Organization, runner.MachineID)
			}
			if test.unallocated {
				spriteFixtureExec(t, f, `UPDATE runner_sprite_memberships SET allocation_project_id='' WHERE organization_id=$1 AND name=$2`, scope.Organization, runner.SpriteName)
			} else {
				allowed, err := ops.SpriteAllocationRunnerAllowed(t.Context(), scope, runner.RunnerID)
				if err != nil || allowed != test.allowed {
					t.Fatalf("allowed=%t err=%v, want %t", allowed, err, test.allowed)
				}
			}
			poolPath := f.Base + "/sprite-pool"
			if test.unallocated {
				poolPath = "/api/v2/organizations/" + string(scope.Organization) + "/sprite-pool"
			}
			response := hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, poolPath, hubfixture.AdminToken, nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var view projectops.SpritePoolView
			hubfixture.Decode(t, response, &view)
			if len(view.Members) != 1 || view.Members[0].Status != test.status {
				t.Fatalf("members=%+v, want status %s", view.Members, test.status)
			}
			if len(view.Members[0].WaitingFor) != len(test.steps) {
				t.Fatalf("waiting for %+v, want %+v", view.Members[0].WaitingFor, test.steps)
			}
			for i, step := range view.Members[0].WaitingFor {
				if step != test.steps[i] {
					t.Fatalf("waiting_for[%d]=%+v, want %+v", i, step, test.steps[i])
				}
			}
			if test.afterChecks != nil {
				body := map[string]any{"display_name": runner.DisplayName, "capacity": runner.Capacity, "version": runner.Version, "sprite_name": runner.SpriteName, "local_checks": test.afterChecks}
				response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/machines/"+string(runner.MachineID)+"/heartbeat", runner.Credential, body)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				response = hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, poolPath, hubfixture.AdminToken, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var updated projectops.SpritePoolView
				hubfixture.Decode(t, response, &updated)
				if len(updated.Members) != 1 || updated.Members[0].Status != test.afterStatus {
					t.Fatalf("after update members=%+v, want status %s", updated.Members, test.afterStatus)
				}
				if len(updated.Members[0].WaitingFor) != len(test.afterSteps) {
					t.Fatalf("after update waiting for %+v, want %+v", updated.Members[0].WaitingFor, test.afterSteps)
				}
				for i, step := range updated.Members[0].WaitingFor {
					if step != test.afterSteps[i] {
						t.Fatalf("after update waiting_for[%d]=%+v, want %+v", i, step, test.afterSteps[i])
					}
				}
			}
		})
	}
}

type countedRunDetails struct {
	attachment.DetailStore
	mu    sync.Mutex
	reads int
}

func (c *countedRunDetails) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	c.mu.Lock()
	c.reads++
	c.mu.Unlock()
	return c.DetailStore.ReadDetail(ctx, organization, ref)
}

func TestSpriteLifecycleReadsArchivedRunDetails(t *testing.T) {
	t.Parallel()
	f, scope, provider, _ := newSpritePoolFixture(t, "")
	store := &countedRunDetails{DetailStore: f.Hub.Config.RunDetails}
	f.Hub.Config.RunDetails = store
	r := placementFixtureRunner(t, f, "archive-worker", "local", false, 1, "gpt-6.1-sol", "test-model")
	issue := f.Create(t, "Archived execution")
	response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/claims", r.Redemption.Credential, hubfixture.ProviderClaim(r, issue, "archived-run"))
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, response, &lease)
	event := hubfixture.StartedEvent(lease)
	hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/work-items/"+string(issue.WorkItemID)+"/events", r.Redemption.Credential, event), http.StatusOK)
	hubfixture.RequireStatus(t, hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", r.Redemption.Credential, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "released"}), http.StatusNoContent)
	spriteFixtureExec(t, f, `UPDATE native_attempts SET status='succeeded' WHERE organization_id=$1 AND id=$2`, scope.Organization, event.Data.AttemptID)
	setPlacementFixture(t, f, policy.Placement{Mode: "sprites_only"}, 2)
	store.mu.Lock()
	store.reads = 0
	store.mu.Unlock()
	ops := testSpriteOpsWith(f.Hub, func() (string, error) {
		token, err := apikey.GenerateToken()
		provider.mu.Lock()
		provider.token = token
		provider.tokens = append(provider.tokens, token)
		provider.mu.Unlock()
		return token, err
	})
	if err := ops.ScaleSpritePool(t.Context(), scope, true); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	reads := store.reads
	store.mu.Unlock()
	if reads == 0 || len(provider.created) != 2 {
		t.Fatalf("archived run reads=%d created Sprites=%d", reads, len(provider.created))
	}
}

func TestZZSpriteBootstrapProbe(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	f.Hub.Config.Hosted = &hostedplans.HostedConfig{OrganizationID: string(f.Project.OrganizationID), PublicURL: "https://hub.example.test"}
	scope := placementFixtureScope(t, f)
	scope.Project = ""
	ops := testSpriteOps(f.Hub)
	if err := ops.UpdateSpritePool(t.Context(), scope, sprites.PoolSettings{MaxRunners: 1, Bootstrap: "true"}, nil); err != nil {
		t.Fatalf("write: %v", err)
	}
	view, err := ops.ReadSpritePool(t.Context(), scope)
	t.Logf("read after production write: bootstrap=%q revision=%d err=%v", view.Bootstrap, view.Revision, err)
	err = ops.UpdateSpritePool(t.Context(), scope, sprites.PoolSettings{MaxRunners: 1, Bootstrap: "false", Revision: 1}, nil)
	t.Logf("replace bootstrap err=%v", err)
	_, err = ops.ReadSpritePoolController(t.Context(), scope)
	t.Logf("controller read err=%v", err)
}

func TestSpritePoolTemplateForkProvisioning(t *testing.T) {
	t.Parallel()
	_, scope, provider, ops := newSpritePoolFixture(t, "")
	initial, err := ops.ReadSpritePool(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := ops.SetSpritePoolCommand(t.Context(), scope, projectops.SpritePoolCommand{
		Mutation:           tracker.Mutation{IdempotencyKey: "bad-checkpoint-only"},
		PoolSettings:       sprites.PoolSettings{MinRunners: 1, MaxRunners: 2, IdleSeconds: 300, Revision: initial.Revision},
		SourceCheckpointID: new("cp-v1"),
	}); err == nil {
		t.Fatal("expected error when setting source_checkpoint_id without template_sprite")
	}

	forkView, err := ops.SetSpritePoolCommand(t.Context(), scope, projectops.SpritePoolCommand{
		Mutation:           tracker.Mutation{IdempotencyKey: "enable-template-fork"},
		PoolSettings:       sprites.PoolSettings{MinRunners: 2, MaxRunners: 2, IdleSeconds: 300, Revision: initial.Revision},
		TemplateSprite:     new("golden-template"),
		SourceCheckpointID: new("cp-ready-v1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if forkView.TemplateSprite != "golden-template" || forkView.SourceCheckpointID != "cp-ready-v1" {
		t.Fatalf("saved fork settings = %+v", forkView.PoolSettings)
	}

	if err := ops.ScaleSpritePool(t.Context(), scope, true); err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	forkCalls := append([]spriteForkCall(nil), provider.forkCalls...)
	createCalls := append([]spriteCreateCall(nil), provider.createCalls...)
	forkScripts := append([]string(nil), provider.scripts...)
	forkRunners := append([]runnerauth.Redemption(nil), provider.runners...)
	provider.mu.Unlock()

	if len(forkCalls) != 2 || len(createCalls) != 0 || len(forkScripts) != 2 || len(forkRunners) != 2 {
		t.Fatalf("forkCalls=%d createCalls=%d scripts=%d runners=%d, want 2/0/2/2", len(forkCalls), len(createCalls), len(forkScripts), len(forkRunners))
	}
	if forkCalls[0].NewSpriteName == forkCalls[1].NewSpriteName {
		t.Fatalf("forked members reused Sprite name %q", forkCalls[0].NewSpriteName)
	}
	for i, call := range forkCalls {
		if call.TemplateSprite != "golden-template" || call.CheckpointID != "cp-ready-v1" {
			t.Fatalf("fork call %d = %+v, want template=golden-template checkpoint=cp-ready-v1", i, call)
		}
	}
	token0 := provider.scriptToken(forkScripts[0])
	token1 := provider.scriptToken(forkScripts[1])
	if token0 == "" || token1 == "" || token0 == token1 {
		t.Fatalf("forked members did not receive distinct enrollment tokens in bootstrap scripts: %q vs %q", token0, token1)
	}
	for i, script := range forkScripts {
		if !strings.Contains(script, "Inherited runner identity reset started") || !strings.Contains(script, "identity.json") {
			t.Fatalf("fork script %d missing inherited identity reset", i)
		}
	}

	preservedView, err := ops.SetSpritePoolCommand(t.Context(), scope, projectops.SpritePoolCommand{
		Mutation:     tracker.Mutation{IdempotencyKey: "preserve-template-fork"},
		PoolSettings: sprites.PoolSettings{MinRunners: 2, MaxRunners: 3, IdleSeconds: 300, Revision: forkView.Revision},
	})
	if err != nil {
		t.Fatal(err)
	}
	if preservedView.TemplateSprite != "golden-template" || preservedView.SourceCheckpointID != "cp-ready-v1" {
		t.Fatalf("omitting template fields did not preserve them: %+v", preservedView.PoolSettings)
	}

	clearedView, err := ops.SetSpritePoolCommand(t.Context(), scope, projectops.SpritePoolCommand{
		Mutation:       tracker.Mutation{IdempotencyKey: "clear-template-fork"},
		PoolSettings:   sprites.PoolSettings{MinRunners: 3, MaxRunners: 3, IdleSeconds: 300, Revision: preservedView.Revision},
		TemplateSprite: new(""),
	})
	if err != nil {
		t.Fatal(err)
	}
	if clearedView.TemplateSprite != "" || clearedView.SourceCheckpointID != "" {
		t.Fatalf("clearing template_sprite did not clear checkpoint: %+v", clearedView.PoolSettings)
	}

	if err := ops.ScaleSpritePool(t.Context(), scope, true); err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	allForks := append([]spriteForkCall(nil), provider.forkCalls...)
	allCreates := append([]spriteCreateCall(nil), provider.createCalls...)
	allScripts := append([]string(nil), provider.scripts...)
	provider.mu.Unlock()
	if len(allForks) != 2 || len(allCreates) != 1 || len(allScripts) != 3 {
		t.Fatalf("forks=%d creates=%d scripts=%d, want 2/1/3", len(allForks), len(allCreates), len(allScripts))
	}
	if allCreates[0].Name == "" {
		t.Fatal("fallback create call missing Sprite name")
	}
	if strings.Contains(allScripts[2], "Inherited runner identity reset started") {
		t.Fatal("from-scratch bootstrap unexpectedly included fork identity reset")
	}
}
