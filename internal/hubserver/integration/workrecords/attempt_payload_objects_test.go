package workrecords_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/coreimport"
	"github.com/digitaldrywood/detent/internal/hubserver/coreimport/coreimporttest"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type conversationContentFixture struct {
	mu           sync.Mutex
	objects      map[string][]byte
	publications int
}

func (f *conversationContentFixture) PublishContent(_ context.Context, organization string, content []byte) (attachment.ArchiveReference, error) {
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(content))
	if err != nil {
		return ref, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.objects == nil {
		f.objects = map[string][]byte{}
	}
	f.publications++
	f.objects[ref.Key] = bytes.Clone(content)
	return ref, nil
}

func (f *conversationContentFixture) ReadContent(_ context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if ref.Validate(organization) != nil {
		return nil, attachment.ErrInvalid
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.objects[ref.Key]
	if !ok {
		return nil, artifact.ErrMissing
	}
	return bytes.Clone(data), nil
}

func (f *conversationContentFixture) publicationCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.publications
}

type conversationDispatchFunc func(context.Context, tenantstore.Writer, tracker.ProjectID, string, leasestore.Fence, time.Time) error

func (f conversationDispatchFunc) RequestDispatch(ctx context.Context, writer tenantstore.Writer, project tracker.ProjectID, item string, fence leasestore.Fence, at time.Time) error {
	return f(ctx, writer, project, item, fence, at)
}

func (f conversationDispatchFunc) QueueDispatch(ctx context.Context, writer tenantstore.Writer, project tracker.ProjectID, item string, fence leasestore.Fence, at time.Time) error {
	return f(ctx, writer, project, item, fence, at)
}

type claimedAttemptFixture struct {
	hubfixture.Native
	issue   tracker.NativeIssue
	worker  string
	lease   tracker.NativeLease
	run     string
	attempt string
	policy  string
}

func newClaimedAttemptFixture(t *testing.T, cfg hubfixture.Config) claimedAttemptFixture {
	t.Helper()
	f := hubfixture.NewDefaultNative(t, cfg)
	hubfixture.ApprovePolicy(t, f.Hub, f.Base+"/policy", hubfixture.Policy())
	issue := f.Create(t, "payload work")
	worker := f.Worker(t, "worker")
	lease := claimNativeAttempt(t, f, worker, "machine", "session", issue.WorkItemID)
	return claimedAttemptFixture{
		Native:  f,
		issue:   issue,
		worker:  worker,
		lease:   lease,
		run:     hubapi.NewID("run"),
		attempt: hubapi.NewID("attempt"),
		policy:  lease.PolicyID,
	}
}

