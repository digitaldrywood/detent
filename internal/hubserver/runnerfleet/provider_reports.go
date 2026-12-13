package runnerfleet

import (
	"context"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
)

func ValidateProviderReports(reports []providercapacity.Report) error {
	if err := providercapacity.Validate(reports); err != nil {
		return hubapi.NativeInvalid(err.Error())
	}
	return nil
}

func ApplyTenantProviderDeclarations(ctx context.Context, reader any, reports []providercapacity.Report) ([]providercapacity.Report, error) {
	if len(reports) == 0 {
		return reports, nil
	}
	store, ok := reader.(runnerstore.ProviderDeclarationReader)
	if !ok {
		return reports, nil
	}
	declarations, err := store.ProviderCapacityDeclarations(ctx)
	if err != nil {
		return nil, err
	}
	return providercapacity.ApplyDeclarations(reports, declarations), nil
}

func MergeRunnerProviderReports(previous, reports []providercapacity.Report, now time.Time) []providercapacity.Report {
	merged := slices.Clone(reports)
	if merged == nil {
		merged = []providercapacity.Report{}
	}
	for i, report := range merged {
		for _, prior := range previous {
			if prior.Backend != report.Backend || prior.Provider != report.Provider || prior.AccountAlias != report.AccountAlias || prior.SharedAccountAlias != report.SharedAccountAlias || prior.ObservedAt.After(now) {
				continue
			}
			if report.ObservedAt.After(now) || prior.ObservedAt.After(report.ObservedAt) || prior.ObservedAt.Equal(report.ObservedAt) && prior.Availability == "exhausted" && report.Availability != "exhausted" {
				merged[i] = prior
			}
		}
	}
	return merged
}
