package hubserver

import (
	"database/sql"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type compactedEventRow struct {
	id, kind, key string
	bytes         int64
	compacted     bool
}

func readCompactedEventRows(t *testing.T, admin *sql.DB, organization tracker.OrganizationID) []compactedEventRow {
	t.Helper()
	rows, err := admin.QueryContext(t.Context(), `SELECT id,type,payload_object_key,payload_bytes,compacted_at IS NOT NULL FROM collaboration_events WHERE organization_id=$1 ORDER BY sequence`, organization)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var events []compactedEventRow
	for rows.Next() {
		var event compactedEventRow
		if err := rows.Scan(&event.id, &event.kind, &event.key, &event.bytes, &event.compacted); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return events
}

func TestEventPayloadCompactionSummarizesSupersededObservations(t *testing.T) {
	t.Parallel()
	first := newTerminalAttemptFixture(t)
	var lateStatuses []int
	for index, closed := range []time.Duration{issueStorageArchiveAge + time.Hour, issueStorageArchiveAge - 3*time.Hour} {
		a := first
		if index > 0 {
			a = newTerminalAttemptFixture(t, first)
		}
		organization := a.project.OrganizationID
		runtime := a.runtime
		a.runtime = func(phase string) *tracker.NativeRuntimeObservation {
			r := runtime(phase)
			r.Validation = &gate.CommandResult{Command: "focused test", HeadSHA: strings.Repeat("a", 40), TreeSHA: strings.Repeat("b", 40), DurationNS: 1, Output: strings.Repeat("historical output\n", 2048)}
			r.Pipeline = []gate.PipelineTiming{{ReceiptID: "receipt", Stage: "validation", StartedAt: r.HeartbeatAt, FinishedAt: r.HeartbeatAt}}
			return r
		}
		path := strings.TrimSuffix(a.path, "/events")
		current := a.issue
		move := func(key, state string) {
			t.Helper()
			response := performHubAPIRequest(t, a.service, http.MethodGet, path, a.token, nil)
			requireNativeStatus(t, response, http.StatusOK)
			decodeHubResponse(t, response, &current)
			requireNativeStatus(t, performHubAPIRequest(t, a.service, http.MethodPost, path+"/workflow", a.token, tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: key}, ExpectedRevision: current.Revision, State: state, Reason: "user_requested"}), http.StatusOK)
		}
		move("begin", "In Progress")
		a.snapshots(t, 6)
		a.finish(t)
		move("done", "Done")
		a.advance(2 * time.Hour)
		if err := a.service.maintainNativeRetention(t.Context(), a.service.config.Clock()); err != nil {
			t.Fatal(err)
		}
		a.advance(closed)
		admin := usagePostgresAdmin(t, a.service)
		before := readCompactedEventRows(t, admin, organization)
		historyBefore := a.history(t)
		now := a.service.config.Clock()
		usedBefore := readArchiveRetirementState(t, admin, organization).used
		if closed > issueStorageArchiveAge {
			var page eventstore.PayloadCompactionPage
			var lost bool
			content := eventstore.NewContent(a.service.RunDetailStore())
			if err := a.service.config.TenantRepository.WriteTenant(t.Context(), organization, corestore.Background, func(w tenantstore.Writer) error {
				var err error
				page, err = w.(eventPayloadCompactor).EventPayloadCompactionPage(t.Context(), now.Add(-issueStorageArchiveAge), now, 1, 1)
				return err
			}); err != nil || len(page.Events) != 1 {
				t.Fatalf("%s compaction page=%+v: %v", organization, page, err)
			}
			target, changed, err := content.CompactObservation(t.Context(), page.Events[0])
			if err != nil || !changed {
				t.Fatalf("%s summary changed=%t: %v", organization, changed, err)
			}
			if err := a.service.config.TenantRepository.WriteTenant(t.Context(), organization, corestore.Background, func(w tenantstore.Writer) error {
				var err error
				lost, err = w.(eventPayloadCompactor).CommitEventPayloadCompaction(t.Context(), eventstore.PayloadCompaction{Event: page.Events[0], Target: target, ArchiveID: "archive_lost", Changed: true}, now.Add(-1000*time.Hour), now)
				return err
			}); err != nil || lost {
				t.Fatalf("%s committed a compaction for an issue outside the archive age: %t %v", organization, lost, err)
			}
			var progressed int64
			if err := admin.QueryRowContext(t.Context(), `SELECT max(payload_compaction_sequence) FROM report_attempt_facts WHERE organization_id=$1`, organization).Scan(&progressed); err != nil || progressed != 0 || !slices.Equal(readCompactedEventRows(t, admin, organization), before) {
				t.Fatalf("%s refused compaction advanced to sequence %d or changed events: %v", organization, progressed, err)
			}
			used, done := usedBefore, 0
			for calls := 0; done < 6; calls++ {
				if calls == 24 {
					t.Fatalf("%s compacted %d observations in %d one-item passes", organization, done, calls)
				}
				if err := a.service.compactEventPayloadsBudget(t.Context(), organization, now, newRetentionBudget(1), 1); err != nil {
					t.Fatal(err)
				}
				current := readArchiveRetirementState(t, admin, organization).used
				if current > used {
					t.Fatalf("%s compaction raised storage use from %d to %d", organization, used, current)
				}
				used, done = current, 0
				for _, event := range readCompactedEventRows(t, admin, organization) {
					if event.compacted {
						done++
					}
				}
			}
		}
		for range 3 {
			if err := a.service.maintainNativeRetention(t.Context(), a.service.config.Clock()); err != nil {
				t.Fatal(err)
			}
		}
		late := a.start
		late.Type, late.IdempotencyKey = "run.observed", "late-observation"
		late.Data.Runtime, late.Data.Sequence = a.runtime("implementation"), a.posted+1
		late.PriorEvents = []tracker.NativeRunEvent{a.sent[slices.IndexFunc(a.sent, func(sent tracker.NativeRunEvent) bool { return sent.Type == "run.observed" })]}
		renewed := a.service.config.Clock().Add(time.Hour)
		for _, table := range []string{"api_tokens", "runner_identities"} {
			if _, err := admin.ExecContext(t.Context(), `UPDATE `+table+` SET expires_at=$2 WHERE organization_id=$1`, organization, renewed); err != nil {
				t.Fatal(err)
			}
		}
		lateStatuses = append(lateStatuses, performHubAPIRequest(t, a.service, http.MethodPost, a.path, a.worker, late).Code)
		for _, sent := range a.sent {
			if sent.Type == "run.observed" {
				requireNativeStatus(t, performHubAPIRequest(t, a.service, http.MethodPost, a.path, a.worker, sent), http.StatusOK)
			}
		}
		after := readCompactedEventRows(t, admin, organization)
		if len(after) != len(before) {
			t.Fatalf("%s compaction changed the event count from %d to %d", organization, len(before), len(after))
		}
		compacted, saved := 0, int64(0)
		for position, event := range after {
			if !event.compacted {
				if event != before[position] {
					t.Fatalf("%s changed %s event %s without compacting it", organization, event.kind, event.id)
				}
				continue
			}
			if event.kind != "run.observed" || event.key == before[position].key || event.bytes >= before[position].bytes {
				t.Fatalf("%s compacted %s event %s from %d to %d bytes", organization, event.kind, event.id, before[position].bytes, event.bytes)
			}
			compacted, saved = compacted+1, saved+before[position].bytes-event.bytes
		}
		if closed < issueStorageArchiveAge {
			if compacted != 0 {
				t.Fatalf("%s compacted %d observations before the issue was closed for the archive age", organization, compacted)
			}
			observed := slices.IndexFunc(after, func(event compactedEventRow) bool { return event.kind == "run.observed" })
			if _, err := admin.ExecContext(t.Context(), `UPDATE collaboration_events SET compacted_at=now(),history_hidden=NOT history_hidden WHERE organization_id=$1 AND id=$2`, organization, after[observed].id); err == nil || !strings.Contains(err.Error(), "history is immutable") {
				t.Fatalf("%s rewrite of an observation outside its payload: %v, want history is immutable", organization, err)
			}
			continue
		}
		if compacted != 6 {
			t.Fatalf("%s compacted %d observations, want all 6 superseded ones", organization, compacted)
		}
		rows, _ := a.canonicalEvents(t)
		content := eventstore.NewContent(a.service.RunDetailStore())
		for _, row := range rows {
			if row.Type != "run.observed" {
				continue
			}
			value, err := content.Event(t.Context(), row)
			if err != nil {
				t.Fatal(err)
			}
			run := value.Data.Run
			if run == nil || run.Runtime == nil || run.AttemptID != a.start.Data.AttemptID || run.LeaseID != a.start.Data.LeaseID || run.FencingToken != a.start.Data.FencingToken || run.Runtime.Activity == nil || run.Runtime.Validation == nil {
				t.Fatalf("%s observation %s lost its run identity or summary: %+v", organization, row.ID, run)
			}
			validation := run.Runtime.Validation
			if len(run.Runtime.Activity.Spans) != 0 || run.Runtime.Activity.SessionID != 1 || !slices.Contains(run.Runtime.Activity.CoverageNotes, "activity_spans_omitted_read_with_board_session_history") {
				t.Fatalf("%s compacted observation %s activity=%+v", organization, row.ID, run.Runtime.Activity)
			}
			if validation.Output != "" || !validation.OutputTruncated || validation.Command != "focused test" || validation.DurationNS != 1 || validation.HeadSHA != strings.Repeat("a", 40) {
				t.Fatalf("%s compacted observation %s validation=%+v", organization, row.ID, validation)
			}
			if len(run.Runtime.Pipeline) != 0 || run.Runtime.PipelineDropped != 1 || run.Runtime.Phase == "" || len(run.Runtime.Phases) != 1 {
				t.Fatalf("%s compacted observation %s runtime=%+v", organization, row.ID, run.Runtime)
			}
		}
		historyAfter := a.history(t)
		if len(historyAfter) != len(historyBefore) {
			t.Fatalf("%s history has %d events after compaction, want %d", organization, len(historyAfter), len(historyBefore))
		}
		a.assertSessionSpans(t)
		state := readArchiveRetirementState(t, admin, organization)
		if released := usedBefore - state.used; released != saved {
			t.Fatalf("%s released %d bytes, want the %d bytes the summaries saved", organization, released, saved)
		}
		for position, event := range after {
			if !event.compacted {
				continue
			}
			if _, kept := state.objects[before[position].key]; kept {
				t.Fatalf("%s kept the superseded payload object of %s", organization, event.id)
			}
			if charged, ok := state.objects[event.key]; !ok || charged != event.bytes {
				t.Fatalf("%s charged %d bytes for the summary of %s, want %d", organization, charged, event.id, event.bytes)
			}
		}
		a.canonicalEvents(t)
		var pending int
		if err := admin.QueryRowContext(t.Context(), `SELECT count(*) FROM report_attempt_facts WHERE organization_id=$1 AND payload_compaction_event_id IS DISTINCT FROM latest_event_id`, organization).Scan(&pending); err != nil || pending != 0 {
			t.Fatalf("%s left %d attempts pending compaction: %v", organization, pending, err)
		}
		observed := slices.IndexFunc(after, func(event compactedEventRow) bool { return event.compacted })
		checkpoint := slices.IndexFunc(after, func(event compactedEventRow) bool { return event.kind == "run.checkpointed" })
		for _, rewrite := range []struct{ name, statement, id string }{
			{"compacted observation payload", `UPDATE collaboration_events SET payload_object_key=payload_object_key||'x' WHERE organization_id=$1 AND id=$2`, after[observed].id},
			{"compacted observation again", `UPDATE collaboration_events SET payload_bytes=1,compacted_at=compacted_at+interval '1 second' WHERE organization_id=$1 AND id=$2`, after[observed].id},
			{"checkpoint payload", `UPDATE collaboration_events SET payload_bytes=1,compacted_at=now() WHERE organization_id=$1 AND id=$2`, after[checkpoint].id},
			{"checkpoint marker", `UPDATE collaboration_events SET compacted_at=now() WHERE organization_id=$1 AND id=$2`, after[checkpoint].id},
		} {
			if _, err := admin.ExecContext(t.Context(), rewrite.statement, organization, rewrite.id); err == nil || !strings.Contains(err.Error(), "history is immutable") {
				t.Fatalf("%s rewrite of %s: %v, want history is immutable", organization, rewrite.name, err)
			}
		}
	}
	if len(lateStatuses) != 2 || lateStatuses[0] != lateStatuses[1] || lateStatuses[0] == http.StatusOK {
		t.Fatalf("late prefix replay statuses=%v, want the same refusal with and without compaction", lateStatuses)
	}
}
