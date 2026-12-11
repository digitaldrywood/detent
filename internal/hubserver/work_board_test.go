package hubserver

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/boardview"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestWorkBoardEncodingNegotiation(t *testing.T) {
	t.Parallel()
	service := newPostgresNativeService(t, Config{RunDetails: &memoryRunDetails{}})
	org := tracker.OrganizationID(service.appOrganizationID())
	fixture := newNativeFixture(t, service, org, "Example board")
	seedBoardCards(t, service, org, fixture.project.ID, boardSeedCard{id: "wi_board_encoding", number: 1, state: "Todo"})

	credential, status, err := service.authenticateTenantAPIHash(t.Context(), org, apikey.HashToken(fixture.token), "", "")
	if err != nil {
		t.Fatalf("authenticate credential status=%d: %v", status, err)
	}
	workerCred := credential
	workerCred.Scope = hubapi.APIScopeWorker
	runnerCred := credential
	runnerCred.Runner.RunnerID = "runner_example"

	counter := &countingSnapshotRepository{
		Repository: service.config.TenantRepository,
		snapshot:   service.config.TenantRepository.(tenantstore.SnapshotRepository),
	}
	service.config.TenantRepository = counter

	validQuery := url.Values{"project": {string(fixture.project.ID)}}.Encode()
	compactQuery := url.Values{"project": {string(fixture.project.ID)}, "format": {"compact"}}.Encode()

	for _, test := range []struct {
		name         string
		organization string
		credential   *hubapi.APICredential
		query        string
		accept       string
		wantStatus   int
		wantGzip     bool
		wantCompact  bool
		wantRead     bool
		wantVary     bool
	}{
		{
			name:         "identity refused skips board read",
			organization: string(org),
			credential:   &credential,
			query:        validQuery,
			accept:       "identity;q=0",
			wantStatus:   http.StatusNotAcceptable,
			wantRead:     false,
			wantVary:     true,
		},
		{
			name:         "wildcard refused skips board read",
			organization: string(org),
			credential:   &credential,
			query:        validQuery,
			accept:       "*;q=0",
			wantStatus:   http.StatusNotAcceptable,
			wantRead:     false,
			wantVary:     true,
		},
		{
			name:         "gzip returns compressed board",
			organization: string(org),
			credential:   &credential,
			query:        validQuery,
			accept:       "gzip",
			wantStatus:   http.StatusOK,
			wantGzip:     true,
			wantRead:     true,
			wantVary:     true,
		},
		{
			name:         "missing accept-encoding returns identity board",
			organization: string(org),
			credential:   &credential,
			query:        validQuery,
			accept:       "",
			wantStatus:   http.StatusOK,
			wantGzip:     false,
			wantRead:     true,
			wantVary:     true,
		},
		{
			name:         "compact format with gzip",
			organization: string(org),
			credential:   &credential,
			query:        compactQuery,
			accept:       "gzip",
			wantStatus:   http.StatusOK,
			wantGzip:     true,
			wantCompact:  true,
			wantRead:     true,
			wantVary:     true,
		},
		{
			name:         "unauthenticated returns 404 before 406",
			organization: string(org),
			credential:   nil,
			query:        validQuery,
			accept:       "*;q=0",
			wantStatus:   http.StatusNotFound,
			wantRead:     false,
		},
		{
			name:         "wrong organization returns 404 before 406",
			organization: "org_other",
			credential:   &credential,
			query:        validQuery,
			accept:       "*;q=0",
			wantStatus:   http.StatusNotFound,
			wantRead:     false,
		},
		{
			name:         "worker scope returns 404 before 406",
			organization: string(org),
			credential:   &workerCred,
			query:        validQuery,
			accept:       "*;q=0",
			wantStatus:   http.StatusNotFound,
			wantRead:     false,
		},
		{
			name:         "runner credential returns 404 before 406",
			organization: string(org),
			credential:   &runnerCred,
			query:        validQuery,
			accept:       "*;q=0",
			wantStatus:   http.StatusNotFound,
			wantRead:     false,
		},
		{
			name:         "invalid format returns 422 before 406",
			organization: string(org),
			credential:   &credential,
			query:        "format=invalid",
			accept:       "*;q=0",
			wantStatus:   http.StatusUnprocessableEntity,
			wantRead:     false,
		},
		{
			name:         "malformed query returns 422 before 406",
			organization: string(org),
			credential:   &credential,
			query:        "project=%zz",
			accept:       "*;q=0",
			wantStatus:   http.StatusUnprocessableEntity,
			wantRead:     false,
		},
		{
			name:         "invalid cursor returns 422 before 406",
			organization: string(org),
			credential:   &credential,
			query:        "lane=Done&cursor=invalid",
			accept:       "*;q=0",
			wantStatus:   http.StatusUnprocessableEntity,
			wantRead:     false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			counter.readCalls.Store(0)
			counter.snapshotCalls.Store(0)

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
			reads := counter.readCalls.Load() + counter.snapshotCalls.Load()
			if test.wantRead && counter.snapshotCalls.Load() == 0 {
				t.Fatalf("snapshotCalls = 0, want > 0")
			}
			if !test.wantRead && reads != 0 {
				t.Fatalf("repository reads = %d (read=%d, snapshot=%d), want 0", reads, counter.readCalls.Load(), counter.snapshotCalls.Load())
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
}
