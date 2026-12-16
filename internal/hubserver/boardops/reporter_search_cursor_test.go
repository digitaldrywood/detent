package boardops_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/boardops"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/searchstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workpage"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestMain(m *testing.M) { pgstoretest.Main(m) }

func cursorTestKeys(t *testing.T) *hubsecrets.Keyring {
	t.Helper()
	keys, err := hubsecrets.FromEnvironment(func(name string) string {
		switch name {
		case "DETENT_HUB_SECRET_KEYS":
			return `{"1":"` + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x6b}, 32)) + `"}`
		case "DETENT_HUB_SECRET_KEY_VERSION":
			return "1"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func decodeCursorPayload(t *testing.T, token string) []byte {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		t.Fatalf("cursor token %q has %d parts, want 2", token, len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode cursor payload: %v", err)
	}
	return payload
}

func assertSealedReporterCursor(t *testing.T, token string, forbidden ...string) {
	t.Helper()
	payload := decodeCursorPayload(t, token)
	var outer workpage.Cursor
	if err := json.Unmarshal(payload, &outer); err != nil {
		t.Fatalf("unmarshal outer cursor: %v", err)
	}
	if outer.Issues != nil {
		t.Fatalf("reporter cursor exposed plaintext issues position: %+v", outer.Issues)
	}
	if outer.SealedIssues == "" {
		t.Fatal("reporter cursor missing sealed_issues ciphertext")
	}
	if outer.WorkItemID != "" || outer.After != "" || outer.Scan != nil {
		t.Fatalf("reporter cursor exposed unexpected plaintext fields: work_item_id=%q after=%q scan=%+v", outer.WorkItemID, outer.After, outer.Scan)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatalf("unmarshal cursor fields: %v", err)
	}
	if _, hasIssues := fields["issues"]; hasIssues {
		t.Fatalf("reporter cursor outer JSON contains plaintext issues key: %s", string(payload))
	}
	if _, hasSealed := fields["sealed_issues"]; !hasSealed {
		t.Fatalf("reporter cursor outer JSON missing sealed_issues key: %s", string(payload))
	}
	delete(fields, "sealed_issues")
	unsealed, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal unsealed cursor fields: %v", err)
	}
	for _, secret := range forbidden {
		if bytes.Contains(unsealed, []byte(secret)) {
			t.Fatalf("reporter cursor unsealed fields disclosed %q: %s", secret, string(unsealed))
		}
	}
}

