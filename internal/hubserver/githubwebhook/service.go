package githubwebhook

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/githubcontract"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const maxBodyBytes = 2 << 20

type Integration struct {
	Scope      hubapi.Scope
	Repository string
	Import     func(context.Context, string, string, string, string, tracker.GitHubIssuePreview, tracker.GitHubIssueSnapshot) error
	Apply      func(context.Context, string, tracker.NativeWorkItemID, string, string, tracker.GitHubIssueSnapshot) error
}

type Deps struct {
	Repository       tenantstore.Repository
	Organization     tracker.OrganizationID
	Details          attachment.DetailStore
	Now              func() time.Time
	Jitter           func() float64
	Logger           *slog.Logger
	Secret           []byte
	Retention        time.Duration
	Unavailable      error
	DeliveryConflict error
	Context          func(context.Context) context.Context
	Error            func(echo.Context, error, ...any) error
	Integration      func(context.Context, tracker.OrganizationID, tracker.ProjectID) (Integration, error)
	ValidCommit      func(string) bool
}

type Service struct{ deps Deps }

func New(deps Deps) *Service { return &Service{deps: deps} }

type webhookResponse struct {
	DeliveryID string `json:"delivery_id"`
	Duplicate  bool   `json:"duplicate"`
}

type webhookErrorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func SnapshotFromSource(source githubcontract.IssueSource, now time.Time) tracker.GitHubIssueSnapshot {
	author := strings.TrimSpace(source.AuthorID)
	displayAuthor := author
	if displayAuthor == "" {
		displayAuthor = "unavailable"
	}
	return tracker.GitHubIssueSnapshot{
		URL:                 source.URL,
		Title:               source.Title,
		Body:                source.Body,
		State:               strings.ToLower(strings.TrimSpace(source.State)),
		Labels:              slices.Clone(source.Labels),
		Provenance:          tracker.Provenance{Provider: "github", ExternalID: source.NodeID, AuthorID: displayAuthor, CreatedAt: source.CreatedAt, UpdatedAt: source.UpdatedAt, ObservedAt: now},
		AuthorUnavailable:   author == "",
		SourceAuthenticated: true,
		AuthenticatedAuthor: author,
	}
}
