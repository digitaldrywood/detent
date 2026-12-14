package changes_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/hubserver/changefiles/sourcetest"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func changesAClaimAttempt(t *testing.T, f hubfixture.Native, worker, hostname, session string, item tracker.NativeWorkItemID, policyIDs ...string) tracker.NativeLease {
	t.Helper()
	machineID := f.Runners[worker].Identity.MachineID
	if machineID == "" {
		t.Fatal("attempt runner has no machine identity")
	}
	report := map[string]any{"id": machineID, "hostname": hostname, "display_name": "Example runner", "version": "test", "capacity": 1, "backend_isolation": isolation.Report{"codex": {isolation.Sandbox, isolation.NativeTrusted}}}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/register", worker, report), http.StatusOK)
	report["capacity_configuration"] = runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 1, ClientLimit: 1, RuntimeLimit: 1, Manageable: true, ObservedAt: f.Hub.Config.Clock()}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/machines/"+string(machineID)+"/heartbeat", worker, report), http.StatusOK)
	policyID := hubfixture.Policy().ID
	if len(policyIDs) > 0 {
		policyID = policyIDs[0]
	}
	response := f.Hub.Request(t, http.MethodPost, f.Base+"/claims", worker, tracker.NativeClaim{
		PolicyID: policyID, WorkItemID: item, MachineID: machineID, SessionID: session,
		TTLSeconds: 90, ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability},
	})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, response, &lease)
	return lease
}