func seedSearchCursorFixture(t *testing.T, repository tenantstore.Repository, admin *sql.DB, org tracker.OrganizationID, project tracker.ProjectID, now time.Time) {
	t.Helper()
	ctx := t.Context()
	objects := pgstoretest.NewHistoryObjects()
	ref, err := objects.StoreDetail(ctx, string(org), []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.WriteTenant(ctx, org, corestore.Background, func(w tenantstore.Writer) error {
		if err := w.CreateAccessOrganization(ctx, accessstore.Organization{OrganizationID: org, Name: string(org), CreatedAt: now}); err != nil {
			return err
		}
		for _, credID := range []string{"key_reporter", "key_member"} {
			if err := w.CreateAccessCredential(ctx, accessstore.Credential{
				OrganizationID: org,
				ID:             credID,
				Name:           credID,
				Hash:           "hash_" + credID,
				Scope:          "operator",
				NativeOnly:     true,
				CreatedAt:      now,
				UpdatedAt:      now,
				ProjectAccess:  "all",
				Kind:           "personal",
			}); err != nil {
				return err
			}
		}
		if _, err := w.CreateProjectRecord(ctx, projectstore.Record{
			Core:   corestore.Project{OrganizationID: org, ID: project, Name: "example-project", Profile: "native"},
			States: []tracker.NativeState{{Name: "Todo", Dispatchable: true}},
		}); err != nil {
			return err
		}
		seedItems := []struct {
			id        tracker.NativeWorkItemID
			number    int64
			title     string
			body      string
			principal string
		}{
			{id: "wi_other_0001", number: 1, title: "Other hidden needle 1", body: "other hidden needle", principal: "other_principal"},
			{id: "wi_z_reporter_fp", number: 5, title: "Reporter fingerprint item", body: "reporter fingerprint body", principal: "reporter_principal"},
			{id: "wi_reporter_10", number: 10, title: "Reporter ten needle", body: "reporter search needle ten", principal: "reporter_principal"},
			{id: "wi_reporter_20", number: 20, title: "Reporter twenty needle", body: "reporter search needle twenty", principal: "reporter_principal"},
		}
		for _, item := range seedItems {
			if _, err := w.CreateWorkItem(ctx, corestore.WorkItem{
				OrganizationID:    org,
				ProjectID:         project,
				NativeID:          item.id,
				Number:            item.number,
				Title:             item.title,
				ActorKind:         new("human"),
				ActorPrincipalID:  new(item.principal),
				WorkflowStateName: new("Todo"),
			}); err != nil {
				return err
			}
			issue := &tracker.NativeIssue{
				NativeReference: tracker.NativeReference{
					OrganizationID: org,
					ProjectID:      project,
					WorkItemID:     item.id,
					Revision:       1,
					Number:         int(item.number),
				},
				Title:     item.title,
				Body:      item.body,
				State:     "Todo",
				CreatedAt: now,
				UpdatedAt: now,
				Actor:     tracker.Actor{Kind: "human", PrincipalID: item.principal},
			}
			row := viewstore.BoardRecord{
				OrganizationID:    org,
				ProjectID:         project,
				WorkItemID:        item.id,
				SourceRevision:    1,
				ActorPrincipalID:  item.principal,
				Position:          viewstore.BoardPosition{State: "Todo", Identifier: string(item.id)},
				CreatedAt:         now,
				UpdatedAt:         now,
				Payload:           ref,
				PageIssue:         issue,
				ListIssue:         issue,
				ReporterRelations: &viewstore.BoardReporterRelations{},
				Display:           viewstore.BoardDisplay{Ready: true, Exact: true, Title: issue.Title, Actor: issue.Actor},
			}
			if err := w.ReplaceBoardItem(ctx, viewstore.BoardUpdate{
				ProjectID:        project,
				WorkItemID:       item.id,
				ExpectedRevision: 1,
				Current:          &row,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	const firstClone = 21
	const lastClone = searchstore.WindowRows + 100
	if _, err := admin.ExecContext(ctx, `INSERT INTO issues(organization_id,project_id,native_id,number,title,actor_kind,actor_principal_id,workflow_state_name)
SELECT $1,$2,'wi_other_'||lpad(n::text,4,'0'),n,'Other hidden needle '||n,'human','other_principal','Todo'
FROM generate_series($3::integer,$4::integer) n`, org, project, firstClone, lastClone); err != nil {
		t.Fatal(err)
	}

	clone := func(table string) {
		t.Helper()
		columns, err := admin.QueryContext(ctx, "SELECT column_name FROM information_schema.columns WHERE table_schema='public' AND table_name=$1 AND is_generated='NEVER' ORDER BY ordinal_position", table)
		if err != nil {
			t.Fatal(err)
		}
		var names, values []string
		for columns.Next() {
			var name string
			if err := columns.Scan(&name); err != nil {
				t.Fatal(err)
			}
			names = append(names, name)
			switch name {
			case "work_item_id", "page_work_item_id", "list_work_item_id", "identifier":
				values = append(values, "'wi_other_'||lpad(n::text,4,'0')")
			case "number", "page_number", "list_number":
				values = append(values, "n")
			default:
				values = append(values, "b."+name)
			}
		}
		if err := columns.Close(); err != nil {
			t.Fatal(err)
		}
		query := "INSERT INTO " + table + "(" + strings.Join(names, ",") + ") SELECT " + strings.Join(values, ",") + " FROM " + table + " b CROSS JOIN generate_series($1::integer,$2::integer) n WHERE b.organization_id=$3 AND b.project_id=$4 AND b.work_item_id='wi_other_0001'"
		if _, err := admin.ExecContext(ctx, query, firstClone, lastClone, org, project); err != nil {
			t.Fatal(err)
		}
	}
	clone("native_board_items")

	if _, err := admin.ExecContext(ctx, `INSERT INTO native_work_item_search(organization_id,project_id,work_item_id,number,terms)
SELECT organization_id,project_id,native_id,number,
setweight(to_tsvector('pg_catalog.english',lower(title COLLATE pg_catalog.pg_c_utf8)),'A')||strip(to_tsvector('pg_catalog.english',lower(
CASE WHEN native_id='wi_z_reporter_fp' THEN 'reporter fingerprint body' ELSE 'search needle body' END COLLATE pg_catalog.pg_c_utf8)))
FROM issues WHERE organization_id=$1 AND project_id=$2
ON CONFLICT DO NOTHING`, org, project); err != nil {
		t.Fatal(err)
	}

	fpDigest := searchstore.FingerprintDigest("example-shared-fp")
	if _, err := admin.ExecContext(ctx, `INSERT INTO native_work_item_fingerprints(
organization_id,project_id,work_item_id,kind,record_id,fingerprint_digest,is_origin,origin_kind)
SELECT organization_id,project_id,native_id,'item',native_id,$3,true,'worker'
FROM issues WHERE organization_id=$1 AND project_id=$2 AND (actor_principal_id='other_principal' OR native_id='wi_z_reporter_fp')`, org, project, fpDigest); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `ANALYZE issues, native_board_items, native_work_item_search, native_work_item_fingerprints`); err != nil {
		t.Fatal(err)
	}
}

func TestReporterSearchCursorDoesNotDiscloseUnownedWorkItems(t *testing.T) {
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, postgres.PoolConfig{MaxConnections: 4, ServingConnections: 2, BackgroundConnections: 1, SearchBudget: 10 * time.Second})
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	keys := cursorTestKeys(t)
	wp := workpage.New(workpage.Deps{Repository: repository, Keys: keys, Now: func() time.Time { return now }})

	const (
		org     = tracker.OrganizationID("org_cursor_iso")
		project = tracker.ProjectID("prj_cursor_iso")
	)
	seedSearchCursorFixture(t, repository, admin, org, project, now)

	svc := boardops.New(boardops.Deps{
		TenantRepository: repository,
		AccessRepository: repository,
		Clock:            func() time.Time { return now },
		SecretKeys:       keys,
		AuthorizeAccessScope: func(context.Context, accessstore.Reader, hubscope.NativeScope, bool) error {
			return nil
		},
		AccessAuthority: func(scope hubscope.NativeScope, _ bool) accessstore.Authority {
			return accessstore.Authority{CredentialID: scope.Credential.ID, ProjectID: scope.Project}
		},
		ReadNativePageLimit: func(ctx context.Context, scope hubscope.NativeScope, path string, params url.Values, maximum, defaultLimit int) (int, workpage.Cursor, []byte, error) {
			return wp.ReadLimit(ctx, workpage.Caller{
				Organization: scope.Organization,
				CredentialID: scope.Credential.ID,
				HostedRole:   scope.Credential.HostedRole,
				PrincipalID:  scope.Actor().PrincipalID,
			}, path, params, maximum, defaultLimit)
		},
		HydrateWorkItemActorNames: func(context.Context, tracker.OrganizationID, []*tracker.NativeIssue) error {
			return nil
		},
	})

	reporterScope := hubscope.NativeScope{
		Organization: org,
		Project:      project,
		SourceActor:  &tracker.Actor{Kind: "human", PrincipalID: "reporter_principal"},
		Credential: hubapi.APICredential{
			ID:              "key_reporter",
			HostedRole:      "reporter",
			HostedPrincipal: "reporter_principal",
		},
	}
	memberScope := hubscope.NativeScope{
		Organization: org,
		Project:      project,
		SourceActor:  &tracker.Actor{Kind: "human", PrincipalID: "member_principal"},
		Credential: hubapi.APICredential{
			ID:              "key_member",
			HostedRole:      "member",
			HostedPrincipal: "member_principal",
		},
	}

	t.Run("ranked text search isolates window boundary from reporter", func(t *testing.T) {
		ctx := t.Context()
		page1, err := svc.ReadBoardProjection(ctx, reporterScope, url.Values{"q": {"needle"}, "limit": {"1"}}, false, false, false)
		if err != nil {
			t.Fatalf("reporter text page 1: %v", err)
		}
		if len(page1.Items) != 0 {
			t.Fatalf("reporter text page 1 items=%d, want 0 in first 2500-row window", len(page1.Items))
		}
		if page1.NextCursor == "" {
			t.Fatal("reporter text page 1 next_cursor is empty, want continuation to second window")
		}
		assertSealedReporterCursor(t, page1.NextCursor, "101", "search_window", "wi_other_")

		page2, err := svc.ReadBoardProjection(ctx, reporterScope, url.Values{"q": {"needle"}, "limit": {"1"}, "cursor": {page1.NextCursor}}, false, false, false)
		if err != nil {
			t.Fatalf("reporter text page 2: %v", err)
		}
		if len(page2.Items) != 1 || page2.Items[0].WorkItemID != "wi_reporter_20" {
			t.Fatalf("reporter text page 2 items=%+v, want [wi_reporter_20]", page2.Items)
		}
		if page2.NextCursor == "" {
			t.Fatal("reporter text page 2 next_cursor is empty, want continuation to second reporter issue")
		}
		assertSealedReporterCursor(t, page2.NextCursor, "101", "search_window", "wi_other_")

		page3, err := svc.ReadBoardProjection(ctx, reporterScope, url.Values{"q": {"needle"}, "limit": {"1"}, "cursor": {page2.NextCursor}}, false, false, false)
		if err != nil {
			t.Fatalf("reporter text page 3: %v", err)
		}
		if len(page3.Items) != 1 || page3.Items[0].WorkItemID != "wi_reporter_10" {
			t.Fatalf("reporter text page 3 items=%+v, want [wi_reporter_10]", page3.Items)
		}
		if page3.NextCursor != "" {
			t.Fatalf("reporter text page 3 next_cursor=%q, want empty at end of results", page3.NextCursor)
		}
	})

	t.Run("fingerprint search isolates scan boundary from reporter", func(t *testing.T) {
		ctx := t.Context()
		page1, err := svc.ReadBoardProjection(ctx, reporterScope, url.Values{"fingerprint": {"example-shared-fp"}, "limit": {"10"}}, false, false, false)
		if err != nil {
			t.Fatalf("reporter fingerprint page 1: %v", err)
		}
		if len(page1.Items) != 0 {
			t.Fatalf("reporter fingerprint page 1 items=%d, want 0 in first 2500-row scan", len(page1.Items))
		}
		if page1.NextCursor == "" {
			t.Fatal("reporter fingerprint page 1 next_cursor is empty, want continuation to second scan window")
		}
		assertSealedReporterCursor(t, page1.NextCursor, "wi_other_", "search_fingerprint_after")

		page2, err := svc.ReadBoardProjection(ctx, reporterScope, url.Values{"fingerprint": {"example-shared-fp"}, "limit": {"10"}, "cursor": {page1.NextCursor}}, false, false, false)
		if err != nil {
			t.Fatalf("reporter fingerprint page 2: %v", err)
		}
		if len(page2.Items) != 1 || page2.Items[0].WorkItemID != "wi_z_reporter_fp" {
			t.Fatalf("reporter fingerprint page 2 items=%+v, want [wi_z_reporter_fp]", page2.Items)
		}
		if page2.NextCursor != "" {
			t.Fatalf("reporter fingerprint page 2 next_cursor=%q, want empty at end of results", page2.NextCursor)
		}
	})

	t.Run("member pagination continues deterministically across windows", func(t *testing.T) {
		ctx := t.Context()
		seen := map[tracker.NativeWorkItemID]bool{}
		cursor := ""
		pages := 0
		for {
			pages++
			if pages > 30 {
				t.Fatal("member search pagination did not terminate")
			}
			params := url.Values{"q": {"needle"}, "limit": {"200"}}
			if cursor != "" {
				params.Set("cursor", cursor)
			}
			page, err := svc.ReadBoardProjection(ctx, memberScope, params, false, false, false)
			if err != nil {
				t.Fatalf("member page %d: %v", pages, err)
			}
			for _, item := range page.Items {
				if seen[item.WorkItemID] {
					t.Fatalf("member page %d returned duplicate item %s", pages, item.WorkItemID)
				}
				seen[item.WorkItemID] = true
			}
			if page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
		const wantTotal = searchstore.WindowRows + 100 - 20 + 3
		if len(seen) != wantTotal {
			t.Fatalf("member paged %d matching items, want %d (%s)", len(seen), wantTotal, fmt.Sprintf("pages=%d", pages))
		}
	})
}
