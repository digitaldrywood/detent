package hubserver

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/digitaldrywood/detent/internal/tracker"
)

type archiveRetirementState struct {
	objects    map[string]int64
	candidates []string
	used       int64
}

func readArchiveRetirementState(t *testing.T, admin *sql.DB, organization tracker.OrganizationID) archiveRetirementState {
	t.Helper()
	state := archiveRetirementState{objects: map[string]int64{}}
	rows, err := admin.QueryContext(t.Context(), `SELECT object_key,collaboration_bytes FROM archive_objects WHERE organization_id=$1`, organization)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var bytes int64
		if err := rows.Scan(&key, &bytes); err != nil {
			t.Fatal(err)
		}
		state.objects[key] = bytes
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	candidates, err := admin.QueryContext(t.Context(), `SELECT object_key FROM archive_retirement_candidates WHERE organization_id=$1 ORDER BY object_key`, organization)
	if err != nil {
		t.Fatal(err)
	}
	defer candidates.Close()
	for candidates.Next() {
		var key string
		if err := candidates.Scan(&key); err != nil {
			t.Fatal(err)
		}
		state.candidates = append(state.candidates, key)
	}
	if err := candidates.Err(); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRowContext(t.Context(), `SELECT COALESCE((SELECT value FROM hosted_usage_counters WHERE organization_id=$1 AND name='collaboration_bytes'),0)`, organization).Scan(&state.used); err != nil {
		t.Fatal(err)
	}
	return state
}

func liveRunObjectKeys(t *testing.T, admin *sql.DB, organization tracker.OrganizationID) []string {
	t.Helper()
	rows, err := admin.QueryContext(t.Context(), `SELECT payload_object_key FROM collaboration_events WHERE organization_id=$1
UNION SELECT payload_object_key FROM native_attempts WHERE organization_id=$1
UNION SELECT checkpoint_object_key FROM native_attempts WHERE organization_id=$1 AND checkpoint_object_key IS NOT NULL
UNION SELECT artifacts_object_key FROM native_attempts WHERE organization_id=$1 AND artifacts_object_key IS NOT NULL`, organization)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return keys
}

