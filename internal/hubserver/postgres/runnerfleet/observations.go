package runnerfleet

import (
	"context"
	"math"
	"sort"
	"time"

	"github.com/digitaldrywood/detent/internal/hostmetrics"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgcore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/pgtransport"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const maxRunnerHostSegmentsPerHour = 128
const maxRunnerHostHistoryHours = 720

func RunnerHostMetrics(ctx context.Context, tx pgcore.Transaction, runnerID string, from, to time.Time) ([]hostmetrics.Summary, error) {
	if runnerID == "" || from.IsZero() || to.IsZero() || !from.Before(to) || to.Sub(from) > maxRunnerHostHistoryHours*time.Hour {
		return nil, corestore.ErrInvalidPage
	}
	rows, err := tx.DB.Query(ctx, `SELECT hour,segment_id,partial,sample_count,logical_cores,memory_total_bytes,memory_available_min_bytes,memory_available_sum_bytes,memory_sample_count,swap_used_max_bytes,swap_sample_count,psi_some_avg10_sum,psi_some_sample_count,psi_full_avg10_sum,psi_full_sample_count,pressure_warn_count,pressure_critical_count,pressure_sample_count,cpu_busy_sum_percent,cpu_busy_max_percent,cpu_sample_count,load1_max,load_sample_count,disk_free_min_bytes,disk_total_min_bytes,disk_sample_count FROM runner_host_metric_segments WHERE organization_id=$1 AND runner_id=$2 AND hour >= $3 AND hour < $4 ORDER BY hour,segment_id LIMIT $5`, tx.Organization, runnerID, from.UTC(), to.UTC(), maxRunnerHostSegmentsPerHour*maxRunnerHostHistoryHours+1)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	segments := make([]hostmetrics.Summary, 0)
	for rows.Next() {
		var segment hostmetrics.Summary
		var sampleCount, memoryTotal, memoryMin, memorySum, memoryCount, swapMax, swapCount int64
		var psiSomeCount, psiFullCount, pressureWarn, pressureCritical, pressureCount int64
		var cpuCount, loadCount, diskFree, diskTotal, diskCount int64
		if err := rows.Scan(&segment.Hour, &segment.SegmentID, &segment.Partial, &sampleCount, &segment.LogicalCores, &memoryTotal, &memoryMin, &memorySum, &memoryCount, &swapMax, &swapCount, &segment.PSISomeAvg10Sum, &psiSomeCount, &segment.PSIFullAvg10Sum, &psiFullCount, &pressureWarn, &pressureCritical, &pressureCount, &segment.CPUBusySumPercent, &segment.CPUBusyMaxPercent, &cpuCount, &segment.Load1Max, &loadCount, &diskFree, &diskTotal, &diskCount); err != nil {
			return nil, pgcore.MapError(ctx, err)
		}
		segment.SampleCount = uint64(sampleCount)
		segment.MemoryTotalBytes = uint64(memoryTotal)
		segment.MemoryAvailableMinBytes = uint64(memoryMin)
		segment.MemoryAvailableSumBytes = uint64(memorySum)
		segment.MemorySampleCount = uint64(memoryCount)
		segment.SwapUsedMaxBytes = uint64(swapMax)
		segment.SwapSampleCount = uint64(swapCount)
		segment.PSISomeSampleCount = uint64(psiSomeCount)
		segment.PSIFullSampleCount = uint64(psiFullCount)
		segment.PressureWarnCount = uint64(pressureWarn)
		segment.PressureCriticalCount = uint64(pressureCritical)
		segment.PressureSampleCount = uint64(pressureCount)
		segment.CPUSampleCount = uint64(cpuCount)
		segment.LoadSampleCount = uint64(loadCount)
		segment.DiskFreeMinBytes = uint64(diskFree)
		segment.DiskTotalMinBytes = uint64(diskTotal)
		segment.DiskSampleCount = uint64(diskCount)
		segments = append(segments, segment)
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return nil, err
	}
	if len(segments) > maxRunnerHostSegmentsPerHour*maxRunnerHostHistoryHours {
		return nil, corestore.ErrInvalidPage
	}
	return segments, nil
}

func AppendRunnerHostMetricSegments(ctx context.Context, tx pgcore.Transaction, runnerID string, segments []hostmetrics.Summary, now time.Time) ([]hostmetrics.Acknowledgment, error) {
	if runnerID == "" || now.IsZero() || len(segments) > 24 {
		return nil, runnerstore.ErrInvalidRecord
	}
	ordered := append([]hostmetrics.Summary(nil), segments...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Hour.Equal(ordered[j].Hour) {
			return ordered[i].SegmentID.Before(ordered[j].SegmentID)
		}
		return ordered[i].Hour.Before(ordered[j].Hour)
	})
	for _, segment := range ordered {
		if !validRunnerHostMetricSegment(segment) {
			return nil, runnerstore.ErrInvalidRecord
		}
	}
	acknowledged := make([]hostmetrics.Acknowledgment, 0, len(ordered))
	filtered := make([]hostmetrics.Summary, 0, len(ordered))
	hours := make([]time.Time, 0, len(ordered))
	locks := make([]string, 0, len(ordered))
	for _, segment := range ordered {
		if segment.Hour.After(now.UTC().Truncate(time.Hour)) || segment.SegmentID.After(now) {
			continue
		}
		acknowledged = append(acknowledged, hostmetrics.Acknowledgment{Hour: segment.Hour, SegmentID: segment.SegmentID})
		if !segment.Hour.After(now.UTC().Truncate(time.Hour).Add(-720 * time.Hour)) {
			continue
		}
		filtered = append(filtered, segment)
		if len(hours) == 0 || !hours[len(hours)-1].Equal(segment.Hour) {
			hours = append(hours, segment.Hour.UTC())
			locks = append(locks, runnerHostMetricLockKey(tx.Organization, runnerID, segment.Hour))
		}
	}
	if len(filtered) == 0 {
		return acknowledged, nil
	}
	if _, err := tx.DB.Exec(ctx, `WITH ordered AS MATERIALIZED (SELECT key FROM unnest($1::text[]) AS key ORDER BY key) SELECT pg_advisory_xact_lock(hashtextextended(key,0)) FROM ordered ORDER BY key`, locks); err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	type segmentKey struct{ hour, id time.Time }
	existing := make(map[segmentKey]bool)
	counts := make(map[time.Time]int)
	stored, err := tx.DB.Query(ctx, `SELECT hour,segment_id FROM runner_host_metric_segments WHERE organization_id=$1 AND runner_id=$2 AND hour=ANY($3::timestamptz[])`, tx.Organization, runnerID, hours)
	if err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	for stored.Next() {
		var key segmentKey
		if err := stored.Scan(&key.hour, &key.id); err != nil {
			stored.Close()
			return nil, pgcore.MapError(ctx, err)
		}
		existing[key] = true
		counts[key.hour]++
	}
	if err := stored.Err(); err != nil {
		return nil, pgcore.MapError(ctx, err)
	}
	rows := make([][]any, 0, len(filtered))
	for _, segment := range filtered {
		key := segmentKey{hour: pgtransport.Timestamp(segment.Hour), id: pgtransport.Timestamp(segment.SegmentID)}
		if existing[key] || counts[key.hour] >= maxRunnerHostSegmentsPerHour {
			continue
		}
		existing[key] = true
		counts[key.hour]++
		rows = append(rows, []any{tx.Organization, runnerID, segment.Hour, segment.SegmentID, segment.Partial, int64(segment.SampleCount), segment.LogicalCores, int64(segment.MemoryTotalBytes), int64(segment.MemoryAvailableMinBytes), int64(segment.MemoryAvailableSumBytes), int64(segment.MemorySampleCount), int64(segment.SwapUsedMaxBytes), int64(segment.SwapSampleCount), segment.PSISomeAvg10Sum, int64(segment.PSISomeSampleCount), segment.PSIFullAvg10Sum, int64(segment.PSIFullSampleCount), int64(segment.PressureWarnCount), int64(segment.PressureCriticalCount), int64(segment.PressureSampleCount), segment.CPUBusySumPercent, segment.CPUBusyMaxPercent, int64(segment.CPUSampleCount), segment.Load1Max, int64(segment.LoadSampleCount), int64(segment.DiskFreeMinBytes), int64(segment.DiskTotalMinBytes), int64(segment.DiskSampleCount)})
	}
	if err := InsertCurrentRows(ctx, tx, ReportRows{Name: "runner_host_metric_segments", Columns: "organization_id,runner_id,hour,segment_id,partial,sample_count,logical_cores,memory_total_bytes,memory_available_min_bytes,memory_available_sum_bytes,memory_sample_count,swap_used_max_bytes,swap_sample_count,psi_some_avg10_sum,psi_some_sample_count,psi_full_avg10_sum,psi_full_sample_count,pressure_warn_count,pressure_critical_count,pressure_sample_count,cpu_busy_sum_percent,cpu_busy_max_percent,cpu_sample_count,load1_max,load_sample_count,disk_free_min_bytes,disk_total_min_bytes,disk_sample_count", Types: "text,text,timestamptz,timestamptz,boolean,bigint,integer,bigint,bigint,bigint,bigint,bigint,bigint,double precision,bigint,double precision,bigint,bigint,bigint,bigint,double precision,double precision,bigint,double precision,bigint,bigint,bigint,bigint", Rows: rows}); err != nil {
		return nil, err
	}
	return acknowledged, nil
}

