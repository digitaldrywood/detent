package board_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workitemread"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestBoardModelRechecksCurrentRelationshipAuthority(t *testing.T) {
	t.Parallel()
	for _, org := range []tracker.OrganizationID{hubfixture.Primary, hubfixture.Secondary} {
		t.Run(string(org), func(t *testing.T) {
			details := newGuardedDetails()
			h := openHostedForOrg(t, org, details)
			repository := h.Repository
			source := hubfixture.NewNative(t, h.Hub, org, "Example source")
			target := hubfixture.NewNative(t, h.Hub, org, "Example target")
			operator := h.User(t, "operator", "member", "operator@example.test", "", "")
			h.Grant(t, operator, source.Project.ID, true, false)
			reporter := h.User(t, "reporter", "reporter", "reporter@example.test", "", "")
			h.Grant(t, reporter, source.Project.ID, false, false)
			owner := memberPrincipalID(t, h, reporter)
			now := h.Now().UTC().Truncate(time.Microsecond)
			sourceID, sameID, crossID := tracker.NativeWorkItemID("wi_source"), tracker.NativeWorkItemID("wi_same"), tracker.NativeWorkItemID("wi_cross")
			links := []tracker.NativeDependency{
				{ID: sameID, ProjectID: source.Project.ID, Number: 2, Title: "Same project target", State: "Todo"},
				{ID: crossID, ProjectID: target.Project.ID, Number: 1, Title: "Private target " + string(org), State: "Todo"},
			}
			issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: source.Project.ID, WorkItemID: sourceID, Number: 1, Revision: 1, Profile: "native"}, Title: "Source " + string(org), Body: "Public source body", State: "Todo", Actor: tracker.Actor{Kind: "human", PrincipalID: owner}, CreatedAt: now, UpdatedAt: now, LastActivityAt: now, Dependencies: []tracker.NativeWorkItemID{sameID, crossID}, Blockers: links, Dependents: slices.Clone(links), Related: slices.Clone(links), DependencyReady: true, BlockedReason: tracker.DependencyReason{Text: "private dependency reason"}, UnblocksReason: tracker.DependencyReason{Text: "private unblock reason"}}
			issue.Change = &tracker.NativeIssueChange{ChangeID: "change_shared", HeadSHA: "private-source-head"}
			issue.ListChange = &tracker.NativeListChange{HeadSHA: "private-list-head", Branch: "private-list-branch"}
			issue.PullRequest = &tracker.NativePullRequest{Number: 42, URL: "https://example.test/pull/42"}
			payload, err := viewstore.NewContent(details).PrepareBoard(t.Context(), tracker.NativeBoardCard{Issue: issue})
			if err != nil {
				t.Fatal(err)
			}
			change := tracker.ChangeRequest{ID: "change_shared", OrganizationID: org, ProjectID: source.Project.ID, WorkItemID: sameID, LinkedIssues: []tracker.NativeWorkItemID{sameID, sourceID}, Title: "Shared change", Revision: 1, CreatedAt: now, UpdatedAt: now}
			changeRaw, err := json.Marshal(change)
			if err != nil {
				t.Fatal(err)
			}
			changeRow, err := eventstore.NewContent(details).PrepareChange(t.Context(), org, changeRaw)
			if err != nil {
				t.Fatal(err)
			}
			createSource := func(w tenantstore.Writer) (corestore.WorkItem, error) {
				return w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: source.Project.ID, NativeID: sourceID, Number: 1, Title: issue.Title, WorkflowStateName: new("Todo"), ActorKind: new("human"), ActorPrincipalID: new(owner)})
			}
			err = repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
				item, err := createSource(w)
				if err != nil {
					return err
				}
				for _, link := range links {
					if _, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: link.ProjectID, NativeID: link.ID, Number: int64(link.Number), Title: link.Title, WorkflowStateName: new("Todo"), ActorKind: new("human"), ActorPrincipalID: new(owner)}); err != nil {
						return err
					}
				}
				if _, err := w.CreateChange(t.Context(), changeRow); err != nil {
					return err
				}
				project, err := w.Project(t.Context(), source.Project.ID)
				if err != nil {
					return err
				}
				row := viewstore.BoardRecord{OrganizationID: org, ProjectID: source.Project.ID, WorkItemID: sourceID, SourceRevision: item.Revision, SourceEventSequence: item.EventSequence, SourceProjectRevision: project.ContentSettingsRevision,
					Position: viewstore.BoardPosition{State: "Todo", Identifier: fmt.Sprintf("%s#1", source.Project.ID)}, Dispatchable: true, ActorPrincipalID: owner, CreatedAt: now, UpdatedAt: now, Payload: payload, PageIssue: &issue, ListIssue: &issue, ListBytes: 4096, ProjectedAt: now,
					ReporterRelations: &viewstore.BoardReporterRelations{ReporterStatus: "reported", Dependencies: slices.Clone(issue.Dependencies), Blockers: slices.Clone(links), Dependents: slices.Clone(links), Related: slices.Clone(links), DependencyReady: true, BlockedReason: issue.BlockedReason, UnblocksReason: issue.UnblocksReason},
					Display:           viewstore.BoardDisplay{Ready: true, Exact: true, Title: issue.Title, Number: 1, Actor: issue.Actor, ChangePrincipalID: owner, Change: &tracker.NativeBoardChange{ID: change.ID, Title: change.Title, Status: "open"}}}
				return w.ReplaceBoardItem(t.Context(), viewstore.BoardUpdate{ProjectID: source.Project.ID, WorkItemID: sourceID, ExpectedRevision: item.Revision, ExpectedEventSequence: item.EventSequence, ExpectedProjectRevision: project.ContentSettingsRevision, Current: &row})
			})
			if err != nil {
				t.Fatal(err)
			}
			details.setBeforeRead(func(context.Context) error { return errors.New("serving read accessed an object") })
			requestOperator := func(include string) *httptest.ResponseRecorder {
				t.Helper()
				params := url.Values{"include": {include}, "limit": {"10"}}
				return h.Request(t, operator, http.MethodGet, source.Base+"/work-items?"+params.Encode(), nil)
			}
			requestReporter := func(include string) *httptest.ResponseRecorder {
				t.Helper()
				params := url.Values{"include": {include}, "limit": {"10"}}
				return h.Request(t, reporter, http.MethodGet, source.Base+"/work-items?"+params.Encode(), nil)
			}
			check := func(label string, do func(string) *httptest.ResponseRecorder, want []tracker.NativeWorkItemID, wantChange bool) {
				t.Helper()
				for _, include := range []string{"", "board", "work"} {
					response := do(include)
					hubfixture.RequireStatus(t, response, http.StatusOK)
					var page tracker.NativeIssuePage
					hubfixture.Decode(t, response, &page)
					if len(page.Items) != 1 || page.Items[0].OrganizationID != org || page.Items[0].WorkItemID != sourceID {
						t.Fatalf("%s/%s source page=%+v", label, include, page.Items)
					}
					if include == "board" && (len(page.Cards) != 1 || (page.Cards[0].Change != nil) != wantChange) {
						t.Errorf("%s current Change visibility=%+v want visible=%v", label, page.Cards, wantChange)
					}
					items := slices.Clone(page.Items)
					if page.Work != nil {
						items = append(items, page.Work.Items...)
					}
					for _, got := range items {
						if !wantChange && (got.Change != nil || got.ListChange != nil || got.PullRequest != nil) {
							t.Errorf("%s/%s exposed hidden change fields: change=%+v list=%+v PR=%+v", label, include, got.Change, got.ListChange, got.PullRequest)
						}
						if wantChange && (got.ListChange == nil || got.ListChange.HeadSHA != "private-list-head" || got.ListChange.Branch != "private-list-branch" || got.PullRequest == nil || got.PullRequest.Number != 42 || got.PullRequest.URL != "https://example.test/pull/42") {
							t.Errorf("%s/%s lost permitted change fields: list=%+v PR=%+v", label, include, got.ListChange, got.PullRequest)
						}
						if wantChange && include == "board" && (got.Change == nil || got.Change.ChangeID != "change_shared" || got.Change.HeadSHA != "private-source-head") {
							t.Errorf("%s/%s lost permitted Change: %+v", label, include, got.Change)
						}
						if !slices.Equal(got.Dependencies, want) {
							t.Errorf("%s/%s dependencies=%v want=%v", label, include, got.Dependencies, want)
						}
						for _, actual := range [][]tracker.NativeDependency{got.Blockers, got.Dependents, got.Related} {
							ids := make([]tracker.NativeWorkItemID, len(actual))
							for i, link := range actual {
								ids[i] = link.ID
							}
							if !slices.Equal(ids, want) {
								t.Errorf("%s/%s links=%v want=%v", label, include, ids, want)
							}
						}
						if got.DependencyReady != (len(want) == 0) {
							t.Errorf("%s/%s readiness=%v not computed from visible blockers %v", label, include, got.DependencyReady, want)
						}
						if len(want) < len(links) && (got.BlockedReason.Text != "" || got.UnblocksReason.Text != "" || slices.Contains(got.OmittedFields, "blocked_reason") || slices.Contains(got.OmittedFields, "unblocks_reason")) {
							t.Errorf("%s/%s hidden relationship exposed derived facts", label, include)
						}
					}
					if !slices.Contains(want, crossID) {
						raw, err := json.Marshal(page)
						if err != nil {
							t.Fatal(err)
						}
						for _, hidden := range []string{string(crossID), string(target.Project.ID), links[1].Title, "private dependency reason", "private unblock reason"} {
							if strings.Contains(string(raw), hidden) {
								t.Errorf("%s/%s leaked hidden relationship %q", label, include, hidden)
							}
						}
					}
				}
			}
			check("source only", requestOperator, []tracker.NativeWorkItemID{sameID}, true)
			h.Grant(t, operator, target.Project.ID, true, false)
			check("target granted", requestOperator, []tracker.NativeWorkItemID{sameID, crossID}, true)
			h.Revoke(t, operator, target.Project.ID)
			check("target revoked", requestOperator, []tracker.NativeWorkItemID{sameID}, true)
			check("reporter owns target", requestReporter, []tracker.NativeWorkItemID{sameID}, true)
			for _, test := range []struct {
				principal string
				visible   bool
			}{{"another-owner", false}, {owner, true}} {
				if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
					row, err := w.BoardItem(t.Context(), source.Project.ID, sourceID)
					if err != nil {
						return err
					}
					row.Display.ChangePrincipalID = test.principal
					return w.ReplaceBoardItem(t.Context(), viewstore.BoardUpdate{ProjectID: source.Project.ID, WorkItemID: sourceID, ExpectedRevision: row.SourceRevision, ExpectedEventSequence: row.SourceEventSequence, ExpectedProjectRevision: row.SourceProjectRevision, Current: &row})
				}); err != nil {
					t.Fatal(err)
				}
				check("stored Change owner "+test.principal, requestReporter, []tracker.NativeWorkItemID{sameID}, test.visible)
				check("operator stored Change owner "+test.principal, requestOperator, []tracker.NativeWorkItemID{sameID}, true)
			}
			if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
				item, err := w.WorkItem(t.Context(), source.Project.ID, sameID)
				if err != nil {
					return err
				}
				item.ActorPrincipalID = new("another-owner")
				_, err = w.UpdateWorkItem(t.Context(), item)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			check("reporter target reassigned", requestReporter, []tracker.NativeWorkItemID{}, false)
			if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
				return w.DeleteWorkItem(t.Context(), source.Project.ID, sourceID)
			}); err != nil {
				t.Fatal(err)
			}
			hubfixture.RequireCode(t, requestOperator("board"), http.StatusForbidden, "access_denied")
			movedID := tracker.NativeWorkItemID("wi_source_elsewhere")
			if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
				_, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: target.Project.ID, NativeID: movedID, Number: 99, Title: "Example", WorkflowStateName: new("Todo"), ActorKind: new("human"), ActorPrincipalID: new(owner)})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			h.Grant(t, operator, target.Project.ID, true, false)
			result, err := h.Admin.ExecContext(t.Context(), "UPDATE native_board_items SET work_item_id=$3 WHERE organization_id=$1 AND project_id=$4 AND work_item_id=$2", org, sourceID, movedID, source.Project.ID)
			if err != nil {
				t.Fatal(err)
			}
			if count, err := result.RowsAffected(); err != nil || count != 1 {
				t.Fatalf("stale projection rekey count=%d error=%v", count, err)
			}
			hubfixture.RequireCode(t, requestOperator("board"), http.StatusForbidden, "access_denied")
		})
	}
}