func TestNativeRecoveryRetainsCurrentReviewEvidence(t *testing.T) {
	if testing.Short() {
		t.Skip("loopback network listener integration")
	}
	t.Parallel()
	for _, test := range []struct {
		name                 string
		sourceVerdict        string
		acceptanceVerdict    string
		sourceAfterValidator bool
		ordinaryOnly         bool
		oversizedSource      bool
		oversizedAcceptance  bool
		oversizedHuman       bool
		measuredShape        bool
		historyPressure      bool
		historicalReview     bool
		aggregatePressure    bool
		fragmentBody         bool
	}{
		{name: "fresh acceptance follows source", sourceVerdict: "pass"},
		{name: "source pass requires newer acceptance", sourceVerdict: "pass", sourceAfterValidator: true},
		{name: "latest source wait is retained", sourceVerdict: "wait", sourceAfterValidator: true},
		{name: "latest source rework is retained", sourceVerdict: "rework", sourceAfterValidator: true},
		{name: "latest acceptance wait is retained", sourceVerdict: "pass", acceptanceVerdict: "wait"},
		{name: "latest acceptance rework is retained", sourceVerdict: "pass", acceptanceVerdict: "rework"},
		{name: "ordinary reviews remain complete", ordinaryOnly: true},
		{name: "combined legal evidence fits the aggregate response", ordinaryOnly: true, aggregatePressure: true},
		{name: "near limit instructions are restored before dispatch", ordinaryOnly: true, aggregatePressure: true, fragmentBody: true},
		{name: "measured retained review shape", sourceVerdict: "pass", measuredShape: true},
		{name: "retained human hold outside context budget", sourceVerdict: "pass", historyPressure: true},
		{name: "historical review keeps its own version", sourceVerdict: "pass", historicalReview: true},
		{name: "single authoritative source remains oversized", sourceVerdict: "pass", oversizedSource: true},
		{name: "single authoritative acceptance remains oversized", sourceVerdict: "pass", oversizedAcceptance: true},
		{name: "ordinary human review remains oversized", sourceVerdict: "pass", oversizedHuman: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := hubfixture.NewChange(t, hubfixture.Open(t, hubfixture.Config{}))
			var version, historical tracker.ChangeVersion
			if test.historicalReview {
				historical = f.PublishSource(t, "historical-version", "", func(input *tracker.ChangeVersionInput) []byte { return sourcetest.Source(t, input) })
			}
			if test.measuredShape || test.aggregatePressure {
				cfg := config.Default()
				cfg.Tracker.Kind = config.TrackerHubNative
				promptBytes := 48_469
				if test.aggregatePressure {
					promptBytes = 320 << 10
				}
				descriptor, err := config.ResolvePolicy(config.Workflow{Config: cfg, Prompt: strings.Repeat("p", promptBytes)})
				if err != nil {
					t.Fatal(err)
				}
				hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", descriptor)
				rules := f.Rules
				rules.PolicyID = descriptor.ID
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, f.Base+"/change-review-policy", hubfixture.AdminToken, tracker.ApproveChangeReviewPolicy{Mutation: tracker.Mutation{IdempotencyKey: "aggregate-rules"}, ExpectedID: f.Rules.ID, Policy: rules}), http.StatusOK)
				if test.aggregatePressure {
					body := f.Issue.Body + strings.Repeat("<", (64<<10)-len(f.Issue.Body))
					if test.fragmentBody {
						body = f.Issue.Body + strings.Repeat("<", 153<<10) + strings.Repeat("b", (256<<10)-len(f.Issue.Body)-(153<<10))
					}
					update := tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "aggregate-body"}, ExpectedRevision: f.Issue.Revision, Body: &body}
					encoded, err := json.Marshal(update)
					if err != nil || len(encoded) >= hubapi.MaxAPIRequestBodyBytes {
						t.Fatalf("illegal issue request: %d, %v", len(encoded), err)
					}
					hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPatch, f.Base+"/work-items/"+string(f.Issue.WorkItemID), f.Token, update), http.StatusOK)
				}
				input := hubfixture.ChangeInput()
				input.PolicyID = descriptor.ID
				bundle := sourcetest.Source(t, &input)
				input.Validation = &gate.CommandResult{Command: "make check-land", HeadSHA: input.HeadSHA, TreeSHA: strings.Repeat("d", 40), DurationNS: 1, Output: strings.Repeat("v", 64_000) + strings.Repeat("<", 450)}
				response := f.Hub.Request(t, http.MethodPost, f.Path+"/versions", f.Token, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "retained-version"}, ChangeVersionInput: input, SourceBundle: bundle})
				hubfixture.RequireStatus(t, response, http.StatusOK)
				hubfixture.Decode(t, response, &version)
				worker := f.Worker(t, "retained-worker")
				lease := changesAClaimAttempt(t, f.Native, worker, "retained-machine", "retained-session", f.Issue.WorkItemID, descriptor.ID)
				start := hubfixture.StartedEvent(lease)
				itemPath := f.Base + "/work-items/" + string(f.Issue.WorkItemID)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, itemPath+"/events", worker, start), http.StatusOK)
				finish := start
				finish.Type, finish.IdempotencyKey, finish.Data.Sequence, finish.Data.Outcome = "run.finished", "finish", 2, "succeeded"
				finish.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "completed", Validation: &gate.CommandResult{Command: "make check-land", HeadSHA: version.HeadSHA, TreeSHA: strings.Repeat("d", 40), DurationNS: 1, Output: strings.Repeat("v", 64_000) + strings.Repeat("<", 1000)}}
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, itemPath+"/events", worker, finish), http.StatusOK)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/leases/"+string(lease.ID)+"/release", worker, tracker.NativeLeaseMutation{FencingToken: lease.FencingToken, Reason: "completed"}), http.StatusNoContent)
				if test.measuredShape {
					hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, itemPath+"/comments", f.Token, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "discussion"}, Body: strings.Repeat("d", 32_080)}), http.StatusOK)
				}
			} else {
				version = f.PublishSource(t, "retained-version", historical.ID, func(input *tracker.ChangeVersionInput) []byte { return sourcetest.Source(t, input) })
			}
			automatic := func(id, verdict string, source bool, bytes int) tracker.ChangeReview {
				result := &gate.ValidatorResult{SessionID: 42, VersionID: version.ID, Repository: version.Repository, BaseSHA: version.BaseSHA, HeadSHA: version.HeadSHA, Submitted: true, Verdict: verdict, Attribution: "unknown", Commands: []gate.CommandResult{{Command: "make check-land", Output: strings.Repeat("x", bytes), Attribution: "unknown"}}}
				review := tracker.ChangeReview{ID: id, VersionID: version.ID, Decision: "approved", Actor: tracker.Actor{Kind: "runner", PrincipalID: "worker"}, CreatedAt: version.CreatedAt}
				if source {
					review.ImplementationReview = result
				} else {
					review.Validator = result
				}
				switch verdict {
				case "wait":
					review.Decision = "commented"
				case "rework":
					review.Decision = "changes_requested"
				}
				return review
			}
			human := tracker.ChangeReview{ID: "review_human", VersionID: version.ID, Decision: "changes_requested", Body: "Preserve the existing behavior.", Actor: tracker.Actor{Kind: "human", PrincipalID: "reviewer"}, CreatedAt: version.CreatedAt}
			bot := tracker.ChangeReview{ID: "review_codex", VersionID: version.ID, Decision: "commented", Body: "Independent source feedback.", Actor: tracker.Actor{Kind: "bot", PrincipalID: "codex"}, CreatedAt: version.CreatedAt}
			if test.oversizedHuman {
				human.Body = strings.Repeat("h", 1<<20)
			}
			var history, want []tracker.ChangeReview
			if !test.ordinaryOnly {
				for i := range 5 {
					history = append(history, automatic(fmt.Sprintf("review_superseded_%d", i), "pass", i%2 == 0, 150<<10))
					if i == 1 {
						history = append(history, human)
						want = append(want, human)
					}
				}
				bytes := 160 << 10
				if test.oversizedSource {
					bytes = 1 << 20
				}
				if test.measuredShape {
					bytes = 579_328
				}
				source := automatic("review_latest_source", test.sourceVerdict, true, bytes)
				verdict := test.acceptanceVerdict
				if verdict == "" {
					verdict = "pass"
				}
				bytes = 160 << 10
				if test.oversizedAcceptance {
					bytes = 1 << 20
				}
				if test.measuredShape {
					bytes = 285_066
				}
				acceptance := automatic("review_latest_acceptance", verdict, false, bytes)
				if test.sourceAfterValidator {
					history = append(history, acceptance, bot, source)
					want = append(want, acceptance, bot, source)
				} else {
					history = append(history, source, bot, acceptance)
					want = append(want, source, bot, acceptance)
				}
			} else {
				history, want = []tracker.ChangeReview{human, bot}, []tracker.ChangeReview{human, bot}
			}
			if test.historicalReview {
				review := bot
				review.ID, review.VersionID, review.Decision = "review_historical", historical.ID, "changes_requested"
				history = append(history, review)
			}
			if test.historyPressure {
				for i := range 96 {
					review := bot
					review.ID = fmt.Sprintf("review_context_%d", i)
					history = append(history, review)
					want = append(want, review)
				}
			}
			evidence := make([]eventstore.Evidence, 0, len(history))
			content := eventstore.NewContent(f.Hub.Config.RunDetails)
			for _, review := range history {
				raw, err := json.Marshal(review)
				if err != nil {
					t.Fatal(err)
				}
				row, err := content.PrepareEvidence(t.Context(), eventstore.Evidence{OrganizationID: f.Project.OrganizationID, ChangeID: f.Change.ID, Kind: "review"}, raw)
				if err != nil {
					t.Fatal(err)
				}
				evidence = append(evidence, row)
			}
			if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				for _, row := range evidence {
					if _, err := w.AppendEvidence(t.Context(), row); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if test.aggregatePressure {
				for i := range 3 {
					response := f.Hub.Request(t, http.MethodPost, f.Path+"/versions/"+version.ID+"/reviews", f.Token, tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("aggregate-review-%d", i)}, Decision: "commented", Body: strings.Repeat("r", 60<<10)})
					hubfixture.RequireStatus(t, response, http.StatusOK)
					var review tracker.ChangeReview
					hubfixture.Decode(t, response, &review)
					history = append(history, review)
					want = append(want, review)
				}
				for i := range 2 {
					hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(f.Issue.WorkItemID)+"/comments", f.Token, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("aggregate-comment-%d", i)}, Body: strings.Repeat("c", 60<<10)}), http.StatusOK)
				}
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Path+"/discussion", f.Token, tracker.DiscussChange{Mutation: tracker.Mutation{IdempotencyKey: "aggregate-discussion"}, VersionID: version.ID, Body: strings.Repeat("d", 50<<10)}), http.StatusOK)
			}
			before := f.Detail(t)
			if !reflect.DeepEqual(before.Reviews, history) {
				t.Fatal("stored review history did not match the retained fixture")
			}
			server := httptest.NewServer(f.Hub.Handler())
			t.Cleanup(server.Close)
			client, err := hubclient.New(hubclient.Config{URL: server.URL, TokenSource: func() string { return f.Token }, HTTPClient: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			native, err := client.Native(f.Project.OrganizationID, f.Project.ID)
			if err != nil {
				t.Fatal(err)
			}
			raw := f.Hub.Request(t, http.MethodGet, "/api/v2/organizations/"+string(f.Project.OrganizationID)+"/projects/"+string(f.Project.ID)+"/work-items/"+string(f.Issue.WorkItemID)+"?view=recovery", f.Token, nil)
			t.Logf("recovery route bytes=%d reviews=%d", raw.Body.Len(), len(want))
			var exact tracker.NativeRecovery
			if test.measuredShape && raw.Body.Len() <= 1<<20 {
				t.Fatal("measured retained evidence did not reproduce the response refusal")
			}
			hubfixture.Decode(t, raw, &exact)
			var bodyCursor string
			if test.aggregatePressure {
				path := f.Base + "/work-items/" + string(f.Issue.WorkItemID) + "?view=recovery"
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Header.Set("Authorization", "Bearer "+f.Token)
				req.Header.Set("X-Detent-Recovery-Projection", "bounded")
				req.Header.Set("X-Detent-Recovery-Body", "fragments")
				wire := httptest.NewRecorder()
				f.Hub.Handler().ServeHTTP(wire, req)
				hubfixture.RequireStatus(t, wire, http.StatusOK)
				if wire.Body.Len() > 1<<20 {
					t.Fatalf("aggregate response exceeds SDK limit: %d", wire.Body.Len())
				}
				var projected tracker.NativeRecovery
				hubfixture.Decode(t, wire, &projected)
				if test.fragmentBody && (projected.Read == nil || projected.Read.IssueBody == nil || projected.Issue.Body != "") {
					t.Fatal("near-limit body did not use required record continuation")
				}
				if projected.Read != nil && projected.Read.IssueBody != nil {
					bodyCursor = projected.Read.IssueBody.Cursor
				}
				legacy := f.Hub.Request(t, http.MethodGet, path+"&projection=bounded", f.Token, nil)
				if legacy.Code == http.StatusOK {
					var oldClient tracker.NativeRecovery
					hubfixture.Decode(t, legacy, &oldClient)
					if oldClient.Issue.Body != exact.Issue.Body || legacy.Body.Len() > 1<<20 || oldClient.Read != nil && oldClient.Read.IssueBody != nil {
						t.Fatal("older SDK received incomplete or oversized successful recovery")
					}
				} else {
					hubfixture.RequireStatus(t, legacy, http.StatusUnprocessableEntity)
				}
				t.Logf("legacy=%d bounded=%d bodyFragments=%t", raw.Body.Len(), wire.Body.Len(), projected.Read != nil && projected.Read.IssueBody != nil)
			}
			recovery, err := native.Recovery(t.Context(), f.Issue.WorkItemID)
			if err != nil {
				t.Fatalf("retained review evidence blocked Recovery: %v", err)
			}
			if recovery.ChangeDetail == nil || !reflect.DeepEqual(recovery.ChangeDetail.Summary, before.Summary) || !reflect.DeepEqual(recovery.Issue, exact.Issue) || !reflect.DeepEqual(recovery.Change, exact.Change) || recovery.SourceAttemptID != exact.SourceAttemptID {
				t.Fatal("Recovery changed source or summary authority")
			}
			for _, version := range recovery.ChangeDetail.Versions {
				var want tracker.ChangeVersion
				for _, original := range before.Versions {
					if original.ID == version.ID {
						want = original
					}
				}
				if recovery.Read != nil && slices.Contains(recovery.Read.Omitted, "change_detail.versions.policy") {
					if version.Policy.ID != want.Policy.ID || !reflect.DeepEqual(version.Policy.Gates, want.Policy.Gates) || version.Policy.SourceRevision != want.Policy.SourceRevision {
						t.Fatal("projected policy lost identity or gates")
					}
					version.Policy, want.Policy = policy.Descriptor{}, policy.Descriptor{}
				}
				version.Validation, want.Validation = nil, nil
				if !reflect.DeepEqual(version, want) {
					t.Fatal("Recovery changed immutable source or frozen policy")
				}
			}
			for _, review := range recovery.ChangeDetail.Reviews {
				var original tracker.ChangeReview
				for _, candidate := range want {
					if candidate.ID == review.ID {
						original = candidate
					}
				}
				for _, pair := range [][2]*gate.ValidatorResult{{review.ImplementationReview, original.ImplementationReview}, {review.Validator, original.Validator}} {
					if pair[0] == nil || pair[1] == nil {
						continue
					}
					got, expected := *pair[0], *pair[1]
					got.Commands, expected.Commands = nil, nil
					if !reflect.DeepEqual(got, expected) || !pair[0].Commands[0].OutputTruncated || len(pair[0].Commands[0].Output) > 4096 {
						t.Fatal("bounded review lost verdict, version, criteria or output provenance")
					}
				}
				review.ImplementationReview, review.Validator = nil, nil
				original.ImplementationReview, original.Validator = nil, nil
				if !reflect.DeepEqual(review, original) {
					t.Fatalf("bounded review changed feedback identity, body or decision: got id=%s version=%s decision=%s actor=%+v created=%s body=%d bytes, want id=%s version=%s decision=%s actor=%+v created=%s body=%d bytes", review.ID, review.VersionID, review.Decision, review.Actor, review.CreatedAt, len(review.Body), original.ID, original.VersionID, original.Decision, original.Actor, original.CreatedAt, len(original.Body))
				}
			}
			if !test.ordinaryOnly {
				ids := map[string]bool{}
				for _, review := range recovery.ChangeDetail.Reviews {
					ids[review.ID] = true
				}
				if !ids["review_latest_source"] || !ids["review_latest_acceptance"] {
					t.Fatal("bounded context lost authoritative review criteria")
				}
			}
			seen := map[string]bool{}
			var record []byte
			cursor := ""
			for pages := 0; ; pages++ {
				if pages > 10*len(history)+32 {
					t.Fatal("record continuation did not terminate")
				}
				page, err := native.RecoveryEvidence(t.Context(), f.Issue.WorkItemID, cursor)
				if err != nil {
					t.Fatal(err)
				}
				if page.Section == "complete" {
					break
				}
				if page.Offset != int64(len(record)) || len(page.Data) > 256<<10 {
					t.Fatal("record continuation lost progress or response bound")
				}
				record = append(record, page.Data...)
				if int64(len(record)) == page.TotalBytes {
					digest := sha256.Sum256(record)
					if hex.EncodeToString(digest[:]) != page.SHA256 {
						t.Fatal("record digest mismatch")
					}
					if page.Section == "reviews" {
						var review tracker.ChangeReview
						if err := json.Unmarshal(record, &review); err != nil {
							t.Fatal(err)
						}
						for _, original := range history {
							if original.ID == review.ID && page.VersionID == original.VersionID && reflect.DeepEqual(original, review) {
								seen[review.ID] = true
							}
						}
					}
					if page.Section == "versions" {
						var version tracker.ChangeVersion
						if err := json.Unmarshal(record, &version); err != nil {
							t.Fatal(err)
						}
						var original tracker.ChangeVersion
						for _, candidate := range before.Versions {
							if candidate.ID == version.ID {
								original = candidate
							}
						}
						if !reflect.DeepEqual(version, original) {
							t.Fatal("retained source, policy or validation was not retrievable")
						}
					}
					record = nil
				}
				cursor = page.NextCursor
			}
			if len(seen) != len(history) {
				t.Fatal("retained reviews were not completely retrievable")
			}
			if after := f.Detail(t); !reflect.DeepEqual(after, before) {
				t.Fatal("Recovery altered complete durable Change evidence")
			}
			if test.fragmentBody {
				path := f.Base + "/work-items/" + string(f.Issue.WorkItemID) + "?view=recovery&limit=1&cursor=" + url.QueryEscape(bodyCursor)
				first := f.Hub.Request(t, http.MethodGet, path, f.Token, nil)
				hubfixture.RequireStatus(t, first, http.StatusOK)
				var fragment tracker.NativeRecovery
				hubfixture.Decode(t, first, &fragment)
				if fragment.Continuation == nil || fragment.Continuation.Revision != exact.Issue.Revision || fragment.Continuation.Section != "issue_body" {
					t.Fatal("required body continuation lost revision binding")
				}
				other := f.Create(t, "separate recovery item")
				foreign := f.Base + "/work-items/" + string(other.WorkItemID) + "?view=recovery&limit=1&cursor=" + url.QueryEscape(bodyCursor)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, foreign, f.Token, nil), http.StatusUnprocessableEntity)
				updated := exact.Issue.Body + "changed"
				updated = updated[len("changed"):]
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPatch, f.Base+"/work-items/"+string(f.Issue.WorkItemID), f.Token, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "edit-required-body"}, ExpectedRevision: exact.Issue.Revision, Body: &updated}), http.StatusOK)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, path, f.Token, nil), http.StatusConflict)
				next := f.Base + "/work-items/" + string(f.Issue.WorkItemID) + "?view=recovery&limit=1&cursor=" + url.QueryEscape(fragment.Continuation.NextCursor)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, next, f.Token, nil), http.StatusConflict)
			}
			if test.measuredShape {
				path := f.Base + "/work-items/" + string(f.Issue.WorkItemID) + "?view=recovery&limit=1"
				response := f.Hub.Request(t, http.MethodGet, path, f.Token, nil)
				if response.Body.Len() > 1<<20 {
					t.Fatal("continued response exceeded client memory bound")
				}
				var page tracker.NativeRecovery
				hubfixture.Decode(t, response, &page)
				if page.Continuation == nil || page.Continuation.NextCursor == "" || len(page.Continuation.Data) > 256<<10 {
					t.Fatal("oversized recovery did not provide a bounded continuation")
				}
				cursor := url.QueryEscape(page.Continuation.NextCursor)
				other := f.Create(t, "second item")
				otherPath := f.Base + "/work-items/" + string(other.WorkItemID) + "?view=recovery&limit=1&cursor=" + cursor
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, otherPath, f.Token, nil), http.StatusUnprocessableEntity)
				otherToken := f.Worker(t, "other-reader")
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, path+"&cursor="+cursor, otherToken, nil), http.StatusUnprocessableEntity)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(f.Issue.WorkItemID)+"/comments", f.Token, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "new-discussion"}, Body: "New human context"}), http.StatusOK)
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodGet, path+"&cursor="+cursor, f.Token, nil), http.StatusOK)
			}
		})
	}
}