func TestArchiveRetirementReleasesDisplacedAttemptObjects(t *testing.T) {
	t.Parallel()
	first := newTerminalAttemptFixture(t)
	second := newTerminalAttemptFixture(t, first)
	first.snapshots(t, 3)
	second.snapshots(t, 2)
	admin := usagePostgresAdmin(t, first.service)
	organizations := []tracker.OrganizationID{first.project.OrganizationID, second.project.OrganizationID}
	before := map[tracker.OrganizationID]archiveRetirementState{}
	for _, organization := range organizations {
		before[organization] = readArchiveRetirementState(t, admin, organization)
		if len(before[organization].candidates) == 0 {
			t.Fatalf("%s recorded no displaced attempt objects", organization)
		}
	}
	retire := func(organization tracker.OrganizationID) archiveRetirementState {
		t.Helper()
		if err := first.service.retireArchiveObjectsBudget(t.Context(), organization, first.service.config.Clock(), newRetentionBudget(0), 0); err != nil {
			t.Fatal(err)
		}
		return readArchiveRetirementState(t, admin, organization)
	}
	for _, organization := range organizations {
		if young := retire(organization); len(young.objects) != len(before[organization].objects) || young.used != before[organization].used {
			t.Fatalf("%s retired objects inside the grace period", organization)
		}
	}
	first.advance(2 * archiveRetirementAge)
	for index, organization := range organizations {
		after := retire(organization)
		var released int64
		for _, key := range before[organization].candidates {
			bytes, existed := before[organization].objects[key]
			if !existed {
				t.Fatalf("%s candidate %s had no archive object", organization, key)
			}
			if _, kept := after.objects[key]; kept {
				t.Fatalf("%s kept displaced archive object %s", organization, key)
			}
			if slices.Contains(after.candidates, key) {
				t.Fatalf("%s kept retired candidate %s", organization, key)
			}
			released += bytes
		}
		if released == 0 {
			t.Fatalf("%s displaced objects carried no storage charge", organization)
		}
		if len(after.objects) != len(before[organization].objects)-len(before[organization].candidates) {
			t.Fatalf("%s archive objects=%d, want %d", organization, len(after.objects), len(before[organization].objects)-len(before[organization].candidates))
		}
		if after.used != before[organization].used-released {
			t.Fatalf("%s collaboration bytes=%d, want %d after releasing %d", organization, after.used, before[organization].used-released, released)
		}
		referenced := 0
		for _, key := range liveRunObjectKeys(t, admin, organization) {
			if _, existed := before[organization].objects[key]; !existed {
				continue
			}
			referenced++
			if _, kept := after.objects[key]; !kept {
				t.Fatalf("%s lost referenced archive object %s", organization, key)
			}
		}
		if referenced == 0 {
			t.Fatalf("%s fixture has no referenced archive objects", organization)
		}
		for _, other := range organizations[index+1:] {
			if untouched := readArchiveRetirementState(t, admin, other); len(untouched.objects) != len(before[other].objects) || untouched.used != before[other].used {
				t.Fatalf("retiring %s changed %s", organization, other)
			}
		}
	}
	first.advance(2 * archiveRetirementAge)
	for _, organization := range organizations {
		settled := readArchiveRetirementState(t, admin, organization)
		repeated := retire(organization)
		if len(repeated.candidates) != 0 || len(repeated.objects) != len(settled.objects) || repeated.used != settled.used {
			t.Fatalf("%s repeated retirement left candidates=%v objects=%d/%d used=%d/%d", organization, repeated.candidates, len(repeated.objects), len(settled.objects), repeated.used, settled.used)
		}
	}
	if events := first.history(t); len(events) == 0 {
		t.Fatal("work history unreadable after retirement")
	}
	first.assertSessionSpans(t)
}

func TestArchiveRetirementBacklogQueuesObjectsLeakedBeforeCapture(t *testing.T) {
	t.Parallel()
	a := newTerminalAttemptFixture(t)
	a.snapshots(t, 3)
	admin := usagePostgresAdmin(t, a.service)
	organization := a.project.OrganizationID
	leaked := readArchiveRetirementState(t, admin, organization)
	if _, err := admin.ExecContext(t.Context(), `DELETE FROM archive_retirement_candidates WHERE organization_id=$1`, organization); err != nil {
		t.Fatal(err)
	}
	if err := a.service.maintainNativeRetention(t.Context(), a.service.config.Clock()); err != nil {
		t.Fatal(err)
	}
	queued := readArchiveRetirementState(t, admin, organization)
	if len(queued.objects) != len(leaked.objects) || queued.used != leaked.used {
		t.Fatalf("backlog retired objects inside the grace period: objects=%d/%d used=%d/%d", len(queued.objects), len(leaked.objects), queued.used, leaked.used)
	}
	for _, key := range leaked.candidates {
		if !slices.Contains(queued.candidates, key) {
			t.Fatalf("backlog did not queue leaked archive object %s", key)
		}
	}
	var positioned bool
	var finished int64
	if err := admin.QueryRowContext(t.Context(), `SELECT positioned,sequence FROM storage_conversion_cursors WHERE organization_id=$1 AND family='archive-retirement'`, organization).Scan(&positioned, &finished); err != nil {
		t.Fatal(err)
	}
	if positioned || finished != 1 {
		t.Fatalf("backlog cursor positioned=%t finished=%d, want a completed scan", positioned, finished)
	}
	a.advance(2 * archiveRetirementAge)
	if err := a.service.maintainNativeRetention(t.Context(), a.service.config.Clock()); err != nil {
		t.Fatal(err)
	}
	after := readArchiveRetirementState(t, admin, organization)
	var released int64
	for _, key := range leaked.candidates {
		if _, kept := after.objects[key]; kept {
			t.Fatalf("backlog kept leaked archive object %s", key)
		}
		released += leaked.objects[key]
	}
	if len(after.candidates) != 0 || len(after.objects) != len(leaked.objects)-len(leaked.candidates) || after.used != leaked.used-released {
		t.Fatalf("backlog candidates=%v objects=%d used=%d, want none, %d and %d", after.candidates, len(after.objects), after.used, len(leaked.objects)-len(leaked.candidates), leaked.used-released)
	}
	for _, key := range liveRunObjectKeys(t, admin, organization) {
		if _, existed := leaked.objects[key]; !existed {
			continue
		}
		if _, kept := after.objects[key]; !kept {
			t.Fatalf("backlog retired referenced archive object %s", key)
		}
	}
	if events := a.history(t); len(events) == 0 {
		t.Fatal("work history unreadable after backlog retirement")
	}
	a.assertSessionSpans(t)
}

