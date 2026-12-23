package triagesessions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type ApplyItemError struct {
	Code            string `json:"code"`
	Message         string `json:"message"`
	CurrentRevision int64  `json:"current_revision,omitempty"`
}

type Deps struct {
	Repository                   func() tenantstore.Repository
	Clock                        func() time.Time
	RunDetailStore               func() attachment.DetailStore
	LunaBackend                  func() (runner.AgentBackend, string, error)
	HostedOrganizationBase       string
	AppOrganizationID            func() string
	AppCredential                func(echo.Context) (hubapi.APICredential, int, error)
	AccessAuthority              func(hubscope.NativeScope, bool) accessstore.Authority
	AuthorizeNativeWorkflowScope func(context.Context, accessstore.Reader, hubscope.NativeScope) error
	NativeAPIError               func(echo.Context, error) error
	InvalidAPIRequest            func(echo.Context, error) error
	HydrateCanonicalWorkItem     func(context.Context, corestore.WorkItem, eventstore.CollaborationVersion) (tracker.NativeIssue, error)
	ReadWorkItem                 func(context.Context, hubscope.NativeScope, string) (tracker.NativeIssue, error)
	ResolveOperatorNativeItem    func(context.Context, hubapi.NativeQueryer, hubscope.NativeScope, string) (tracker.NativeIssue, error)
	CreateNativeIssue            func(context.Context, hubscope.NativeScope, tracker.CreateIssue) (json.RawMessage, error)
	UpdateNativeIssue            func(context.Context, hubscope.NativeScope, string, tracker.UpdateIssue) (json.RawMessage, error)
	TransitionNativeIssue        func(context.Context, hubscope.NativeScope, string, tracker.Transition) (json.RawMessage, error)
	CreateNativeComment          func(context.Context, hubscope.NativeScope, string, tracker.CreateComment) (json.RawMessage, error)
	ClassifyFallbackError        func(error) *ApplyItemError
}

type Service struct {
	deps Deps
}

func New(deps Deps) *Service {
	return &Service{deps: deps}
}

func bulkItemRequestID(toolName, projectID, batchRequestID string, index int, identifier string) string {
	var buf []byte
	for _, part := range []string{"detent-bulk-v1", toolName, projectID, batchRequestID, strconv.Itoa(index), identifier} {
		buf = strconv.AppendInt(buf, int64(len(part)), 10)
		buf = append(buf, ':')
		buf = append(buf, part...)
		buf = append(buf, 0)
	}
	sum := sha256.Sum256(buf)
	return "bulk_" + hex.EncodeToString(sum[:])
}