func TestChangeVersionsAndEvidenceSurviveRestart(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	config := hubfixture.Config{Clock: func() time.Time { return now }}
	f := hubfixture.NewChange(t, hubfixture.Open(t, config))
	if detail := f.Detail(t); detail.Summary.Status != "draft" || len(detail.Versions) != 0 {
		t.Fatalf("draft = %#v", detail)
	}
	input := hubfixture.ChangeInput()
	legacyVisual := tracker.ChangeArtifact{Kind: "artifact", URI: "https://example.test/screenshot.png", SHA256: policy.Digest([]byte("image")), Availability: "available"}
	input.Artifacts = append(input.Artifacts, legacyVisual)
	input.ReviewDispositions = []tracker.ReviewDisposition{
		{HeadSHA: input.HeadSHA, ThreadID: "T1", Disposition: "fixed", Evidence: "source.go:17 and regression passes"},
		{HeadSHA: input.HeadSHA, ThreadID: "T2", Disposition: "dismissed", Evidence: "source.go:29 already checks the head"},
	}
	request := tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "v1"}, ChangeVersionInput: input}
	response := f.Hub.Request(t, http.MethodPost, f.Path+"/versions", f.Token, request)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var first tracker.ChangeVersion
	hubfixture.Decode(t, response, &first)
	response = f.Hub.Request(t, http.MethodPost, f.Path+"/versions", f.Token, request)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var duplicate tracker.ChangeVersion
	hubfixture.Decode(t, response, &duplicate)
	if duplicate.ID != first.ID {
		t.Fatal("retry changed immutable identity")
	}
	path := f.Path + "/versions/" + first.ID
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/reviews", f.Token, tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: "approval"}, Decision: "approved", Body: "https://figma.com/design/example"}), http.StatusOK)
	checkRequest := hubfixture.CheckResult(first)
	checkRequest.Evidence = append(checkRequest.Evidence, legacyVisual)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/checks", f.Token, checkRequest), http.StatusOK)
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		record, err := w.ProjectRecord(t.Context(), f.Project.ID)
		if err != nil {
			return err
		}
		return w.UpdateProjectContent(t.Context(), f.Project.ID, record.Core.ContentSettingsRevision, true)
	}); err != nil {
		t.Fatal(err)
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Path+"/versions", f.Token, request), http.StatusOK)
	if summary := f.Detail(t).Summary; summary.NativeReview != "approved" || summary.Checks != "success" || summary.Status != "reviewed" || summary.ExternalReview != "not_linked" {
		t.Fatalf("reviewed summary = %#v", summary)
	}
	now = now.Add(time.Hour)
	if summary := f.Detail(t).Summary; summary.Checks != "stale" || summary.Status == "reviewed" {
		t.Fatalf("expired evidence = %#v", summary)
	}
	second := f.Publish(t, "v2", first.ID)
	for _, test := range []struct {
		name     string
		expected string
		status   int
	}{
		{"stale expected current", first.ID, http.StatusConflict},
		{"missing expected current", "", http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Path+"/versions", f.Token, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: test.name}, ExpectedVersionID: test.expected, ChangeVersionInput: hubfixture.ChangeInput()}), test.status)
		})
	}
	late := checkRequest
	late.IdempotencyKey = "late-replay"
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/checks", f.Token, late), http.StatusOK)
	for _, statement := range []string{"UPDATE change_versions SET number = 10 WHERE organization_id=$1 AND change_id=$2", "DELETE FROM change_versions WHERE organization_id=$1 AND change_id=$2", "UPDATE change_evidence SET kind = 'review' WHERE organization_id=$1 AND change_id=$2", "DELETE FROM change_evidence WHERE organization_id=$1 AND change_id=$2"} {
		_, err := f.Hub.Admin.ExecContext(t.Context(), statement, f.Project.OrganizationID, f.Change.ID)
		if err == nil {
			t.Fatalf("immutable storage accepted %s", statement)
		}
		var refusal *pgconn.PgError
		if !errors.As(err, &refusal) || refusal.Code != "23514" {
			t.Fatalf("immutable storage failed without its integrity refusal: %v", err)
		}
	}
	if err := f.Hub.Service.Close(); err != nil {
		t.Fatal(err)
	}
	f.Hub.Service = f.Hub.Reopen(t).Service
	detail := f.Detail(t)
	if detail.Change.ID != f.Change.ID || detail.Change.CurrentVersion != second.ID || len(detail.Versions) != 2 || detail.Summary.NativeReview != "stale" || detail.Summary.Checks != "missing" || len(detail.Checks) != 1 {
		t.Fatalf("restarted version history = %#v", detail)
	}
	if !reflect.DeepEqual(detail.Versions[0].Artifacts, input.Artifacts) || !reflect.DeepEqual(detail.Checks[0].Evidence, checkRequest.Evidence) {
		t.Fatal("policy toggle changed historical visual evidence")
	}
	if !reflect.DeepEqual(detail.Versions[0].ReviewDispositions, input.ReviewDispositions) || len(detail.Versions[1].ReviewDispositions) != 0 {
		t.Fatalf("review dispositions lost their immutable version binding: %+v", detail.Versions)
	}
}