func payloadEvidenceFixture(t *testing.T, h *hubfixture.Hub, organization tracker.OrganizationID, change, version, kind, source string, value any) eventstore.Evidence {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	row := eventstore.Evidence{OrganizationID: organization, ChangeID: change, Kind: kind}
	if version != "" {
		row.VersionID = &version
	}
	if source != "" {
		row.SourceKey = &source
	}
	row, err = eventstore.NewContent(h.Config.RunDetails).PrepareEvidence(t.Context(), row, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		var err error
		row, err = w.AppendEvidence(t.Context(), row)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return row
}

func TestEvidencePayloadSizeAndReadEquivalence(t *testing.T) {
	t.Parallel()
	h := hubfixture.Open(t, hubfixture.Config{})
	f := hubfixture.NewChange(t, h)
	version := f.Publish(t, "payload-version", "")
	var inlineBytes int
	for _, size := range []int{32, 256 << 10} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			review := tracker.ChangeReview{ID: hubapi.NewID("review"), VersionID: version.ID, Decision: "commented", Body: strings.Repeat("x", size), CreatedAt: h.Now().UTC()}
			row := payloadEvidenceFixture(t, h, f.Project.OrganizationID, f.Change.ID, version.ID, "review", review.ID, review)
			stored := len(row.PayloadObjectKey) + len(row.PayloadSHA256)
			if inlineBytes != 0 && stored != inlineBytes {
				t.Errorf("inline payload grew from %d to %d bytes", inlineBytes, stored)
			}
			inlineBytes = stored
			var got, legacy tracker.ChangeReview
			archived, err := eventstore.NewContent(h.Config.RunDetails).Evidence(t.Context(), row)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(archived, &got); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(review)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &legacy); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, legacy) {
				t.Fatal("object-backed evidence differs from legacy reads")
			}
			detail := f.Detail(t)
			if got := detail.Reviews[len(detail.Reviews)-1]; got.ID != review.ID || got.Body != review.Body {
				t.Fatal("API lost evidence body")
			}
			queries := []string{"?view=recovery", "?view=recovery&detail=full"}
			if size < 128<<10 {
				queries = append(queries, "?view=recovery&projection=bounded")
			}
			for _, query := range queries {
				t.Run(query, func(t *testing.T) {
					response := h.Request(t, http.MethodGet, f.Base+"/work-items/"+string(f.Issue.WorkItemID)+query, f.Token, nil)
					hubfixture.RequireStatus(t, response, http.StatusOK)
					var recovery tracker.NativeRecovery
					hubfixture.Decode(t, response, &recovery)
					if recovery.ChangeDetail == nil || len(recovery.ChangeDetail.Reviews) == 0 {
						t.Fatal("recovery lost Change evidence")
					}
					got := recovery.ChangeDetail.Reviews[len(recovery.ChangeDetail.Reviews)-1]
					if got.ID != review.ID || got.Body != review.Body {
						t.Fatal("recovery lost the full review body")
					}
				})
			}
			for _, mode := range []string{"query", "header"} {
				t.Run("summary/"+mode, func(t *testing.T) {
					path := f.Base + "/work-items/" + string(f.Issue.WorkItemID) + "?view=recovery"
					if mode == "query" {
						path += "&detail=summary"
					}
					request := hubfixture.NewRequest(t, http.MethodGet, path, f.Token, nil)
					if mode == "header" {
						request.Header.Set("X-Detent-Recovery-Detail", "summary")
					}
					response := httptest.NewRecorder()
					h.Handler().ServeHTTP(response, request)
					hubfixture.RequireStatus(t, response, http.StatusOK)
					var recovery tracker.NativeRecovery
					hubfixture.Decode(t, response, &recovery)
					if recovery.Read == nil || !slices.Contains(recovery.Read.Omitted, "change_detail.reviews") || recovery.ChangeDetail == nil || len(recovery.ChangeDetail.Reviews) != 0 {
						t.Fatal("explicit summary recovery did not reduce Change evidence")
					}
				})
			}
		})
	}
}

func TestPayloadPreparationPreservesMutationIDs(t *testing.T) {
	t.Parallel()
	objects := &conversationContentFixture{}
	var dispatches atomic.Int64
	var expectedProject atomic.Pointer[tracker.ProjectID]
	h := hubfixture.Open(t, hubfixture.Config{
		Conversation: &conversations.ConversationConfig{Enabled: true, ControlQueueSize: 4, ArchiveContents: objects},
		ConversationDispatch: conversationDispatchFunc(func(_ context.Context, _ tenantstore.Writer, project tracker.ProjectID, item string, _ leasestore.Fence, _ time.Time) error {
			want := expectedProject.Load()
			if want == nil || project != *want || item == "" {
				t.Fatal("prepared mutation lost its issue scope")
			}
			dispatches.Add(1)
			return nil
		}),
	})
	f := hubfixture.NewNative(t, h, hubfixture.Primary, "conversation-payloads")
	expectedProject.Store(&f.Project.ID)
	cred, err := f.Credential(t, f.Token)
	if err != nil {
		t.Fatal(err)
	}
	previousID := ""
	for _, title := range []string{"Example first issue", "Example second issue"} {
		created := h.Request(t, http.MethodPost, f.Base+"/conversations", f.Token, map[string]any{"key": "create-" + title, "title": title})
		hubfixture.RequireStatus(t, created, http.StatusCreated)
		var detail struct {
			Conversation struct {
				ID string `json:"id"`
			} `json:"conversation"`
		}
		hubfixture.Decode(t, created, &detail)
		record := detail.Conversation
		linkPayload := map[string]any{
			"key":           "payload-mutation",
			"share_history": true,
			"issue":         map[string]any{"title": title, "description": "From the chat" + hubfixture.IssueContractSections},
		}
		response := h.Request(t, http.MethodPost, f.Base+"/conversations/"+record.ID+"/link", f.Token, linkPayload)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var firstID string
		if err := h.Admin.QueryRowContext(t.Context(), `SELECT id FROM conversation_audience_events WHERE organization_id=$1 AND conversation_id=$2 AND actor_principal_id=$3 AND from_visibility='private' AND to_visibility='shared'`, f.Project.OrganizationID, record.ID, cred.ID).Scan(&firstID); err != nil {
			t.Fatal(err)
		}
		if firstID == "" || firstID == previousID {
			t.Fatal("prepared mutations reused or omitted an audience ID")
		}
		publications := objects.publicationCount()
		replay := h.Request(t, http.MethodPost, f.Base+"/conversations/"+record.ID+"/link", f.Token, linkPayload)
		hubfixture.RequireStatus(t, replay, http.StatusOK)
		if response.Body.String() != replay.Body.String() {
			t.Fatal("archived mutation receipt changed IDs on replay")
		}
		if objects.publicationCount() != publications {
			t.Fatal("replaying a prepared mutation republished its payload")
		}
		var count int
		var replayID string
		if err := h.Admin.QueryRowContext(t.Context(), `SELECT count(*),min(id) FROM conversation_audience_events WHERE organization_id=$1 AND conversation_id=$2`, f.Project.OrganizationID, record.ID).Scan(&count, &replayID); err != nil {
			t.Fatal(err)
		}
		if count != 1 || replayID != firstID {
			t.Fatalf("payload preparation changed mutation ID from %s to %s across %d rows", firstID, replayID, count)
		}
		previousID = firstID
	}
	if dispatches.Load() != 0 {
		t.Fatalf("conversation link requested dispatch: dispatches=%d want=0", dispatches.Load())
	}
}

