package projectops

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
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
	aad := func(org, project, kind string) []byte {
		return accessstore.SecretAAD(tracker.OrganizationID(org), tracker.ProjectID(project), kind)
	}
	envelope, err := keys.Seal([]byte("org-sprites-token"), aad(string(orgID), "", flySpritesToken))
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
	svc := &SpriteService{deps: SpriteDeps{
		Repository:        &fakeSpriteSnapshotRepo{reader: reader},
		SecretKeys:        keys,
		SpritesHTTPClient: &http.Client{Transport: rt},
		Clock:             func() time.Time { return time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC) },
		MonthlySpriteAllowed: func(context.Context, hubscope.NativeScope, time.Time) (bool, error) {
			return true, nil
		},
		AuditSecretUse: func(context.Context, hubscope.NativeScope, int) error { return nil },
		SecretAAD:      aad,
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
			payload: `[{"id":"v1","create_time":"2026-12-01T10:00:00Z"},{"id":"v3","create_time":"2026-12-03T10:00:00Z"},{"id":"v2","create_time":"2026-12-02T10:00:00Z"}]`,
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
		if len(calls) != 1 || calls[0] != "POST https://api.sprites.dev/v1/sprites/golden-template/fork" {
			t.Fatalf("calls = %v", calls)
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
					Body:       io.NopCloser(strings.NewReader(`[{"id":"v1","create_time":"2026-12-01T00:00:00Z"},{"id":"v2","create_time":"2026-12-04T00:00:00Z"}]`)),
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

	t.Run("ephemeral_disk 409 does not trigger ErrNameTaken retry", func(t *testing.T) {
		t.Parallel()
		called := false
		svc, scope := newTestSpriteProvisionService(t, "pool-fork-3", func(req *http.Request) (*http.Response, error) {
			called = true
			return &http.Response{
				StatusCode: http.StatusConflict,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"code":"ephemeral_disk","message":"Cannot fork a Sprite with an ephemeral disk"}`)),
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
			t.Fatalf("ephemeral_disk err = %v, want non-nil error other than ErrNameTaken", err)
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
