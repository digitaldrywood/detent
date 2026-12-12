package hubserver

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/boardview"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type boardViewReader interface {
	BoardView(context.Context, viewstore.BoardViewSelection) (viewstore.BoardViewRows, error)
}

type countingBoardViewReader struct {
	tenantstore.Reader
	boardView      boardViewReader
	boardViewCalls *atomic.Int64
}

func (r countingBoardViewReader) BoardView(ctx context.Context, selection viewstore.BoardViewSelection) (viewstore.BoardViewRows, error) {
	r.boardViewCalls.Add(1)
	return r.boardView.BoardView(ctx, selection)
}

type countingBoardViewRepository struct {
	tenantstore.Repository
	snapshot       tenantstore.SnapshotRepository
	readCalls      atomic.Int64
	snapshotCalls  atomic.Int64
	boardViewCalls atomic.Int64
	afterSnapshot  func(int64)
}

func (r *countingBoardViewRepository) ReadTenant(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, fn func(tenantstore.Reader) error) error {
	r.readCalls.Add(1)
	return r.Repository.ReadTenant(ctx, org, workload, fn)
}

func (r *countingBoardViewRepository) ReadTenantSnapshot(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, fn func(tenantstore.Reader) error) error {
	n := r.snapshotCalls.Add(1)
	err := r.snapshot.ReadTenantSnapshot(ctx, org, workload, func(reader tenantstore.Reader) error {
		model, ok := reader.(boardViewReader)
		if !ok {
			return fn(reader)
		}
		return fn(countingBoardViewReader{Reader: reader, boardView: model, boardViewCalls: &r.boardViewCalls})
	})
	if err == nil && r.afterSnapshot != nil {
		r.afterSnapshot(n)
	}
	return err
}