func TestPayloadPreparationRechecksLease(t *testing.T) {
	t.Parallel()
	var seconds atomic.Int64
	seconds.Store(time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC).Unix())
	var advanced atomic.Bool
	f := newClaimedAttemptFixture(t, hubfixture.Config{
		Clock: func() time.Time { return time.Unix(seconds.Load(), 0).UTC() },
		RunDetails: &memoryRunDetails{afterStore: func(attachment.ArchiveReference) {
			if advanced.CompareAndSwap(false, true) {
				seconds.Add(3600)
			}
		}},
	})
	advanced.Store(false)
	event := hubfixture.StartedEvent(f.lease)
	response := f.Hub.Request(t, http.MethodPost, f.Base+"/work-items/"+string(f.issue.WorkItemID)+"/events", f.worker, event)
	if response.Code < 400 {
		t.Fatalf("expired lease accepted after payload upload: %d", response.Code)
	}
	count := 0
	err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		_, err := r.Attempt(t.Context(), event.Data.AttemptID)
		if err == nil {
			count++
		}
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		return err
	})
	if err != nil || count != 0 {
		t.Fatalf("expired writer stored %d attempts: %v", count, err)
	}
}

func TestRunHistoryWritesOnlyObjectReferences(t *testing.T) {
	t.Parallel()
	for _, ordered := range []bool{false, true} {
		t.Run(fmt.Sprintf("ordered=%t", ordered), func(t *testing.T) {
			var f hubfixture.Native
			var data tracker.NativeRunData
			if ordered {
				current := newClaimedAttemptFixture(t, hubfixture.Config{})
				f = current.Native
				data = tracker.NativeRunData{Sequence: 1, LeaseID: current.lease.ID, FencingToken: current.lease.FencingToken, RunID: current.run, AttemptID: current.attempt, PolicyID: current.policy, Identity: &tracker.NativeExecutionIdentity{Role: "implement", Backend: "codex", Model: "gpt-6-astra"}}
				path := f.Base + "/work-items/" + string(current.issue.WorkItemID)
				rejected := tracker.NativeRunEvent{Mutation: tracker.Mutation{IdempotencyKey: "history-unordered-current"}, Type: "run.started", SchemaVersion: 1, Data: data}
				rejected.Data.Sequence = 0
				rejectedResponse := f.Hub.Request(t, http.MethodPost, path+"/events", current.worker, rejected)
				hubfixture.RequireStatus(t, rejectedResponse, http.StatusUnprocessableEntity)
				var refusal hubapi.APIErrorResponse
				hubfixture.Decode(t, rejectedResponse, &refusal)
				if refusal.Code != "invalid_request" {
					t.Fatalf("current unordered run refusal=%q", refusal.Code)
				}
				event := tracker.NativeRunEvent{Mutation: tracker.Mutation{IdempotencyKey: "history-started"}, Type: "run.started", SchemaVersion: 1, Data: data}
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/events", current.worker, event), http.StatusOK)
				data.Sequence++
				data.Outcome, data.CompletionBody = "succeeded", strings.Repeat("history detail", 1024)
				event = tracker.NativeRunEvent{Mutation: tracker.Mutation{IdempotencyKey: "history-finished"}, Type: "run.finished", SchemaVersion: 1, Data: data}
				hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPost, path+"/events", current.worker, event), http.StatusOK)
			} else {
				f = hubfixture.NewDefaultNative(t, hubfixture.Config{})
				source := coreimporttest.WorkItems(t, os.DirFS("../../../.."), f.Project.OrganizationID, f.Project.ID, false, coreimporttest.WorkItemBody())
				data = tracker.NativeRunData{AttemptID: "attempt_history_unordered", RunID: "run_history_unordered", LeaseID: "lease_history_unordered", FencingToken: 1, PolicyID: "policy_history_unordered", Outcome: "succeeded"}
				for _, suffix := range []string{"", "_second"} {
					run := data
					run.AttemptID += suffix
					actor, err := json.Marshal(tracker.Actor{Kind: "runner", PrincipalID: "historical-worker"})
					if err != nil {
						t.Fatal(err)
					}
					payload, err := json.Marshal(tracker.CollaborationData{Revision: 2, Run: &run})
					if err != nil {
						t.Fatal(err)
					}
					item := "wi_core_import" + suffix
					source.Add("collaboration_events", map[string]any{"id": "event_history_unordered" + suffix, "organization_id": f.Project.OrganizationID, "project_id": f.Project.ID, "work_item_id": item, "sequence": 3, "type": "run.finished", "schema_version": 1, "actor_json": string(actor), "data_json": string(payload), "recorded_at": "2026-10-02T01:00:00Z"})
					source.Set("issues", map[string]string{"native_id": item}, map[string]any{"event_sequence": 3})
				}
				count, err := coreimport.ImportCoreWorkItems(t.Context(), f.Hub.Repository, coreimport.CoreWorkItemImportSource{BundlePath: source.Write(), OrganizationID: f.Project.OrganizationID, ProjectID: f.Project.ID, Objects: f.Hub.Config.RunDetails})
				if err != nil || count != 2 {
					t.Fatalf("unordered historical run import count=%d error=%v", count, err)
				}
			}
			attempts := []string{data.AttemptID}
			if !ordered {
				attempts = append(attempts, data.AttemptID+"_second")
			}
			for _, attempt := range attempts {
				var row eventstore.Event
				if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
					var err error
					row, err = r.LatestRunEvent(t.Context(), f.Project.ID, attempt)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if row.Type != "run.finished" || !strings.HasPrefix(row.PayloadObjectKey, "orgs/") || row.PayloadBytes <= 0 || row.PayloadContentBytes <= 0 {
					t.Errorf("run history lacks an immutable object reference: %+v", row)
				}
				restored, err := eventstore.NewContent(f.Hub.Config.RunDetails).Event(t.Context(), row)
				if err != nil {
					t.Fatal(err)
				}
				if restored.Data.Run == nil || restored.Data.Run.CompletionBody != data.CompletionBody || restored.Data.Run.AttemptID != attempt || restored.Data.Run.Outcome != data.Outcome || restored.Data.Run.Sequence != data.Sequence {
					t.Fatal("object-backed history lost full run detail")
				}
			}
		})
	}
	t.Run("missing storage context", func(t *testing.T) {
		f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
		issue := f.Create(t, "history storage required")
		raw, err := json.Marshal(tracker.CollaborationEvent{ID: "event-missing-storage", OrganizationID: f.Project.OrganizationID, ProjectID: f.Project.ID, AggregateID: issue.WorkItemID, AggregateType: "issue", Type: "run.finished", SchemaVersion: 1, RecordedAt: f.Hub.Now(), Data: tracker.CollaborationData{Run: &tracker.NativeRunData{CompletionBody: "history detail"}}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = eventstore.NewContent(nil).PrepareEvent(t.Context(), f.Project.OrganizationID, raw)
		if !errors.Is(err, artifact.ErrStorage) {
			t.Fatalf("history write without storage context error=%v want storage failure", err)
		}
	})
}
