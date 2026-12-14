package projectops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/attachmentstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/projecticon"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type SetProjectIconRequest struct {
	tracker.Mutation
	Icon             projecticon.Icon `json:"icon"`
	Content          []byte           `json:"content_base64,omitempty"`
	ExpectedRevision tracker.Revision `json:"expected_revision,string"`
}

type IconDeps struct {
	Repository               tenantstore.Repository
	Clock                    func() time.Time
	Icons                    attachment.IconStore
	InvalidAPIRequest        func(c echo.Context, err error) error
	NativeAPIError           func(c echo.Context, err error, attributes ...any) error
	OperationID              func(scope hubscope.NativeScope, method, suffix string) string
	NativeCommandReplay      func(ctx context.Context, scope hubscope.NativeScope, operation, key string, input any) (json.RawMessage, bool, error)
	ReadProjectRecord        func(ctx context.Context, scope hubscope.NativeScope) (projectstore.Record, error)
	ProjectIntegrationRecord func(record projectstore.Record) any
	RequireFeatureRecord     func(ctx context.Context, w tenantstore.Writer, feature string, now time.Time) error
	TenantReceiptMutation    func(ctx context.Context, scope hubscope.NativeScope, operation string, mutation tracker.Mutation, input any, value any, write func(tenantstore.Writer) error) (json.RawMessage, error)
	AuthorizeAccessScope     func(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope, write bool) error
	AttachmentQuotaLimit     func(ctx context.Context, r tenantstore.Reader) (int64, error)
}

type IconService struct {
	deps IconDeps
}

func NewIcon(deps IconDeps) *IconService {
	return &IconService{deps: deps}
}

func (s *IconService) SetProjectIcon(c echo.Context) error {
	var request SetProjectIconRequest
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.deps.InvalidAPIRequest(c, err)
	}
	scope := hubscope.NativeRequestScope(c)
	scope.RequireHostedAdmin = true
	raw, err := s.SetProjectIconCommand(c.Request().Context(), scope, request)
	if err != nil {
		return s.deps.NativeAPIError(c, err)
	}
	return c.JSONBlob(http.StatusOK, raw)
}

