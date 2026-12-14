package postgres

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgquery"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type OrganizationWorkspacePolicy struct {
	Enabled           bool
	RequestTimeout    time.Duration
	RetainAfterRun    time.Duration
	IdleTimeout       time.Duration
	MaxLifetime       time.Duration
	PlanMaxOpen       int
	PersonMaxOpen     int
	RelayMemoryBytes  int64
	FilesDeny         []string
	TerminalEnabled   bool
	TerminalIsolation string
	TerminalRecord    *bool
}

func (r *Repository) OrganizationWorkspacePolicy(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload) (OrganizationWorkspacePolicy, bool, error) {
	var policy OrganizationWorkspacePolicy
	var found bool
	err := r.transaction(ctx, organization, workload, true, func(s *session) error {
		row, err := s.queries.OrganizationWorkspacePolicy(ctx, organization)
		if err != nil {
			mapped := mapError(ctx, err)
			if errors.Is(mapped, corestore.ErrNotFound) {
				return nil
			}
			return mapped
		}
		found = true
		var record *bool
		if row.TerminalRecord.Valid {
			v := row.TerminalRecord.Bool
			record = &v
		}
		policy = OrganizationWorkspacePolicy{
			Enabled:           row.Enabled,
			RequestTimeout:    time.Duration(row.RequestTimeoutNs),
			RetainAfterRun:    time.Duration(row.RetainAfterRunNs),
			IdleTimeout:       time.Duration(row.IdleTimeoutNs),
			MaxLifetime:       time.Duration(row.MaxLifetimeNs),
			PlanMaxOpen:       int(row.PlanMaxOpen),
			PersonMaxOpen:     int(row.PersonMaxOpen),
			RelayMemoryBytes:  row.RelayMemoryBytes,
			FilesDeny:         slices.Clone(row.FilesDeny),
			TerminalEnabled:   row.TerminalEnabled,
			TerminalIsolation: row.TerminalIsolation,
			TerminalRecord:    record,
		}
		return nil
	})
	return policy, found, err
}

func (r *Repository) SaveOrganizationWorkspacePolicy(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, policy OrganizationWorkspacePolicy) error {
	var record pgtype.Bool
	if policy.TerminalRecord != nil {
		record = pgtype.Bool{Bool: *policy.TerminalRecord, Valid: true}
	}
	filesDeny := policy.FilesDeny
	if filesDeny == nil {
		filesDeny = []string{}
	}
	return r.transaction(ctx, organization, workload, false, func(s *session) error {
		return mapError(ctx, s.queries.SaveOrganizationWorkspacePolicy(ctx, pgquery.SaveOrganizationWorkspacePolicyParams{
			OrganizationID:    organization,
			Enabled:           policy.Enabled,
			RequestTimeoutNs:  int64(policy.RequestTimeout),
			RetainAfterRunNs:  int64(policy.RetainAfterRun),
			IdleTimeoutNs:     int64(policy.IdleTimeout),
			MaxLifetimeNs:     int64(policy.MaxLifetime),
			PlanMaxOpen:       int32(policy.PlanMaxOpen),
			PersonMaxOpen:     int32(policy.PersonMaxOpen),
			RelayMemoryBytes:  policy.RelayMemoryBytes,
			FilesDeny:         filesDeny,
			TerminalEnabled:   policy.TerminalEnabled,
			TerminalIsolation: policy.TerminalIsolation,
			TerminalRecord:    record,
		}))
	})
}