func runnerHostMetricLockKey(organization tracker.OrganizationID, runnerID string, hour time.Time) string {
	return string(organization) + ":runner-host-metric:" + runnerID + ":" + hour.UTC().Format(time.RFC3339Nano)
}

func validRunnerHostMetricSegment(segment hostmetrics.Summary) bool {
	if segment.Hour.IsZero() || !segment.Hour.Equal(segment.Hour.UTC().Truncate(time.Hour)) || segment.SegmentID.IsZero() || segment.SampleCount == 0 || segment.SampleCount > 120 || segment.LogicalCores <= 0 || segment.LogicalCores > 65536 {
		return false
	}
	for _, count := range []uint64{segment.SampleCount, segment.MemoryTotalBytes, segment.MemoryAvailableMinBytes, segment.MemoryAvailableSumBytes, segment.MemorySampleCount, segment.SwapUsedMaxBytes, segment.SwapSampleCount, segment.PSISomeSampleCount, segment.PSIFullSampleCount, segment.PressureWarnCount, segment.PressureCriticalCount, segment.PressureSampleCount, segment.CPUSampleCount, segment.LoadSampleCount, segment.DiskFreeMinBytes, segment.DiskTotalMinBytes, segment.DiskSampleCount} {
		if count > math.MaxInt64 {
			return false
		}
	}
	for _, count := range []uint64{segment.MemorySampleCount, segment.SwapSampleCount, segment.PSISomeSampleCount, segment.PSIFullSampleCount, segment.PressureSampleCount, segment.CPUSampleCount, segment.LoadSampleCount, segment.DiskSampleCount} {
		if count > segment.SampleCount {
			return false
		}
	}
	if segment.PressureWarnCount > segment.PressureSampleCount || segment.PressureCriticalCount > segment.PressureSampleCount-segment.PressureWarnCount || segment.MemoryAvailableMinBytes > segment.MemoryTotalBytes || segment.DiskFreeMinBytes > segment.DiskTotalMinBytes {
		return false
	}
	if segment.MemorySampleCount == 0 && (segment.MemoryTotalBytes != 0 || segment.MemoryAvailableMinBytes != 0 || segment.MemoryAvailableSumBytes != 0) || segment.MemorySampleCount > 0 && (float64(segment.MemoryAvailableSumBytes)/float64(segment.MemorySampleCount) > float64(segment.MemoryTotalBytes) || float64(segment.MemoryAvailableSumBytes)/float64(segment.MemorySampleCount) < float64(segment.MemoryAvailableMinBytes)) {
		return false
	}
	if segment.SwapSampleCount == 0 && segment.SwapUsedMaxBytes != 0 || segment.DiskSampleCount == 0 && (segment.DiskFreeMinBytes != 0 || segment.DiskTotalMinBytes != 0) {
		return false
	}
	for _, metric := range []struct {
		sum   float64
		count uint64
		limit float64
	}{{segment.PSISomeAvg10Sum, segment.PSISomeSampleCount, 100}, {segment.PSIFullAvg10Sum, segment.PSIFullSampleCount, 100}, {segment.CPUBusySumPercent, segment.CPUSampleCount, 100}, {segment.CPUBusyMaxPercent, segment.CPUSampleCount, 100}, {segment.Load1Max, segment.LoadSampleCount, 1e9}} {
		if math.IsNaN(metric.sum) || math.IsInf(metric.sum, 0) || metric.sum < 0 || metric.sum > metric.limit*float64(metric.count) {
			return false
		}
	}
	return segment.CPUBusyMaxPercent <= 100 && segment.CPUBusyMaxPercent <= segment.CPUBusySumPercent && segment.CPUBusySumPercent <= segment.CPUBusyMaxPercent*float64(segment.CPUSampleCount)
}