func TestArchiveRetirementBoundedBudgetRetiresAndDiscovers(t *testing.T) {
	t.Parallel()
	a := newTerminalAttemptFixture(t)
	a.snapshots(t, 3)
	admin := usagePostgresAdmin(t, a.service)
	organization := a.project.OrganizationID
	before := readArchiveRetirementState(t, admin, organization)
	if len(before.candidates) < 2 || len(before.objects) < 4 {
		t.Fatalf("fixture has %d candidates and %d archive objects, want at least 2 and 4", len(before.candidates), len(before.objects))
	}
	a.advance(2 * archiveRetirementAge)
	shared := newRetentionBudget(2)
	shared.consume(1)
	if err := a.service.retireArchiveObjectsBudget(t.Context(), organization, a.service.config.Clock(), shared, 2); err != nil {
		t.Fatal(err)
	}
	if left := readArchiveRetirementState(t, admin, organization); len(before.objects)-len(left.objects) != 1 || shared.used != 2 {
		t.Fatalf("pass sharing a two-item budget retired %d objects and used %d items, want 1 retired after compaction spent the other", len(before.objects)-len(left.objects), shared.used)
	} else {
		before = left
	}
	budget := newRetentionBudget(8)
	if err := a.service.retireArchiveObjectsBudget(t.Context(), organization, a.service.config.Clock(), budget, budget.remaining); err != nil {
		t.Fatal(err)
	}
	after := readArchiveRetirementState(t, admin, organization)
	if retired := len(before.objects) - len(after.objects); retired != 2 || after.used >= before.used {
		t.Fatalf("bounded pass retired %d objects and used=%d/%d, want 2 retired and a lower charge", retired, after.used, before.used)
	}
	var positioned bool
	var examined int64
	if err := admin.QueryRowContext(t.Context(), `SELECT positioned,examined_rows FROM storage_conversion_cursors WHERE organization_id=$1 AND family='archive-retirement'`, organization).Scan(&positioned, &examined); err != nil {
		t.Fatal(err)
	}
	if !positioned || examined != 2 || budget.used != 2 {
		t.Fatalf("bounded pass discovery positioned=%t examined=%d budget used=%d, want an unfinished scan of 2 rows and only the 2 released objects counted as work", positioned, examined, budget.used)
	}
	for remaining := 1; remaining <= 4; remaining++ {
		small := newRetentionBudget(remaining)
		if err := a.service.retireArchiveObjectsBudget(t.Context(), organization, a.service.config.Clock(), small, small.remaining); err != nil {
			t.Fatal(err)
		}
		var scanned int64
		if err := admin.QueryRowContext(t.Context(), `SELECT examined_rows FROM storage_conversion_cursors WHERE organization_id=$1 AND family='archive-retirement'`, organization).Scan(&scanned); err != nil {
			t.Fatal(err)
		}
		if small.used > remaining/2 || scanned-examined > int64(remaining/2) {
			t.Fatalf("budget %d used %d items and scanned %d backlog rows, want at most %d", remaining, small.used, scanned-examined, remaining/2)
		}
		examined = scanned
	}
}