func (s *IconService) SetProjectIconCommand(ctx context.Context, scope hubscope.NativeScope, request SetProjectIconRequest) (json.RawMessage, error) {
	scope.RequireHostedAdmin = true
	if scope.Credential.Hosted == nil && scope.Credential.Scope != hubapi.APIScopeAdmin {
		return nil, &hubapi.NativeError{Code: "forbidden", Message: "Project administration is required", Status: http.StatusForbidden, PublicMessage: true}
	}
	if request.Icon.Kind == "image" {
		normalized, err := projecticon.Normalize(request.Content)
		if err != nil {
			return nil, hubapi.NativePublicInvalid(err.Error())
		}
		request.Content = normalized
	}
	options := hubapi.NativeCommandOptions{OperationID: s.deps.OperationID(scope, "PUT", "/icon"), Feature: "collaboration"}
	if raw, found, err := s.deps.NativeCommandReplay(ctx, scope, options.OperationID, request.IdempotencyKey, request); found || err != nil {
		return raw, err
	}
	if request.ExpectedRevision <= 0 {
		return nil, hubapi.NativePublicInvalid("A positive expected revision is required")
	}
	icon := request.Icon
	if icon.ImageKey != "" || icon.ImageSHA256 != "" || icon.URL != "" || icon.Kind != "image" && len(request.Content) != 0 {
		return nil, hubapi.NativePublicInvalid("Image references are server owned")
	}
	if err := icon.Validate(); err != nil {
		return nil, hubapi.NativePublicInvalid(err.Error())
	}
	current, err := s.deps.ReadProjectRecord(ctx, scope)
	if err != nil {
		return nil, err
	}
	if tracker.Revision(current.Settings.Revision) != request.ExpectedRevision {
		return nil, hubapi.NativeConflict(tracker.Revision(current.Settings.Revision))
	}
	var record *attachment.Metadata
	if icon.Kind == "image" {
		content := request.Content
		store := s.deps.Icons
		if store == nil {
			return nil, hubapi.NativePublicInvalid("Image storage is unavailable")
		}
		icon.ImageKey = conversation.NewAttachmentID()
		digest := sha256.Sum256(content)
		icon.ImageSHA256 = hex.EncodeToString(digest[:])
		record = &attachment.Metadata{ID: icon.ImageKey, Name: "project-icon.png", ContentType: "image/png", Size: int64(len(content)), SHA256: icon.ImageSHA256, Width: 128, Height: 128}
		if err := s.accountProjectIcon(ctx, scope, *record); err != nil {
			return nil, err
		}
		if err := store.PutIcon(ctx, string(scope.Organization), icon.ImageKey, content); err != nil {
			return nil, s.cleanupProjectIcon(ctx, scope, record.ID, fmt.Errorf("upload project icon: %w", err))
		}
	}
	current.Settings.Icon = icon
	current.Settings.Revision++
	value := s.deps.ProjectIntegrationRecord(current)
	applied := false
	raw, err := s.deps.TenantReceiptMutation(ctx, scope, options.OperationID, request.Mutation, request, value, func(w tenantstore.Writer) error {
		if err := hubapi.FromFeatureError(s.deps.RequireFeatureRecord(ctx, w, "collaboration", s.deps.Clock())); err != nil {
			return err
		}
		latest, err := w.ProjectMetadata(ctx, scope.Project)
		if err != nil {
			return err
		}
		if tracker.Revision(latest.Settings.Revision) != request.ExpectedRevision {
			return hubapi.NativeConflict(tracker.Revision(latest.Settings.Revision))
		}
		if latest.Settings.Icon.Kind == "image" {
			if err := w.DeleteIconAttachment(ctx, scope.Project, latest.Settings.Icon.ImageKey, s.deps.Clock()); err != nil {
				return err
			}
		}
		if err := w.UpdateProjectIcon(ctx, scope.Project, int64(request.ExpectedRevision), icon); err != nil {
			return err
		}
		applied = true
		return nil
	})
	if record != nil && (err != nil || !applied) {
		err = s.cleanupProjectIcon(ctx, scope, record.ID, err)
	}
	return raw, err
}

func (s *IconService) accountProjectIcon(ctx context.Context, scope hubscope.NativeScope, record attachment.Metadata) error {
	return s.deps.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := s.deps.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		return s.CreateIconAttachment(ctx, w, scope, record)
	})
}

func (s *IconService) CreateIconAttachment(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, record attachment.Metadata) error {
	limit, err := s.deps.AttachmentQuotaLimit(ctx, w)
	if err != nil {
		return err
	}
	usage, err := w.AdjustCollaborationBytes(ctx, record.Size, limit)
	if errors.Is(err, corestore.ErrNotFound) {
		return hubapi.AttachmentAccountingUnavailable()
	}
	if err != nil {
		return err
	}
	if !usage.Allowed {
		return &hostedplans.LimitError{Resource: "collaboration_bytes", Allowance: limit, Consumption: usage.Used}
	}
	record.ProjectID, record.Uploader, record.CreatedAt = string(scope.Project), scope.Credential.ID, s.deps.Clock()
	return w.CreateAttachment(ctx, attachmentstore.Record{OrganizationID: scope.Organization, Metadata: record, Kind: "attachment", Retention: "organization"})
}

func (s *IconService) cleanupProjectIcon(ctx context.Context, scope hubscope.NativeScope, id string, err error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	deleteErr := s.deps.Repository.WriteTenant(cleanup, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		return w.DeleteIconAttachment(cleanup, scope.Project, id, s.deps.Clock())
	})
	if deleteErr != nil {
		return errors.Join(err, fmt.Errorf("tombstone uncommitted project icon: %w", deleteErr))
	}
	return err
}
