package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workpage"
	"github.com/digitaldrywood/detent/internal/operatortool"
)

func (s *Service) AttemptCursor(ctx context.Context, scope hubscope.NativeScope, w operatortool.AnalyticsWindow, runner, population string) (reportstore.AnalyticsAttemptCursor, workpage.Cursor, []byte, error) {
	if population != "attempts" && population != "quality_worked" {
		return reportstore.AnalyticsAttemptCursor{}, workpage.Cursor{}, nil, errors.New("invalid analytics attempt population")
	}
	if s.deps.SecretKeys == nil {
		if page := PagingFromContext(ctx); page != nil && page.Name == population && (page.PopulationToken != "" || page.Offset != 0) {
			return reportstore.AnalyticsAttemptCursor{}, workpage.Cursor{}, nil, errors.New("analytics continuation requires configured secret encryption keys")
		}
		return reportstore.AnalyticsAttemptCursor{}, workpage.Cursor{}, nil, nil
	}
	params := url.Values{"organization": {string(scope.Organization)}, "project": {string(scope.Project)}, "from": {w.From.UTC().Format(time.RFC3339Nano)}, "to": {w.To.UTC().Format(time.RFC3339Nano)}, "runner": {runner}}
	BindCohort(params, ctx)
	if page := PagingFromContext(ctx); page != nil && page.Name == population {
		if page.Offset != 0 {
			return reportstore.AnalyticsAttemptCursor{}, workpage.Cursor{}, nil, errors.New("analytics attempt cursor requires a current seek key")
		}
		params.Set("cursor", page.PopulationToken)
	}
	_, cursor, key, err := s.deps.ReadPageLimit(ctx, scope, "operator/analytics/"+population, params, reportstore.AnalyticsAttemptLimit, reportstore.AnalyticsAttemptLimit)
	if err != nil {
		return reportstore.AnalyticsAttemptCursor{}, cursor, key, err
	}
	var after reportstore.AnalyticsAttemptCursor
	if cursor.After != "" {
		var envelope hubsecrets.Envelope
		if json.Unmarshal([]byte(cursor.After), &envelope) != nil {
			return after, cursor, key, errors.New("invalid analytics attempt cursor envelope")
		}
		raw, err := s.deps.SecretKeys.Open(envelope, []byte(cursor.Scope))
		if err != nil {
			return after, cursor, key, err
		}
		defer clear(raw)
		if json.Unmarshal(raw, &after) != nil || after.ID == "" || after.StartedAt.IsZero() || after.Submicro < 0 || after.Submicro > 999 || after.StartedAt.Nanosecond()%1000 != 0 {
			return after, cursor, key, errors.New("invalid analytics attempt seek key")
		}
	}
	return after, cursor, key, nil
}

func (s *Service) EncodeAttemptCursor(cursor workpage.Cursor, key []byte, after reportstore.AnalyticsAttemptCursor, population string) (string, error) {
	raw, err := json.Marshal(after)
	if err != nil {
		return "", err
	}
	defer clear(raw)
	envelope, err := s.deps.SecretKeys.Seal(raw, []byte(cursor.Scope))
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	cursor.After = string(encoded)
	token, err := workpage.Encode(cursor, key)
	if err != nil {
		return "", err
	}
	result := population + ":" + token + ":0"
	if len(result) > 4096 {
		return "", errors.New("analytics attempt cursor exceeds its bound")
	}
	return result, nil
}