func RunnerAdmissionObservation(ctx context.Context, tx pgcore.Transaction, runnerID string, project tracker.ProjectID) (tracker.NativeAdmissionObservation, error) {
	var row tracker.NativeAdmissionObservation
	err := tx.DB.QueryRow(ctx, `SELECT runner_revision,received_at,observed_at,policy_id,last_refresh_at,refresh_duration FROM runner_native_admission_observations WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, tx.Organization, runnerID, project).Scan(&row.RunnerRevision, &row.ReceivedAt, &row.Context.ObservedAt, &row.Context.PolicyID, &row.Context.LastRefreshAt, &row.Context.RefreshDuration)
	if err != nil {
		return tracker.NativeAdmissionObservation{}, pgcore.MapError(ctx, err)
	}
	rows, err := tx.DB.Query(ctx, `SELECT kind,value FROM runner_native_admission_selectors WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3 ORDER BY kind,position LIMIT $4`, tx.Organization, runnerID, project, 161)
	if err != nil {
		return tracker.NativeAdmissionObservation{}, pgcore.MapError(ctx, err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		var kind, value string
		if err := rows.Scan(&kind, &value); err != nil {
			return tracker.NativeAdmissionObservation{}, pgcore.MapError(ctx, err)
		}
		switch kind {
		case "workflow":
			row.Context.WorkflowStates = append(row.Context.WorkflowStates, value)
		case "author":
			row.Context.Authors = append(row.Context.Authors, value)
		case "assignee":
			row.Context.Assignees = append(row.Context.Assignees, value)
		case "include":
			row.Context.LabelInclude = append(row.Context.LabelInclude, value)
		case "exclude":
			row.Context.LabelExclude = append(row.Context.LabelExclude, value)
		default:
			return tracker.NativeAdmissionObservation{}, corestore.ErrInvalidPage
		}
	}
	if err := pgcore.MapError(ctx, rows.Err()); err != nil {
		return tracker.NativeAdmissionObservation{}, err
	}
	if count > 160 || row.Context.Validate() != nil {
		return tracker.NativeAdmissionObservation{}, corestore.ErrInvalidPage
	}
	return row, nil
}

func ReplaceRunnerAdmissionObservation(ctx context.Context, tx pgcore.Transaction, runnerID string, project tracker.ProjectID, row tracker.NativeAdmissionObservation) error {
	if runnerID == "" || project == "" || row.RunnerRevision < 1 || row.ReceivedAt.IsZero() || row.Context.Validate() != nil {
		return runnerstore.ErrInvalidRecord
	}
	if _, err := tx.DB.Exec(ctx, `INSERT INTO runner_native_admission_observations (organization_id,runner_id,project_id,runner_revision,received_at,observed_at,policy_id,last_refresh_at,refresh_duration) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (organization_id,runner_id,project_id) DO UPDATE SET runner_revision=EXCLUDED.runner_revision,received_at=EXCLUDED.received_at,observed_at=EXCLUDED.observed_at,policy_id=EXCLUDED.policy_id,last_refresh_at=EXCLUDED.last_refresh_at,refresh_duration=EXCLUDED.refresh_duration`, tx.Organization, runnerID, project, row.RunnerRevision, row.ReceivedAt, row.Context.ObservedAt, row.Context.PolicyID, row.Context.LastRefreshAt, int64(row.Context.RefreshDuration)); err != nil {
		return pgcore.MapError(ctx, err)
	}
	rows := make([][]any, 0)
	selectors := []struct {
		kind   string
		values []string
	}{{"workflow", row.Context.WorkflowStates}, {"author", row.Context.Authors}, {"assignee", row.Context.Assignees}, {"include", row.Context.LabelInclude}, {"exclude", row.Context.LabelExclude}}
	for _, selector := range selectors {
		for position, value := range selector.values {
			rows = append(rows, []any{tx.Organization, runnerID, project, selector.kind, position, value})
		}
	}
	table := ReportRows{Name: "runner_native_admission_selectors", Columns: "organization_id,runner_id,project_id,kind,position,value", Types: "text,text,text,text,integer,text", Rows: rows}
	equal, err := ReportRowsMatch(ctx, tx, runnerID, project, []ReportRows{table})
	if err != nil || equal {
		return err
	}
	if _, err := tx.DB.Exec(ctx, `DELETE FROM runner_native_admission_selectors WHERE organization_id=$1 AND runner_id=$2 AND project_id=$3`, tx.Organization, runnerID, project); err != nil {
		return pgcore.MapError(ctx, err)
	}
	return InsertCurrentRows(ctx, tx, table)
}

func PruneRunnerHostMetrics(ctx context.Context, tx pgcore.Transaction, cutoff time.Time, limit int) (int64, error) {
	if cutoff.IsZero() || limit < 1 || limit > runnerstore.MaxRunnerHostPruneBatch {
		return 0, corestore.ErrInvalidPage
	}
	tag, err := tx.DB.Exec(ctx, `DELETE FROM runner_host_metric_segments WHERE ctid IN (SELECT ctid FROM runner_host_metric_segments WHERE organization_id=$1 AND hour <= $2 ORDER BY hour,runner_id,segment_id LIMIT $3)`, tx.Organization, cutoff.UTC(), limit)
	if err != nil {
		return 0, pgcore.MapError(ctx, err)
	}
	return tag.RowsAffected(), nil
}
