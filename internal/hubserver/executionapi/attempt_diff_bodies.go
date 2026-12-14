package executionapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/diffbody"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (d DiffDeps) diffBodyService(c echo.Context) bool {
	claims, ok := d.ServiceClaims(c)
	return ok && claims.Kind == cloudassert.KindService
}

func (d DiffDeps) AttemptDiffBodyExists(c echo.Context) error {
	ctx := c.Request().Context()
	if !d.diffBodyService(c) {
		return d.HTTPError(c, hubapi.NativeNotFound())
	}
	var input struct {
		Key string `json:"key"`
	}
	if err := hubapi.DecodeAPIJSON(c, &input); err != nil {
		return d.InvalidRequest(c, err)
	}
	claims, _ := d.ServiceClaims(c)
	parts := strings.Split(input.Key, "/")
	if len(parts) != 7 || parts[1] != claims.Audience {
		return d.HTTPError(c, hubapi.NativeNotFound())
	}
	exists, err := d.ManifestDiffBodyExists(ctx, input.Key)
	if err != nil {
		return d.HTTPError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]bool{"exists": exists})
}

func (d DiffDeps) ManifestDiffBodyExists(ctx context.Context, key string) (bool, error) {
	parts := strings.Split(key, "/")
	if len(parts) != 7 {
		return false, nil
	}
	ref := diffbody.Reference{Key: key, SHA256: parts[6], Bytes: 1}
	if ref.Validate(parts[1], parts[3], 1) != nil {
		return false, nil
	}
	if d.Repository == nil {
		return false, d.Unavailable("Diff body reference storage is unavailable")
	}
	var referenced, complete bool
	err := d.Repository.ReadTenant(ctx, tracker.OrganizationID(parts[1]), corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		referenced, complete, err = r.AttemptDiffBodyReferenced(ctx, tracker.ProjectID(parts[3]), key)
		return err
	})
	if err != nil {
		return false, err
	}
	if !referenced && !complete {
		return false, d.Unavailable("Diff body references are not fully indexed")
	}
	return referenced, nil
}

func (d DiffDeps) PruneSupersededAttemptDiffs(c echo.Context) error {
	ctx := c.Request().Context()
	if !d.diffBodyService(c) {
		return d.HTTPError(c, hubapi.NativeNotFound())
	}
	var input struct {
		Limit int `json:"limit"`
	}
	if err := hubapi.DecodeAPIJSON(c, &input); err != nil {
		return d.InvalidRequest(c, err)
	}
	if input.Limit <= 0 {
		input.Limit = 50
	}
	if input.Limit > 100 {
		input.Limit = 100
	}
	if d.Repository == nil {
		return d.HTTPError(c, d.Unavailable("Diff storage is unavailable"))
	}
	claims, _ := d.ServiceClaims(c)
	organization := tracker.OrganizationID(claims.Audience)
	var diffIDs []string
	if err := d.Repository.ReadTenant(ctx, organization, corestore.Background, func(r tenantstore.Reader) error {
		reader, ok := r.(leasestore.DiffExpiryReader)
		if !ok {
			return nil
		}
		var err error
		diffIDs, err = reader.SupersededAttemptDiffCandidates(ctx, input.Limit)
		return err
	}); err != nil {
		return d.HTTPError(c, err)
	}
	pruned := 0
	for _, diffID := range diffIDs {
		var removed bool
		if err := d.Repository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
			writer, ok := w.(leasestore.DiffExpiryWriter)
			if !ok {
				return nil
			}
			var err error
			removed, err = writer.PruneSupersededAttemptDiff(ctx, diffID)
			return err
		}); err != nil {
			return d.HTTPError(c, err)
		}
		if removed {
			pruned++
		}
	}
	return c.JSON(http.StatusOK, map[string]int{"pruned": pruned})
}