func (s *Service) UsageCursor(ctx context.Context, scope hubscope.NativeScope, w operatortool.AnalyticsWindow) (reportstore.AnalyticsUsageCursor, workpage.Cursor, []byte, error) {
	if s.deps.SecretKeys == nil {
		if page := PagingFromContext(ctx); page != nil && page.Name == "usage" && (page.PopulationToken != "" || page.Offset != 0) {
			return reportstore.AnalyticsUsageCursor{}, workpage.Cursor{}, nil, errors.New("analytics continuation requires configured secret encryption keys")
		}
		return reportstore.AnalyticsUsageCursor{}, workpage.Cursor{}, nil, nil
	}
	params := url.Values{"organization": {string(scope.Organization)}, "project": {string(scope.Project)}, "from": {w.From.UTC().Format(time.RFC3339Nano)}, "to": {w.To.UTC().Format(time.RFC3339Nano)}}
	BindCohort(params, ctx)
	if page := PagingFromContext(ctx); page != nil && page.Name == "usage" {
		if page.Offset != 0 {
			return reportstore.AnalyticsUsageCursor{}, workpage.Cursor{}, nil, errors.New("analytics usage cursor requires a current seek key")
		}
		params.Set("cursor", page.PopulationToken)
	}
	_, cursor, key, err := s.deps.ReadPageLimit(ctx, scope, "operator/analytics/usage", params, reportstore.AnalyticsAttemptLimit, reportstore.AnalyticsAttemptLimit)
	if err != nil {
		return reportstore.AnalyticsUsageCursor{}, cursor, key, err
	}
	var after reportstore.AnalyticsUsageCursor
	if cursor.After != "" {
		var envelope hubsecrets.Envelope
		if json.Unmarshal([]byte(cursor.After), &envelope) != nil {
			return after, cursor, key, errors.New("invalid analytics usage cursor envelope")
		}
		raw, err := s.deps.SecretKeys.Open(envelope, []byte(cursor.Scope))
		if err != nil {
			return after, cursor, key, err
		}
		defer clear(raw)
		if json.Unmarshal(raw, &after) != nil || after.Period.IsZero() || after.AttemptID == "" || after.Source < 0 || after.Source > 1 || after.Source == 0 && (after.SourceKey == "" || after.Origin != "") || after.Source == 1 && after.Origin != "" && after.Origin != "import" && after.Origin != "current" || after.Source == 1 && after.SourceKey != "" && (len(after.SourceKey) != 3 || strings.Trim(strings.ToUpper(after.SourceKey), "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "") {
			return after, cursor, key, errors.New("invalid analytics usage seek key")
		}
	}
	return after, cursor, key, nil
}

func (s *Service) EncodeUsageCursor(cursor workpage.Cursor, key []byte, after reportstore.AnalyticsUsageCursor) (string, error) {
	raw, err := json.Marshal(after)
	if err != nil {
		return "", err
	}
	defer clear(raw)
	envelope, err := s.deps.SecretKeys.Seal(raw, []byte(cursor.Scope))
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	cursor.After = string(encoded)
	token, err := workpage.Encode(cursor, key)
	if err != nil {
		return "", err
	}
	result := "usage:" + token + ":0"
	if len(result) > 4096 {
		return "", errors.New("analytics usage cursor exceeds its bound")
	}
	return result, nil
}

func (s *Service) SchedulerCursor(ctx context.Context, scope hubscope.NativeScope, w operatortool.AnalyticsWindow, name string) (eventstore.AnalyticsSchedulerCursor, workpage.Cursor, []byte, error) {
	if name != "decisions" && name != "capacity" {
		return eventstore.AnalyticsSchedulerCursor{}, workpage.Cursor{}, nil, errors.New("invalid scheduler analytics population")
	}
	if s.deps.SecretKeys == nil {
		if page := PagingFromContext(ctx); page != nil && page.Name == name && (page.PopulationToken != "" || page.Offset != 0) {
			return eventstore.AnalyticsSchedulerCursor{}, workpage.Cursor{}, nil, errors.New("analytics continuation requires configured secret encryption keys")
		}
		return eventstore.AnalyticsSchedulerCursor{}, workpage.Cursor{}, nil, nil
	}
	params := url.Values{"organization": {string(scope.Organization)}, "project": {string(scope.Project)}, "from": {w.From.UTC().Format(time.RFC3339Nano)}, "to": {w.To.UTC().Format(time.RFC3339Nano)}}
	BindCohort(params, ctx)
	if page := PagingFromContext(ctx); page != nil && page.Name == name {
		if page.Offset != 0 {
			return eventstore.AnalyticsSchedulerCursor{}, workpage.Cursor{}, nil, errors.New("scheduler analytics cursor requires a current seek key")
		}
		params.Set("cursor", page.PopulationToken)
	}
	_, cursor, key, err := s.deps.ReadPageLimit(ctx, scope, "operator/analytics/"+name, params, reportdata.MaxAnalyticsPopulation, reportdata.MaxAnalyticsPopulation)
	if err != nil {
		return eventstore.AnalyticsSchedulerCursor{}, cursor, key, err
	}
	var after eventstore.AnalyticsSchedulerCursor
	if cursor.After != "" {
		var envelope hubsecrets.Envelope
		if json.Unmarshal([]byte(cursor.After), &envelope) != nil {
			return after, cursor, key, errors.New("invalid scheduler analytics cursor envelope")
		}
		raw, err := s.deps.SecretKeys.Open(envelope, []byte(cursor.Scope))
		if err != nil {
			return after, cursor, key, err
		}
		defer clear(raw)
		if json.Unmarshal(raw, &after) != nil || after.At.IsZero() || after.ID == "" {
			return after, cursor, key, errors.New("invalid scheduler analytics seek key")
		}
	}
	return after, cursor, key, nil
}

func (s *Service) EncodeSchedulerCursor(cursor workpage.Cursor, key []byte, after eventstore.AnalyticsSchedulerCursor, name string) (string, error) {
	raw, err := json.Marshal(after)
	if err != nil {
		return "", err
	}
	defer clear(raw)
	envelope, err := s.deps.SecretKeys.Seal(raw, []byte(cursor.Scope))
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	cursor.After = string(encoded)
	token, err := workpage.Encode(cursor, key)
	if err != nil {
		return "", err
	}
	result := name + ":" + token + ":0"
	if len(result) > 4096 {
		return "", errors.New("scheduler analytics cursor exceeds its bound")
	}
	return result, nil
}

func (s *Service) ResidenceSeek(ctx context.Context, scope hubscope.NativeScope, w operatortool.AnalyticsWindow, live bool) (ResidenceCursor, workpage.Cursor, []byte, error) {
	after := ResidenceCursor{}
	if s.deps.SecretKeys == nil {
		if page := PagingFromContext(ctx); page != nil && (page.Name == "residence_issues" || page.Name == "residence_events") && (page.PopulationToken != "" || page.Offset != 0) {
			return after, workpage.Cursor{}, nil, errors.New("analytics continuation requires configured secret encryption keys")
		}
		return after, workpage.Cursor{}, nil, nil
	}
	params := url.Values{"organization": {string(scope.Organization)}, "project": {string(scope.Project)}, "from": {w.From.UTC().Format(time.RFC3339Nano)}, "to": {w.To.UTC().Format(time.RFC3339Nano)}, "live": {strconv.FormatBool(live)}}
	BindCohort(params, ctx)
	if page := PagingFromContext(ctx); page != nil && (page.Name == "residence_issues" || page.Name == "residence_events") {
		if page.Offset != 0 {
			return after, workpage.Cursor{}, nil, errors.New("residence analytics cursor requires a current seek key")
		}
		params.Set("cursor", page.PopulationToken)
	}
	_, cursor, key, err := s.deps.ReadPageLimit(ctx, scope, "operator/analytics/residence", params, reportdata.MaxAnalyticsPopulation, reportdata.MaxAnalyticsPopulation)
	if err != nil {
		return after, cursor, key, err
	}
	if cursor.After != "" {
		var envelope hubsecrets.Envelope
		if json.Unmarshal([]byte(cursor.After), &envelope) != nil {
			return after, cursor, key, errors.New("invalid residence analytics cursor envelope")
		}
		raw, err := s.deps.SecretKeys.Open(envelope, []byte(cursor.Scope))
		if err != nil {
			return after, cursor, key, err
		}
		defer clear(raw)
		if json.Unmarshal(raw, &after) != nil || after.EventSequence < 0 || (after.EventItem == "") != (after.EventSequence == 0) {
			return after, cursor, key, errors.New("invalid residence analytics seek key")
		}
		if page := PagingFromContext(ctx); page.Name == "residence_issues" && after.EventItem != "" || page.Name == "residence_events" && after.EventItem == "" {
			return after, cursor, key, errors.New("invalid residence analytics population key")
		}
	}
	return after, cursor, key, nil
}

func (s *Service) EncodeResidenceCursor(cursor workpage.Cursor, key []byte, after ResidenceCursor, name string) (string, error) {
	raw, err := json.Marshal(after)
	if err != nil {
		return "", err
	}
	defer clear(raw)
	envelope, err := s.deps.SecretKeys.Seal(raw, []byte(cursor.Scope))
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	cursor.After = string(encoded)
	token, err := workpage.Encode(cursor, key)
	if err != nil {
		return "", err
	}
	result := name + ":" + token + ":0"
	if len(result) > 4096 {
		return "", errors.New("residence analytics cursor exceeds its bound")
	}
	return result, nil
}

func (s *Service) FactSeek(ctx context.Context, scope hubscope.NativeScope, w operatortool.AnalyticsWindow, name string) (FactCursor, workpage.Cursor, []byte, error) {
	after := FactCursor{}
	switch name {
	case "landings", "quality_landings", "quality_events", "quality_evidence", "failures":
	default:
		return after, workpage.Cursor{}, nil, errors.New("invalid analytics fact population")
	}
	if s.deps.SecretKeys == nil {
		if page := PagingFromContext(ctx); page != nil && page.Name == name && (page.PopulationToken != "" || page.Offset != 0) {
			return after, workpage.Cursor{}, nil, errors.New("analytics continuation requires configured secret encryption keys")
		}
		return after, workpage.Cursor{}, nil, nil
	}
	params := url.Values{"organization": {string(scope.Organization)}, "project": {string(scope.Project)}, "from": {w.From.UTC().Format(time.RFC3339Nano)}, "to": {w.To.UTC().Format(time.RFC3339Nano)}}
	BindCohort(params, ctx)
	if page := PagingFromContext(ctx); page != nil && page.Name == name {
		if page.Offset != 0 {
			return after, workpage.Cursor{}, nil, errors.New("analytics fact cursor requires a current seek key")
		}
		params.Set("cursor", page.PopulationToken)
	}
	_, cursor, key, err := s.deps.ReadPageLimit(ctx, scope, "operator/analytics/"+name, params, reportdata.MaxAnalyticsPopulation, reportdata.MaxAnalyticsPopulation)
	if err != nil {
		return after, cursor, key, err
	}
	if cursor.After != "" {
		var envelope hubsecrets.Envelope
		if json.Unmarshal([]byte(cursor.After), &envelope) != nil {
			return after, cursor, key, errors.New("invalid analytics fact cursor envelope")
		}
		raw, err := s.deps.SecretKeys.Open(envelope, []byte(cursor.Scope))
		if err != nil {
			return after, cursor, key, err
		}
		defer clear(raw)
		if json.Unmarshal(raw, &after) != nil {
			return after, cursor, key, errors.New("invalid analytics fact seek key")
		}
	}
	return after, cursor, key, nil
}

func (s *Service) EncodeFactCursor(cursor workpage.Cursor, key []byte, after FactCursor, name string) (string, error) {
	raw, err := json.Marshal(after)
	if err != nil {
		return "", err
	}
	defer clear(raw)
	envelope, err := s.deps.SecretKeys.Seal(raw, []byte(cursor.Scope))
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	cursor.After = string(encoded)
	token, err := workpage.Encode(cursor, key)
	if err != nil {
		return "", err
	}
	result := name + ":" + token + ":0"
	if len(result) > 4096 {
		return "", errors.New("analytics fact cursor exceeds its bound")
	}
	return result, nil
}
