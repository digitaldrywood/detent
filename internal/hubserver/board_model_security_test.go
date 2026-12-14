package hubserver

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func checkEntryKeyBoardRelationships(t *testing.T, f hostedSharedFixture, source, linked tracker.ProjectID) {
	t.Helper()
	hosted := f.service.config.Hosted
	org := tracker.OrganizationID(hosted.OrganizationID)
	base := "/api/v2/organizations/" + hosted.OrganizationID + "/projects/"
	all := apikey.KeyAuthority{ID: "key_all", Kind: "personal", Permission: apikey.ScopeWrite, ProjectContext: apikey.ProjectContext{Access: "all"}}
	request := func(t *testing.T, method, path string, body any, key apikey.KeyAuthority) hostedSharedRequest {
		t.Helper()
		var raw []byte
		if body != nil {
			var err error
			raw, err = json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
		}
		return hostedSharedRequest{kind: cloudassert.KindKey, method: method, target: path, body: string(raw), mutate: func(claims *cloudassert.Claims) {
			claims.Key, claims.Subject, claims.Role = &key, "owner", "owner"
			claims.Audience, claims.ProviderOrganization = hosted.OrganizationID, hosted.WorkOSOrganizationID
		}}
	}
	create := func(project tracker.ProjectID, name, state string) tracker.NativeIssue {
		t.Helper()
		input := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: name}, Title: name, Body: workItemRecordBody, Type: "bug", State: state}
		response := f.serve(t, request(t, http.MethodPost, base+string(project)+"/work-items", input, all))
		requireNativeStatus(t, response, http.StatusOK)
		var issue tracker.NativeIssue
		decodeHubResponse(t, response, &issue)
		return issue
	}
	subject := create(source, "Example subject", "Todo")
	visible := create(source, "Example visible blocker and related item", "Todo")
	visibleDependent := create(source, "Example visible dependent", "Todo")
	hidden := create(linked, "Example excluded blocker and related item", "Done")
	hiddenDependent := create(linked, "Example excluded dependent", "Done")
	for _, edge := range []struct {
		from, to *tracker.NativeIssue
		kind     string
	}{
		{&subject, &visible, "dependency"}, {&subject, &hidden, "dependency"},
		{&subject, &visible, "related"}, {&subject, &hidden, "related"},
		{&visibleDependent, &subject, "dependency"}, {&hiddenDependent, &subject, "dependency"},
	} {
		path := base + string(edge.from.ProjectID) + "/work-items/" + string(edge.from.WorkItemID) + "/dependencies"
		input := tracker.DependencyMutation{Mutation: tracker.Mutation{IdempotencyKey: edge.kind + "-" + string(edge.to.WorkItemID)}, ExpectedRevision: edge.from.Revision, RelatedWorkItemID: edge.to.WorkItemID, RelationshipType: edge.kind, Operation: "add"}
		response := f.serve(t, request(t, http.MethodPost, path, input, all))
		requireNativeStatus(t, response, http.StatusOK)
		decodeHubResponse(t, response, edge.from)
	}
	for _, issue := range []tracker.NativeIssue{subject, visible, visibleDependent} {
		candidate := viewstore.BoardCandidate{ProjectID: source, WorkItemID: issue.WorkItemID}
		if err := f.service.refreshBoardRecord(t.Context(), org, candidate, f.service.config.Clock()); err != nil {
			t.Fatal(err)
		}
	}
	selected := apikey.KeyAuthority{ID: "key_selected", Kind: "personal", Permission: apikey.ScopeRead, ProjectContext: apikey.ProjectContext{Access: "selected", Projects: []string{string(source)}}}
	excluded := apikey.KeyAuthority{ID: "key_excluded", Kind: "personal", Permission: apikey.ScopeRead, ProjectContext: apikey.ProjectContext{Access: "all"}, BlockedProjects: []string{string(linked)}}
	for _, test := range []struct {
		key        apikey.KeyAuthority
		showLinked bool
	}{{all, true}, {selected, false}, {excluded, false}} {
		t.Run(test.key.ID, func(t *testing.T) {
			check := func(read string, issues []tracker.NativeIssue) {
				t.Helper()
				index := slices.IndexFunc(issues, func(issue tracker.NativeIssue) bool { return issue.WorkItemID == subject.WorkItemID })
				if index < 0 || issues[index].OrganizationID != org || issues[index].ProjectID != source {
					t.Fatalf("%s did not return the subject in its organization and project", read)
				}
				issue := issues[index]
				for _, relation := range []struct {
					name            string
					got             []tracker.NativeDependency
					visible, linked tracker.NativeIssue
				}{{"blockers", issue.Blockers, visible, hidden}, {"dependents", issue.Dependents, visibleDependent, hiddenDependent}, {"related", issue.Related, visible, hidden}} {
					want := []tracker.NativeIssue{relation.visible}
					if test.showLinked {
						want = append(want, relation.linked)
					}
					if len(relation.got) != len(want) {
						t.Errorf("%s %s count = %d, want %d", read, relation.name, len(relation.got), len(want))
					}
					for _, target := range want {
						if !slices.ContainsFunc(relation.got, func(link tracker.NativeDependency) bool {
							return link.ID == target.WorkItemID && link.ProjectID == target.ProjectID && link.Title == target.Title && link.State == target.State
						}) {
							t.Errorf("%s %s missing permitted item %s with its title and state", read, relation.name, target.WorkItemID)
						}
					}
				}
				if hasLinked := slices.Contains(issue.Dependencies, hidden.WorkItemID); hasLinked != test.showLinked {
					t.Errorf("%s cross-project dependency identifier visibility = %v, want %v", read, hasLinked, test.showLinked)
				}
			}
			response := f.serve(t, request(t, http.MethodGet, base+string(source)+"/work-items?include=board", nil, test.key))
			requireNativeStatus(t, response, http.StatusOK)
			var board tracker.NativeIssuePage
			decodeHubResponse(t, response, &board)
			cards := make([]tracker.NativeIssue, 0, len(board.Cards))
			for _, card := range board.Cards {
				cards = append(cards, card.Issue)
			}
			check("board cards", cards)
			check("board items", board.Items)

			call := map[string]any{"name": operatortool.WorkList, "arguments": map[string]any{"project_id": source}, "connection_id": "board_relationships"}
			response = f.serve(t, request(t, http.MethodPost, "/internal/v1/keys/call", call, test.key))
			requireNativeStatus(t, response, http.StatusOK)
			var list operatortool.WorkReadResult[operatortool.NativeWorkPage]
			decodeHubResponse(t, response, &list)
			items := make([]tracker.NativeIssue, 0, len(list.Data.Items))
			for _, item := range list.Data.Items {
				items = append(items, item.NativeIssue)
			}
			check("work_list", items)
		})
	}
}