func TestBoardModelHiddenBlockerLeavesNoTrace(t *testing.T) {
	t.Parallel()
	h := hubfixture.Open(t, hubfixture.Config{RunDetails: hubtest.NewDetails()})
	repository := h.Repository
	org := hubfixture.Primary
	source := hubfixture.NewNative(t, h, org, "Example source")
	target := hubfixture.NewNative(t, h, org, "Example target")
	full, err := target.Credential(t, target.Token)
	if err != nil {
		t.Fatal(err)
	}
	now := h.Now().UTC().Truncate(time.Microsecond)
	same := tracker.NativeDependency{ID: "wi_same", ProjectID: source.Project.ID, Number: 5, Title: "Same project blocker", State: "Todo"}
	hidden := tracker.NativeDependency{ID: "wi_hidden", ProjectID: target.Project.ID, Number: 1, Title: "Private target blocker", State: "Todo"}
	type item struct {
		id     tracker.NativeWorkItemID
		number int
		links  []tracker.NativeDependency
		basis  []string
	}
	pairs := []struct {
		name          string
		with, without item
		ready         bool
	}{
		{"visible blocker", item{"wi_with_visible", 1, []tracker.NativeDependency{same, hidden}, []string{"wi_same"}}, item{"wi_without_visible", 2, []tracker.NativeDependency{same}, []string{"wi_same"}}, false},
		{"only hidden blocker", item{"wi_with_hidden", 3, []tracker.NativeDependency{hidden}, nil}, item{"wi_without_any", 4, nil, nil}, true},
	}
	if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
		if err := w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: org, TokenID: full.ID, ProjectID: source.Project.ID}); err != nil {
			return err
		}
		for _, link := range []tracker.NativeDependency{same, hidden} {
			if _, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: link.ProjectID, NativeID: link.ID, Number: int64(link.Number), Title: link.Title, WorkflowStateName: new("Todo"), ActorKind: new("human"), ActorPrincipalID: new("owner")}); err != nil {
				return err
			}
		}
		project, err := w.Project(t.Context(), source.Project.ID)
		if err != nil {
			return err
		}
		for _, pair := range pairs {
			for _, entry := range []item{pair.with, pair.without} {
				stored, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: source.Project.ID, NativeID: entry.id, Number: int64(entry.number), Title: "Example item", WorkflowStateName: new("Todo"), ActorKind: new("human"), ActorPrincipalID: new("owner")})
				if err != nil {
					return err
				}
				ids := make([]tracker.NativeWorkItemID, len(entry.links))
				for i, link := range entry.links {
					ids[i] = link.ID
				}
				reason := tracker.DependencyReason{Text: "Waiting on visible work", Basis: workitemread.DependencyBasis(slices.Clone(entry.basis)), Revision: 1}
				issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: source.Project.ID, WorkItemID: entry.id, Number: entry.number, Revision: 1, Profile: "native"}, Title: "Example item", Body: "Example body", State: "Todo", Actor: tracker.Actor{Kind: "human", PrincipalID: "owner"}, CreatedAt: now, UpdatedAt: now, LastActivityAt: now, Dependencies: ids, Blockers: slices.Clone(entry.links), Dependents: slices.Clone(entry.links), Related: slices.Clone(entry.links), DependencyReady: len(entry.links) == 0, BlockedReason: reason, UnblocksReason: reason}
				payload, err := viewstore.NewContent(h.Config.RunDetails).PrepareBoard(t.Context(), tracker.NativeBoardCard{Issue: issue})
				if err != nil {
					return err
				}
				row := viewstore.BoardRecord{OrganizationID: org, ProjectID: source.Project.ID, WorkItemID: entry.id, SourceRevision: stored.Revision, SourceEventSequence: stored.EventSequence, SourceProjectRevision: project.ContentSettingsRevision,
					Position: viewstore.BoardPosition{State: "Todo", Identifier: fmt.Sprintf("%s#%d", source.Project.ID, entry.number)}, Dispatchable: true, ActorPrincipalID: "owner", CreatedAt: now, UpdatedAt: now, Payload: payload, PageIssue: &issue, ListIssue: &issue, ListBytes: 4096, ProjectedAt: now,
					ReporterRelations: &viewstore.BoardReporterRelations{ReporterStatus: "reported", Dependencies: slices.Clone(ids), Blockers: slices.Clone(entry.links), Dependents: slices.Clone(entry.links), Related: slices.Clone(entry.links), DependencyReady: issue.DependencyReady, BlockedReason: reason, UnblocksReason: reason},
					Display:           viewstore.BoardDisplay{Ready: true, Exact: true, Title: issue.Title, Number: entry.number, Actor: issue.Actor}}
				if err := w.ReplaceBoardItem(t.Context(), viewstore.BoardUpdate{ProjectID: source.Project.ID, WorkItemID: entry.id, ExpectedRevision: stored.Revision, ExpectedEventSequence: stored.EventSequence, ExpectedProjectRevision: project.ContentSettingsRevision, Current: &row}); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	normalized := func(t *testing.T, issue tracker.NativeIssue, card *tracker.NativeBoardCard) string {
		t.Helper()
		issue.WorkItemID, issue.Number, issue.WebURL = "", 0, ""
		var value any = issue
		if card != nil {
			copied := *card
			copied.Issue = issue
			value = copied
		}
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	for _, include := range []string{"", "board", "work"} {
		t.Run("include "+include, func(t *testing.T) {
			read := func(t *testing.T, token string) (tracker.NativeIssuePage, map[tracker.NativeWorkItemID]tracker.NativeIssue, map[tracker.NativeWorkItemID]tracker.NativeBoardCard) {
				t.Helper()
				params := url.Values{"include": {include}, "limit": {"10"}}
				response := h.Request(t, http.MethodGet, source.Base+"/work-items?"+params.Encode(), token, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var page tracker.NativeIssuePage
				hubfixture.Decode(t, response, &page)
				items, cards := map[tracker.NativeWorkItemID]tracker.NativeIssue{}, map[tracker.NativeWorkItemID]tracker.NativeBoardCard{}
				all := slices.Clone(page.Items)
				if page.Work != nil {
					all = append(all, page.Work.Items...)
				}
				for _, issue := range all {
					items[issue.WorkItemID] = issue
				}
				for _, card := range page.Cards {
					cards[card.Issue.WorkItemID] = card
				}
				return page, items, cards
			}
			page, items, cards := read(t, source.Token)
			raw, err := json.Marshal(page)
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{string(hidden.ID), string(target.Project.ID), hidden.Title} {
				if strings.Contains(string(raw), secret) {
					t.Errorf("page leaked hidden blocker %q", secret)
				}
			}
			for _, pair := range pairs {
				with, okWith := items[pair.with.id]
				without, okWithout := items[pair.without.id]
				if !okWith || !okWithout {
					t.Fatalf("%s: page items=%v", pair.name, slices.Collect(maps.Keys(items)))
				}
				if with.DependencyReady != pair.ready || without.DependencyReady != pair.ready {
					t.Errorf("%s readiness with=%v without=%v want %v", pair.name, with.DependencyReady, without.DependencyReady, pair.ready)
				}
				if with.BlockedReason.Text == "" || with.BlockedReason.CurrentBasis == "" {
					t.Errorf("%s visible reason withheld: %+v", pair.name, with.BlockedReason)
				}
				var withCard, withoutCard *tracker.NativeBoardCard
				if include == "board" {
					first, second := cards[pair.with.id], cards[pair.without.id]
					withCard, withoutCard = &first, &second
				}
				if got, want := normalized(t, with, withCard), normalized(t, without, withoutCard); got != want {
					t.Errorf("%s: hidden blocker changed the response\nwith:    %s\nwithout: %s", pair.name, got, want)
				}
			}
			_, items, _ = read(t, target.Token)
			got := items[pairs[0].with.id]
			if !slices.ContainsFunc(got.Blockers, func(link tracker.NativeDependency) bool { return link.ID == hidden.ID }) || got.DependencyReady || got.BlockedReason.Text != "" {
				t.Errorf("full viewer lost the cross-project blocker or its reason rule: %+v", got)
			}
		})
	}
}
