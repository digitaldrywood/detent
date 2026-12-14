package hubserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/mcp"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRequestDeadline(t *testing.T) {
	const budget = 35 * time.Second
	const waitRPCBody = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + operatortool.WaitForChanges + `","arguments":{"project_id":"prj_example","work_item_ids":["wi_1"]}}}`
	const listRPCBody = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"` + operatortool.WorkList + `","arguments":{"project_id":"prj_example"}}}`
	const waitKeyBody = `{"name":"` + operatortool.WaitForChanges + `","arguments":{"project_id":"prj_example","work_item_ids":["wi_1"]},"connection_id":"c1"}`
	const listKeyBody = `{"name":"` + operatortool.WorkList + `","arguments":{"project_id":"prj_example"},"connection_id":"c1"}`
	largeWaitRPCBody := strings.Repeat(" ", 64<<10+1024) + waitRPCBody
	largeWaitKeyBody := strings.Repeat(" ", 64<<10+1024) + waitKeyBody
	for _, tc := range []struct {
		name   string
		method string
		path   string
		target string
		body   string
		caller time.Duration
		want   time.Duration
	}{
		{name: "server budget", method: http.MethodGet, path: "/runtime", want: budget},
		{name: "longer caller deadline", method: http.MethodGet, path: "/runtime", caller: time.Minute, want: time.Minute},
		{name: "shorter caller deadline", method: http.MethodGet, path: "/runtime", caller: time.Second, want: time.Second},
		{name: "dispatch long poll budget", method: http.MethodGet, path: hubapi.NativeBase + "/claims/wait", want: 40 * time.Second},
		{name: "internal entry key call wait long poll budget", method: http.MethodPost, path: "/internal/v1/keys/call", body: waitKeyBody, want: tracker.NativeLongPollRequestBudget},
		{name: "internal entry key call large wait long poll budget", method: http.MethodPost, path: "/internal/v1/keys/call", body: largeWaitKeyBody, want: tracker.NativeLongPollRequestBudget},
		{name: "internal entry key call ordinary tool budget", method: http.MethodPost, path: "/internal/v1/keys/call", body: listKeyBody, want: budget},
		{name: "hosted mcp wait long poll budget", method: http.MethodPost, path: "/mcp", body: waitRPCBody, want: tracker.NativeLongPollRequestBudget},
		{name: "hosted mcp large wait long poll budget", method: http.MethodPost, path: "/mcp", body: largeWaitRPCBody, want: tracker.NativeLongPollRequestBudget},
		{name: "hosted mcp ordinary tool budget", method: http.MethodPost, path: "/mcp", body: listRPCBody, want: budget},
		{name: "org mcp wait long poll budget", method: http.MethodPost, path: "/api/v2/organizations/:organization/mcp", target: "/api/v2/organizations/org_example/mcp", body: waitRPCBody, want: tracker.NativeLongPollRequestBudget},
		{name: "org mcp large wait long poll budget", method: http.MethodPost, path: "/api/v2/organizations/:organization/mcp", target: "/api/v2/organizations/org_example/mcp", body: largeWaitRPCBody, want: tracker.NativeLongPollRequestBudget},
		{name: "org mcp ordinary tool budget", method: http.MethodPost, path: "/api/v2/organizations/:organization/mcp", target: "/api/v2/organizations/org_example/mcp", body: listRPCBody, want: budget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tc.caller > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.caller)
					defer cancel()
				}
				s := Service{config: Config{RequestBudget: budget}}
				e := echo.New()
				e.Use(s.requestDeadline)
				var readCtx context.Context
				var gotBody string
				e.Add(tc.method, tc.path, func(c echo.Context) error {
					readCtx = c.Request().Context()
					if tc.body != "" {
						raw, err := io.ReadAll(c.Request().Body)
						if err != nil {
							t.Errorf("read restored body: %v", err)
						}
						gotBody = string(raw)
					}
					deadline, ok := readCtx.Deadline()
					if !ok || time.Until(deadline) != tc.want {
						t.Errorf("request deadline = %v, present = %t, want %s from now", deadline, ok, tc.want)
					}
					if got := hubapi.ConnectionContext(readCtx); got != ctx {
						t.Error("connection context lost its caller")
					}
					return c.NoContent(http.StatusOK)
				})
				target := tc.target
				if target == "" {
					target = tc.path
				}
				var body io.Reader
				if tc.body != "" {
					body = strings.NewReader(tc.body)
				}
				response := httptest.NewRecorder()
				e.ServeHTTP(response, httptest.NewRequest(tc.method, target, body).WithContext(ctx))
				if response.Code != http.StatusOK || readCtx == nil {
					t.Fatalf("request did not reach handler, status = %d", response.Code)
				}
				if tc.body != "" && gotBody != tc.body {
					t.Errorf("restored body = %q, want %q", gotBody, tc.body)
				}
				if tc.caller == 0 && readCtx.Err() != context.Canceled {
					t.Errorf("server budget context after request = %v, want canceled", readCtx.Err())
				}
				if ctx.Err() != nil {
					t.Errorf("caller context after request = %v, want active", ctx.Err())
				}
			})
		})
	}
}

func TestRequestDeadlineLargeEnvelopeMaxIdleWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ordinaryBudget = 30 * time.Second
		s := Service{config: Config{RequestBudget: ordinaryBudget}}
		e := echo.New()
		e.Use(s.requestDeadline)
		e.POST("/api/v2/organizations/:organization/mcp", func(c echo.Context) error {
			raw, err := io.ReadAll(io.LimitReader(c.Request().Body, mcp.MaxHTTPRequestBytes+1))
			if err != nil || len(raw) > mcp.MaxHTTPRequestBytes {
				return c.NoContent(http.StatusRequestEntityTooLarge)
			}
			var rpc struct {
				Params struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"params"`
			}
			if err := json.Unmarshal(raw, &rpc); err != nil || rpc.Params.Name != operatortool.WaitForChanges {
				return c.NoContent(http.StatusBadRequest)
			}
			args, err := operatortool.DecodeWaitForChangesArguments(rpc.Params.Arguments)
			if err != nil {
				return c.NoContent(http.StatusBadRequest)
			}
			waitSeconds := operatortool.DefaultWaitSeconds
			if args.TimeoutSeconds != nil {
				waitSeconds = *args.TimeoutSeconds
			}
			authDelay := time.NewTimer(100 * time.Millisecond)
			defer authDelay.Stop()
			select {
			case <-c.Request().Context().Done():
				return c.Request().Context().Err()
			case <-authDelay.C:
			}
			waitTimer := time.NewTimer(time.Duration(waitSeconds) * time.Second)
			defer waitTimer.Stop()
			select {
			case <-c.Request().Context().Done():
				return c.Request().Context().Err()
			case <-waitTimer.C:
			}
			return c.JSON(http.StatusOK, operatortool.WaitForChangesResult{
				ProjectID: args.ProjectID,
				Cursor:    "cur_idle",
				Sequence:  7,
				Changes:   []operatortool.WorkItemChange{},
				TimedOut:  true,
			})
		})

		baseBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + operatortool.WaitForChanges + `","arguments":{"project_id":"prj_example","work_item_ids":["wi_1"],"timeout_seconds":30}}}`
		largeBody := strings.Repeat(" ", 64<<10+4096) + baseBody
		if len(largeBody) <= 64<<10 || len(largeBody) > mcp.MaxHTTPRequestBytes {
			t.Fatalf("large envelope size = %d, want in (64KiB, %d]", len(largeBody), mcp.MaxHTTPRequestBytes)
		}

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v2/organizations/org_example/mcp", strings.NewReader(largeBody)).WithContext(t.Context())
		req.Header.Set("Content-Type", "application/json")
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("large-envelope max-duration idle wait status = %d, body = %s, want 200", rec.Code, rec.Body.String())
		}
		var got operatortool.WaitForChangesResult
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode result: %v (%s)", err, rec.Body.String())
		}
		if !got.TimedOut || len(got.Changes) != 0 || got.Cursor == "" {
			t.Fatalf("result = %+v, want empty timed_out result with cursor", got)
		}
	})
}

