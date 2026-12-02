package boardrecords

import (
	"reflect"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
)

func SameContent(a, b *viewstore.BoardRecord) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if !sameBoardPageContent(a, b) {
		return false
	}
	left, right := *a, *b
	left.PageIssue, right.PageIssue = nil, nil
	left.ListIssue, right.ListIssue = nil, nil
	left.ReporterRelations, right.ReporterRelations = nil, nil
	left.ActorDisplayName, right.ActorDisplayName = nil, nil
	left.ProjectedAt, right.ProjectedAt = time.Time{}, time.Time{}
	left.RefreshAfter, right.RefreshAfter = nil, nil
	left.SourceRevision, left.SourceEventSequence, left.SourceProjectRevision = 0, 0, 0
	right.SourceRevision, right.SourceEventSequence, right.SourceProjectRevision = 0, 0, 0
	for _, record := range []*viewstore.BoardRecord{&left, &right} {
		record.Display = comparableBoardDisplay(record.Display)
		record.CreatedAt = record.CreatedAt.UTC().Truncate(time.Microsecond)
		record.UpdatedAt = record.UpdatedAt.UTC().Truncate(time.Microsecond)
		for _, at := range []**time.Time{&record.Position.Activity, &record.ClosedAt, &record.ExpiresAt} {
			if *at != nil {
				value := (*at).UTC().Truncate(time.Microsecond)
				*at = &value
			}
		}
	}
	return reflect.DeepEqual(left, right)
}

func comparableBoardDisplay(display viewstore.BoardDisplay) viewstore.BoardDisplay {
	if display.Provenance != nil {
		provenance := *display.Provenance
		provenance.CreatedAt = provenance.CreatedAt.UTC().Truncate(time.Microsecond)
		provenance.UpdatedAt = provenance.UpdatedAt.UTC().Truncate(time.Microsecond)
		provenance.ObservedAt = provenance.ObservedAt.UTC().Truncate(time.Microsecond)
		display.Provenance = &provenance
	}
	if display.Attempt != nil {
		attempt := *display.Attempt
		attempt.StartedAt = attempt.StartedAt.UTC().Truncate(time.Microsecond)
		attempt.ExpiresAt = attempt.ExpiresAt.UTC().Truncate(time.Microsecond)
		display.Attempt = &attempt
	}
	if display.Execution != nil {
		execution := *display.Execution
		execution.ExpiresAt = execution.ExpiresAt.UTC().Truncate(time.Microsecond)
		if execution.StartedAt != nil {
			at := execution.StartedAt.UTC().Truncate(time.Microsecond)
			execution.StartedAt = &at
		}
		display.Execution = &execution
	}
	return display
}

func sameBoardPageContent(a, b *viewstore.BoardRecord) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !sameBoardPageContentOnly(a, b) {
		return false
	}
	leftRecord, rightRecord := *a, *b
	leftRecord.PageIssue, rightRecord.PageIssue = a.ListIssue, b.ListIssue
	leftRecord.ReporterRelations, rightRecord.ReporterRelations = nil, nil
	return sameBoardPageContentOnly(&leftRecord, &rightRecord)
}

func sameBoardPageContentOnly(a, b *viewstore.BoardRecord) bool {
	left := newBoardPageModel(a.PageIssue, a.ReporterRelations).values()
	right := newBoardPageModel(b.PageIssue, b.ReporterRelations).values()
	for _, values := range [][]any{left, right} {
		for i, raw := range values {
			switch value := raw.(type) {
			case time.Time:
				values[i] = value.UTC().Truncate(time.Microsecond)
			case *time.Time:
				values[i] = canonicalBoardPageTime(value)
			case []time.Time:
				if value != nil {
					result := make([]time.Time, len(value))
					for j, at := range value {
						result[j] = at.UTC().Truncate(time.Microsecond)
					}
					values[i] = result
				}
			case []*time.Time:
				if value != nil {
					result := make([]*time.Time, len(value))
					for j, at := range value {
						result[j] = canonicalBoardPageTime(at)
					}
					values[i] = result
				}
			}
		}
	}
	return reflect.DeepEqual(left, right)
}

func canonicalBoardPageTime(at *time.Time) *time.Time {
	if at == nil {
		return nil
	}
	value := at.UTC().Truncate(time.Microsecond)
	return &value
}
