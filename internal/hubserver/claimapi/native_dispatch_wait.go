package claimapi

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventbroker"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func DispatchNotificationKey(organization tracker.OrganizationID) string {
	return "dispatch:" + string(organization)
}

func ProjectDispatchNotificationKey(organization tracker.OrganizationID, project tracker.ProjectID) string {
	return "dispatch:" + string(organization) + ":project:" + string(project)
}

func RunnerDispatchNotificationKey(organization tracker.OrganizationID, runnerID string) string {
	return "dispatch:" + string(organization) + ":runner:" + runnerID
}

func compositeDispatchCursor(orgCursor, projectCursor, runnerCursor string) string {
	projectRev := cursorRevision(projectCursor)
	runnerRev := cursorRevision(runnerCursor)
	if projectRev == "0" && runnerRev == "0" {
		return orgCursor
	}
	return orgCursor + "|p:" + projectRev + "|r:" + runnerRev
}

func cursorRevision(cursor string) string {
	if idx := strings.LastIndexByte(cursor, ':'); idx >= 0 && idx+1 < len(cursor) {
		return cursor[idx+1:]
	}
	return "0"
}

type WaitDeps struct {
	NewTimer        func(time.Duration) *time.Timer
	Repository      tenantstore.Repository
	Now             func() time.Time
	HTTPError       func(echo.Context, error, ...any) error
	AuthorizeAccess func(context.Context, accessstore.Reader, hubscope.NativeScope, bool) error
	Cursor          func(string) string
	Subscribe       func(string) (*eventbroker.Subscription, func())
}

func (d WaitDeps) WaitNativeCandidates(c echo.Context) error {
	wait := 30
	if value := c.QueryParam("wait"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > 30 {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Wait must be between 1 and 30 seconds"))
		}
		wait = parsed
	}
	scope := hubscope.NativeRequestScope(c)
	orgKey := DispatchNotificationKey(scope.Organization)
	projectKey := ProjectDispatchNotificationKey(scope.Organization, scope.Project)
	runnerKey := RunnerDispatchNotificationKey(scope.Organization, scope.Credential.Runner.RunnerID)
	readCursor := func() string {
		return compositeDispatchCursor(d.Cursor(orgKey), d.Cursor(projectKey), d.Cursor(runnerKey))
	}
	readCursor()
	authorize := func() error {
		ctx := c.Request().Context()
		now := d.Now().UTC()
		return d.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
			if err := d.AuthorizeAccess(ctx, r, scope, false); err != nil {
				var lookup *accessstore.LookupError
				if errors.Is(err, accessstore.ErrDenied) && errors.As(err, &lookup) && lookup.Step == "credential" {
					return hubscope.RunnerUnauthorized()
				}
				return err
			}
			identity, err := r.RunnerIdentityByCredential(ctx, scope.Credential.ID)
			if err != nil {
				return err
			}
			if !runnerfleet.RunnerIdentityMatchesHeldLease(identity, scope.Organization, scope.Credential.Runner.RunnerID, scope.Credential.ID, scope.Credential.Runner.MachineID, now) || now.Before(identity.LastHeartbeatAt) || !now.Before(identity.LastHeartbeatAt.Add(runnerauth.HeartbeatTimeout)) || !slices.Contains(identity.Operations, runnerauth.Claim) {
				return tracker.ErrMachineNotFound
			}
			allowed, err := r.RunnerProjectAuthorized(ctx, identity.RunnerID, scope.Project, now)
			if err != nil {
				return err
			}
			if !allowed {
				return accessstore.ErrDenied
			}
			return nil
		})
	}
	if err := authorize(); err != nil {
		return d.HTTPError(c, err)
	}
	orgSub, cancelOrg := d.Subscribe(orgKey)
	defer cancelOrg()
	projectSub, cancelProject := d.Subscribe(projectKey)
	defer cancelProject()
	runnerSub, cancelRunner := d.Subscribe(runnerKey)
	defer cancelRunner()
	select {
	case <-orgSub.Closed():
		c.Response().Header().Set("Retry-After", "1")
		return c.NoContent(http.StatusServiceUnavailable)
	case <-projectSub.Closed():
		c.Response().Header().Set("Retry-After", "1")
		return c.NoContent(http.StatusServiceUnavailable)
	case <-runnerSub.Closed():
		c.Response().Header().Set("Retry-After", "1")
		return c.NoContent(http.StatusServiceUnavailable)
	default:
	}
	cursor := readCursor()
	if c.QueryParam("after") == cursor {
		newTimer := d.NewTimer
		if newTimer == nil {
			newTimer = time.NewTimer
		}
		timer := newTimer(time.Duration(wait) * time.Second)
		defer timer.Stop()
		select {
		case <-c.Request().Context().Done():
			return c.Request().Context().Err()
		case <-orgSub.Closed():
			c.Response().Header().Set("Retry-After", "1")
			return c.NoContent(http.StatusServiceUnavailable)
		case <-projectSub.Closed():
			c.Response().Header().Set("Retry-After", "1")
			return c.NoContent(http.StatusServiceUnavailable)
		case <-runnerSub.Closed():
			c.Response().Header().Set("Retry-After", "1")
			return c.NoContent(http.StatusServiceUnavailable)
		case <-timer.C:
		case <-orgSub.Wake():
		case <-projectSub.Wake():
		case <-runnerSub.Wake():
		}
		if err := authorize(); err != nil {
			return d.HTTPError(c, err)
		}
	}
	return c.JSON(http.StatusOK, struct {
		Cursor string `json:"cursor"`
	}{readCursor()})
}