func TestSharedEntryRequestDeadline(t *testing.T) {
	const budget = 35 * time.Second
	const runtimePath = "/work-items/:item/runtime"
	const base = "/api/v2/organizations/org_security/projects/prj_example"
	for _, tc := range []struct {
		name, route, target string
		caller, want        time.Duration
	}{
		{name: "server budget", route: runtimePath, target: base + "/work-items/wi_example/runtime", want: budget},
		{name: "longer caller deadline", route: runtimePath, target: base + "/work-items/wi_example/runtime", caller: time.Minute, want: time.Minute},
		{name: "shorter caller deadline", route: runtimePath, target: base + "/work-items/wi_example/runtime", caller: 5 * time.Second, want: 5 * time.Second},
		{name: "dispatch long poll", route: "/claims/wait", target: base + "/claims/wait?wait=30", want: 40 * time.Second},
		{name: "conversation long poll", route: "/conversations/:conversation/controls", target: base + "/conversations/conv_example/controls", want: 40 * time.Second},
		{name: "rewritten path", route: runtimePath, target: "/organizations/org_security" + base + "/work-items/wi_example/runtime", want: budget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := time.Now()
				ctx := t.Context()
				if tc.caller > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.caller)
					defer cancel()
				}
				key := hostedSharedKey(7)
				cfg := hostedSharedTestConfig(nil, key, 1)
				cfg.RequestBudget, cfg.Clock, cfg.Logger = budget, time.Now, discardLogger()
				if err := cfg.Hosted.SharedEntry.Validate(cfg.Hosted.OrganizationID); err != nil {
					t.Fatal(err)
				}
				var slugCtx context.Context
				cfg.AccessRepository = slugDeadlineRepository{read: func(readCtx context.Context, org tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
					slugCtx = readCtx
					if org != "org_security" || workload != corestore.Serving {
						t.Errorf("slug read scope = %s/%v, want org_security/serving", org, workload)
					}
					if deadline, ok := readCtx.Deadline(); !ok || !deadline.Equal(started.Add(tc.want)) {
						t.Errorf("slug read deadline = %v, present = %t, want %s from request start", deadline, ok, tc.want)
					}
					timer := time.NewTimer(2 * time.Second)
					defer timer.Stop()
					select {
					case <-timer.C:
						return read(slugDeadlineReader{})
					case <-readCtx.Done():
						return readCtx.Err()
					}
				}}
				cfg.TenantRepository = cfg.AccessRepository
				e := echo.New()
				s := Service{config: cfg, echo: e, database: &database{}}
				e.Use(s.requestDeadline)
				s.registerRoutes(e)
				e.GET(hubapi.NativeBase+tc.route, func(c echo.Context) error {
					if deadline, ok := c.Request().Context().Deadline(); slugCtx == nil || !ok || !deadline.Equal(started.Add(tc.want)) {
						t.Errorf("handler deadline = %v, present = %t, want %s from request start after slug read", deadline, ok, tc.want)
					}
					return c.NoContent(http.StatusOK)
				})
				f := hostedSharedFixture{key: key}
				claims := f.claims(nil, cloudassert.KindMachine, http.MethodGet, tc.target, nil)
				claims.OrganizationSlug = "example"
				assertion, err := cloudassert.Sign(key, claims)
				if err != nil {
					t.Fatal(err)
				}
				request := httptest.NewRequest(http.MethodGet, tc.target, nil).WithContext(ctx)
				request.Header.Set(cloudassert.Header, assertion)
				request.Header.Set(echo.HeaderAuthorization, "Bearer example")
				response := httptest.NewRecorder()
				e.ServeHTTP(response, request)
				if response.Code != http.StatusOK {
					t.Fatalf("response status = %d, want 200: %s", response.Code, response.Body)
				}
			})
		})
	}
}

type slugDeadlineRepository struct {
	tenantstore.Repository
	read func(context.Context, tracker.OrganizationID, corestore.Workload, func(tenantstore.Reader) error) error
}

func (r slugDeadlineRepository) ReadTenant(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.read(ctx, org, workload, read)
}

type slugDeadlineReader struct{ tenantstore.Reader }

func (slugDeadlineReader) AccessOrganization(context.Context) (accessstore.Organization, error) {
	return accessstore.Organization{Slug: "example"}, nil
}
