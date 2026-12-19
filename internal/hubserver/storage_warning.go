package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type storageWarning struct {
	UsedBytes      int64  `json:"used_bytes"`
	AllowanceBytes int64  `json:"allowance_bytes"`
	Message        string `json:"message"`
}

func newStorageWarning(used, allowance int64) *storageWarning {
	if allowance <= 0 || used < allowance-allowance/10 {
		return nil
	}
	percent := int(float64(used) / float64(allowance) * 100)
	return &storageWarning{UsedBytes: used, AllowanceBytes: allowance, Message: fmt.Sprintf(
		"Storage is %d%% full (%s of %s). At 100%% this organization stops accepting new issues, comments and uploads until you upgrade the plan or delete issues.",
		percent, storageWarningBytes(used), storageWarningBytes(allowance))}
}

func storageWarningBytes(value int64) string {
	switch {
	case value >= 1e9:
		return fmt.Sprintf("%.2f GB", float64(value)/1e9)
	case value >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(value)/1e6)
	default:
		return fmt.Sprintf("%d kB", value/1e3)
	}
}

func storageWarningFor(ctx context.Context, reader tenantstore.Reader, allowance int64) (*storageWarning, error) {
	used, err := reader.CollaborationBytes(ctx)
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return nil, err
	}
	return newStorageWarning(used, allowance), nil
}

func (s *Service) currentStorageWarning(ctx context.Context, organization tracker.OrganizationID) (*storageWarning, error) {
	var warning *storageWarning
	err := s.AccessRead(ctx, organization, func(reader tenantstore.Reader) error {
		entitlement, err := hubapi.FeatureResult(s.database.plansService().EntitlementRecord(ctx, reader, s.config.Clock()))
		if err != nil {
			return err
		}
		warning, err = storageWarningFor(ctx, reader, entitlement.Allowances["collaboration_bytes"])
		return err
	})
	return warning, err
}

func (s *Service) storageWarningToolResult(ctx context.Context, name string, result operatortool.Result) operatortool.Result {
	organization := operatortool.CurrentConnection(ctx).Identity.OrganizationID
	if organization == "" || s.database == nil || s.database.plansService().Plans() == nil {
		return result
	}
	warning, err := s.currentStorageWarning(ctx, tracker.OrganizationID(organization))
	if err != nil {
		s.config.Logger.WarnContext(ctx, "read storage warning", "error", err)
		return result
	}
	if warning == nil {
		return result
	}
	raw, err := json.Marshal(warning)
	if err != nil {
		return result
	}
	result.Content = operatortool.WithStorageWarning(result.Content, raw, operatortool.ResultByteLimit(name))
	return result
}