func TestChangeCIRejectsForgedAndReplayedResults(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewChange(t, hubfixture.Open(t, hubfixture.Config{}))
	version := f.Publish(t, "v1", "")
	path := f.Path + "/versions/" + version.ID
	worker := f.Worker(t, "untrusted")
	for _, test := range []struct {
		name string
		edit func(*tracker.SubmitChangeCheck)
	}{
		{"head", func(r *tracker.SubmitChangeCheck) { r.HeadSHA = strings.Repeat("f", 40) }},
		{"run", func(r *tracker.SubmitChangeCheck) { r.RunID = hubapi.NewID("run") }},
		{"check run", func(r *tracker.SubmitChangeCheck) { r.CheckRunID = hubapi.NewID("check") }},
		{"policy", func(r *tracker.SubmitChangeCheck) { r.PolicyID = "other" }},
		{"config", func(r *tracker.SubmitChangeCheck) { r.ConfigDigest = policy.Digest([]byte("forged")) }},
		{"workflow", func(r *tracker.SubmitChangeCheck) { r.WorkflowID = "other.yml" }},
		{"workflow contents", func(r *tracker.SubmitChangeCheck) { r.WorkflowSHA256 = policy.Digest([]byte("forged")) }},
		{"source", func(r *tracker.SubmitChangeCheck) { r.Source = "customer" }},
		{"no evidence", func(r *tracker.SubmitChangeCheck) { r.Evidence = nil }},
		{"raw source", func(r *tracker.SubmitChangeCheck) { r.Evidence[0].URI = "data:text/plain,source" }},
		{"incomplete", func(r *tracker.SubmitChangeCheck) { r.Conclusion = "pending" }},
		{"old completion", func(r *tracker.SubmitChangeCheck) { r.CompletedAt = version.CreatedAt.Add(-time.Second) }},
		{"future completion", func(r *tracker.SubmitChangeCheck) { r.CompletedAt = time.Now().Add(time.Hour) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := hubfixture.CheckResult(version)
			request.IdempotencyKey = test.name
			test.edit(&request)
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/checks", f.Token, request), http.StatusUnprocessableEntity)
		})
	}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/checks", worker, hubfixture.CheckResult(version)), http.StatusUnprocessableEntity)
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/reviews", worker, tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: "self-review"}, Decision: "approved"}), http.StatusForbidden)
	request := hubfixture.CheckResult(version)
	request.Conclusion = "failure"
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/checks", f.Token, request), http.StatusOK)
	request.IdempotencyKey = "alter-terminal"
	request.Conclusion = "success"
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/checks", f.Token, request), http.StatusConflict)
	request.IdempotencyKey = "check"
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/checks", f.Token, request), http.StatusConflict)
	if summary := f.Detail(t).Summary; summary.Checks != "failure" {
		t.Fatalf("failed evidence was upgraded: %#v", summary)
	}
}