func TestWorkBoardEncodingNegotiation(t *testing.T) {
	t.Parallel()
	service := newPostgresNativeService(t, Config{RunDetails: &memoryRunDetails{}})
	org := tracker.OrganizationID(service.appOrganizationID())
	fixture := newNativeFixture(t, service, org, "Example board")
	other := newNativeFixture(t, service, org, "Example restricted")
	seedBoardCards(t, service, org, fixture.project.ID, boardSeedCard{id: "wi_board_encoding", number: 1, state: "Todo"})
	seedBoardCards(t, service, org, other.project.ID, boardSeedCard{id: "wi_board_other", number: 1, state: "Todo"})

	credential, status, err := service.authenticateTenantAPIHash(t.Context(), org, apikey.HashToken(fixture.token), "", "")
	if err != nil {
		t.Fatalf("authenticate credential status=%d: %v", status, err)
	}
	workerCred := credential
	workerCred.Scope = hubapi.APIScopeWorker
	runnerCred := credential
	runnerCred.Runner.RunnerID = "runner_example"

	counter := &countingBoardViewRepository{
		Repository: service.config.TenantRepository,
		snapshot:   service.config.TenantRepository.(tenantstore.SnapshotRepository),
	}
	service.config.TenantRepository = counter

	validQuery := url.Values{"project": {string(fixture.project.ID)}}.Encode()
	compactQuery := url.Values{"project": {string(fixture.project.ID)}, "format": {"compact"}}.Encode()
	restrictedQuery := url.Values{"project": {string(other.project.ID)}}.Encode()
	unknownExcludeLaneQuery := url.Values{"project": {string(fixture.project.ID)}, "exclude_lane": {"Nonexistent"}}.Encode()
	knownExcludeLaneQuery := url.Values{"project": {string(fixture.project.ID)}, "exclude_lane": {"Todo"}}.Encode()

	for _, test := range []struct {
		name           string
		organization   string
		credential     *hubapi.APICredential
		query          string
		accept         string
		wantStatus     int
		wantGzip       bool
		wantCompact    bool
		wantBoardRead  bool
		wantNoRepoRead bool
		wantVary       bool
	}{
		{
			name:          "identity refused skips board read",
			organization:  string(org),
			credential:    &credential,
			query:         validQuery,
			accept:        "identity;q=0",
			wantStatus:    http.StatusNotAcceptable,
			wantBoardRead: false,
			wantVary:      true,
		},
		{
			name:          "wildcard refused skips board read",
			organization:  string(org),
			credential:    &credential,
			query:         validQuery,
			accept:        "*;q=0",
			wantStatus:    http.StatusNotAcceptable,
			wantBoardRead: false,
			wantVary:      true,
		},
		{
			name:          "known excluded lane refused skips board read",
			organization:  string(org),
			credential:    &credential,
			query:         knownExcludeLaneQuery,
			accept:        "*;q=0",
			wantStatus:    http.StatusNotAcceptable,
			wantBoardRead: false,
			wantVary:      true,
		},
		{
			name:          "restricted key requesting unreadable project returns 404 before 406",
			organization:  string(org),
			credential:    &credential,
			query:         restrictedQuery,
			accept:        "*;q=0",
			wantStatus:    http.StatusNotFound,
			wantBoardRead: false,
		},
		{
			name:          "unknown excluded lane returns 422 before 406",
			organization:  string(org),
			credential:    &credential,
			query:         unknownExcludeLaneQuery,
			accept:        "*;q=0",
			wantStatus:    http.StatusUnprocessableEntity,
			wantBoardRead: false,
		},
		{
			name:          "gzip returns compressed board",
			organization:  string(org),
			credential:    &credential,
			query:         validQuery,
			accept:        "gzip",
			wantStatus:    http.StatusOK,
			wantGzip:      true,
			wantBoardRead: true,
			wantVary:      true,
		},
		{
			name:          "missing accept-encoding returns identity board",
			organization:  string(org),
			credential:    &credential,
			query:         validQuery,
			accept:        "",
			wantStatus:    http.StatusOK,
			wantGzip:      false,
			wantBoardRead: true,
			wantVary:      true,
		},
		{
			name:          "compact format with gzip",
			organization:  string(org),
			credential:    &credential,
			query:         compactQuery,
			accept:        "gzip",
			wantStatus:    http.StatusOK,
			wantGzip:      true,
			wantCompact:   true,
			wantBoardRead: true,
			wantVary:      true,
		},
		{
			name:           "unauthenticated returns 404 before 406",
			organization:   string(org),
			credential:     nil,
			query:          validQuery,
			accept:         "*;q=0",
			wantStatus:     http.StatusNotFound,
			wantBoardRead:  false,
			wantNoRepoRead: true,
		},
		{
			name:           "wrong organization returns 404 before 406",
			organization:   "org_other",
			credential:     &credential,
			query:          validQuery,
			accept:         "*;q=0",
			wantStatus:     http.StatusNotFound,
			wantBoardRead:  false,
			wantNoRepoRead: true,
		},
		{
			name:           "worker scope returns 404 before 406",
			organization:   string(org),
			credential:     &workerCred,
			query:          validQuery,
			accept:         "*;q=0",
			wantStatus:     http.StatusNotFound,
			wantBoardRead:  false,
			wantNoRepoRead: true,
		},
		{
			name:           "runner credential returns 404 before 406",
			organization:   string(org),
			credential:     &runnerCred,
			query:          validQuery,
			accept:         "*;q=0",
			wantStatus:     http.StatusNotFound,
			wantBoardRead:  false,
			wantNoRepoRead: true,
		},
		{
			name:           "invalid format returns 422 before 406",
			organization:   string(org),
			credential:     &credential,
			query:          "format=invalid",
			accept:         "*;q=0",
			wantStatus:     http.StatusUnprocessableEntity,
			wantBoardRead:  false,
			wantNoRepoRead: true,
		},
		{
			name:           "malformed query returns 422 before 406",
			organization:   string(org),
			credential:     &credential,
			query:          "project=%zz",
			accept:         "*;q=0",
			wantStatus:     http.StatusUnprocessableEntity,
			wantBoardRead:  false,
			wantNoRepoRead: true,
		},
		{
			name:           "invalid cursor returns 422 before 406",
			organization:   string(org),
			credential:     &credential,
			query:          "lane=Done&cursor=invalid",
			accept:         "*;q=0",
			wantStatus:     http.StatusUnprocessableEntity,
			wantBoardRead:  false,
			wantNoRepoRead: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			counter.readCalls.Store(0)
			counter.snapshotCalls.Store(0)
			counter.boardViewCalls.Store(0)

			req := httptest.NewRequest(http.MethodGet, "/api/v2/organizations/"+test.organization+"/work-board?"+test.query, nil).WithContext(t.Context())
			if test.accept != "" {
				req.Header.Set("Accept-Encoding", test.accept)
			}
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(req, rec)
			c.SetParamNames("organization")
			c.SetParamValues(test.organization)
			if test.credential != nil {
				c.Set("hub_api_credential", *test.credential)
			}
			if err := service.workBoard(c); err != nil {
				t.Fatal(err)
			}
			if rec.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, test.wantStatus, rec.Body.String())
			}
			boardReads := counter.boardViewCalls.Load()
			if test.wantBoardRead && boardReads == 0 {
				t.Fatalf("boardViewCalls = 0, want > 0")
			}
			if !test.wantBoardRead && boardReads != 0 {
				t.Fatalf("boardViewCalls = %d, want 0", boardReads)
			}
			if test.wantNoRepoRead {
				if reads := counter.readCalls.Load() + counter.snapshotCalls.Load(); reads != 0 {
					t.Fatalf("repository reads = %d (read=%d, snapshot=%d), want 0", reads, counter.readCalls.Load(), counter.snapshotCalls.Load())
				}
			}
			if test.wantVary && rec.Header().Get("Vary") != "Accept-Encoding" {
				t.Fatalf("Vary = %q, want Accept-Encoding", rec.Header().Get("Vary"))
			}
			if test.wantStatus == http.StatusNotAcceptable && rec.Body.Len() != 0 {
				t.Fatalf("406 response body length = %d, want 0", rec.Body.Len())
			}
			if test.wantStatus != http.StatusOK {
				return
			}
			gotGzip := rec.Header().Get("Content-Encoding") == "gzip"
			if gotGzip != test.wantGzip {
				t.Fatalf("Content-Encoding = %q, want gzip=%v", rec.Header().Get("Content-Encoding"), test.wantGzip)
			}
			body := rec.Body.Bytes()
			if test.wantGzip {
				reader, err := gzip.NewReader(bytes.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				body, err = io.ReadAll(reader)
				if err != nil {
					t.Fatal(err)
				}
				if err := reader.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if test.wantCompact {
				var compact boardview.CompactBoard
				if err := json.Unmarshal(body, &compact); err != nil {
					t.Fatal(err)
				}
				if len(compact.Cards) != 1 || compact.Cards[0].ID != "wi_board_encoding" {
					t.Fatalf("compact cards = %+v, want wi_board_encoding", compact.Cards)
				}
				return
			}
			var view workBoardView
			if err := json.Unmarshal(body, &view); err != nil {
				t.Fatal(err)
			}
			if len(view.Cards) != 1 || view.Cards[0].Issue.WorkItemID != "wi_board_encoding" {
				t.Fatalf("board cards = %+v, want wi_board_encoding", view.Cards)
			}
		})
	}

	newProjectCredential := func(t *testing.T) hubapi.APICredential {
		t.Helper()
		tokenID := hubapi.NewID("credential")
		rawToken := hubapi.NewID("token")
		now := service.config.Clock().UTC().Truncate(time.Microsecond)
		if err := counter.Repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			row := accessstore.Credential{OrganizationID: org, ID: tokenID, Name: "Example operator " + tokenID, Hash: apikey.HashToken(rawToken), Scope: "operator", NativeOnly: true, Kind: "service", ProjectAccess: "selected", CreatedAt: now, UpdatedAt: now}
			if err := w.CreateAccessCredential(t.Context(), row); err != nil {
				return err
			}
			return w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: org, TokenID: tokenID, ProjectID: fixture.project.ID})
		}); err != nil {
			t.Fatal(err)
		}
		cred, status, err := service.authenticateTenantAPIHash(t.Context(), org, apikey.HashToken(rawToken), "", "")
		if err != nil {
			t.Fatalf("authenticate credential status=%d: %v", status, err)
		}
		return cred
	}

	for _, test := range []struct {
		name  string
		query string
	}{
		{
			name:  "known lane revoked between access and lane reads returns 404",
			query: url.Values{"project": {string(fixture.project.ID)}, "lane": {"Todo"}}.Encode(),
		},
		{
			name:  "unknown lane revoked between access and lane reads returns 404",
			query: url.Values{"project": {string(fixture.project.ID)}, "lane": {"Nonexistent"}}.Encode(),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cred := newProjectCredential(t)
			counter.readCalls.Store(0)
			counter.snapshotCalls.Store(0)
			counter.boardViewCalls.Store(0)
			counter.afterSnapshot = func(n int64) {
				if n != 1 {
					return
				}
				if err := counter.Repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
					return w.DeleteAccessTokenGrant(t.Context(), cred.ID, fixture.project.ID)
				}); err != nil {
					t.Errorf("revoke token grant: %v", err)
				}
			}
			t.Cleanup(func() { counter.afterSnapshot = nil })

			req := httptest.NewRequest(http.MethodGet, "/api/v2/organizations/"+string(org)+"/work-board?"+test.query, nil).WithContext(t.Context())
			req.Header.Set("Accept-Encoding", "*;q=0")
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(req, rec)
			c.SetParamNames("organization")
			c.SetParamValues(string(org))
			c.Set("hub_api_credential", cred)
			if err := service.workBoard(c); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, http.StatusNotFound, rec.Body.String())
			}
			if got := counter.boardViewCalls.Load(); got != 0 {
				t.Fatalf("boardViewCalls = %d, want 0", got)
			}
		})
	}
}