func TestChangeVersionConcurrentPublication(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewChange(t, hubfixture.Open(t, hubfixture.Config{}))
	var group sync.WaitGroup
	statuses := make(chan int, 2)
	for _, key := range []string{"first", "second"} {
		group.Go(func() {
			response := f.Hub.Request(t, http.MethodPost, f.Path+"/versions", f.Token, tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: key}, ChangeVersionInput: hubfixture.ChangeInput()})
			statuses <- response.Code
		})
	}
	group.Wait()
	close(statuses)
	counts := map[int]int{}
	for status := range statuses {
		counts[status]++
	}
	if counts[http.StatusOK] != 1 || counts[http.StatusConflict] != 1 || len(f.Detail(t).Versions) != 1 {
		t.Fatalf("concurrent publish statuses = %v", counts)
	}
}

func TestChangeWorkerRequiresCurrentAttempt(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewChange(t, hubfixture.Open(t, hubfixture.Config{}))
	worker := f.Worker(t, "worker")
	lease := changesAClaimAttempt(t, f.Native, worker, "machine", "session", f.Issue.WorkItemID)
	event := hubfixture.StartedEvent(lease)
	event.Data.Identity.Role, event.Data.MachineID = "code", lease.MachineID
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(f.Issue.WorkItemID)+"/events", worker, event), http.StatusOK)
	input := hubfixture.ChangeInput()
	input.RunID, input.AttemptID = event.Data.RunID, event.Data.AttemptID
	bundle := sourcetest.Source(t, &input)
	diff := tracker.AttemptDiffRequest{Producer: tracker.DiffProducer{Kind: tracker.DiffSourceAttempt, ID: event.Data.AttemptID, LeaseID: lease.ID, FencingToken: lease.FencingToken}, Generation: tracker.DiffGeneration{Source: tracker.DiffSourceAttempt, Seq: 1}, BaseSHA: input.BaseSHA, HeadSHA: input.HeadSHA}
	hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Base+"/attempts/"+event.Data.AttemptID+"/diff", worker, diff), http.StatusAccepted)
	for _, test := range []struct {
		name string
		edit func(*tracker.PublishChangeVersion)
		want int
	}{
		{"missing fence", func(r *tracker.PublishChangeVersion) { r.LeaseID = "" }, http.StatusConflict},
		{"stale fence", func(r *tracker.PublishChangeVersion) { r.FencingToken++ }, http.StatusConflict},
		{"stale fence before invalid source", func(r *tracker.PublishChangeVersion) { r.FencingToken++; r.SourceBundle = []byte("invalid pack") }, http.StatusConflict},
		{"unrelated run", func(r *tracker.PublishChangeVersion) { r.RunID = hubapi.NewID("run") }, http.StatusNotFound},
		{"missing run", func(r *tracker.PublishChangeVersion) { r.RunID, r.AttemptID = "", "" }, http.StatusUnprocessableEntity},
		{"changed source bytes", func(r *tracker.PublishChangeVersion) { r.SourceBundle = []byte("other source") }, http.StatusUnprocessableEntity},
		{"wrong source base", func(r *tracker.PublishChangeVersion) { r.Source.BaseSHA = r.HeadSHA }, http.StatusUnprocessableEntity},
		{"wrong source head", func(r *tracker.PublishChangeVersion) { r.Source.HeadSHA = r.BaseSHA }, http.StatusUnprocessableEntity},
		{"missing source metadata", func(r *tracker.PublishChangeVersion) { r.Source = nil }, http.StatusUnprocessableEntity},
		{"current", func(_ *tracker.PublishChangeVersion) {}, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: test.name, LeaseID: lease.ID, FencingToken: lease.FencingToken}, ChangeVersionInput: input, SourceBundle: bundle}
			source := *input.Source
			request.Source = &source
			test.edit(&request)
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, f.Path+"/versions", worker, request), test.want)
		})
	}
	data, err := json.Marshal(f.Detail(t))
	if err != nil || !strings.Contains(string(data), event.Data.AttemptID) {
		t.Fatalf("version lost linked run: %s, %v", data, err)
	}
}
