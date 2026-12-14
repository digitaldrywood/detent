package coordinator

import (
	"context"
	"encoding/json"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"

	"github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type ProjectActionDeps struct {
	ProposalDeps
	GitHubAvailable    bool
	ReadProject        func(context.Context, hubscope.NativeScope) (projectstore.Record, error)
	ReadWorkflow       func(context.Context, projectstore.Record) (string, error)
	PreviewCommand     func(context.Context, operatortool.Call) (json.RawMessage, error)
	ObserveIssue       func(context.Context, hubscope.NativeScope, string) (tracker.NativeIssue, error)
	ValidateMoveAnswer func(context.Context, hubscope.NativeScope, tracker.NativeIssue, string, string) error
}

type actionExecutor func(context.Context, chat.Action) (chat.ActionExecution, error)

type ActionDispatchDeps struct {
	Authorize          func(context.Context, chat.Action) (context.Context, error)
	ProposalAgent      func(context.Context, chat.Action) (string, error)
	WithAgent          func(context.Context, string) context.Context
	CatalogWrite       func(string) bool
	ExecuteCatalog     actionExecutor
	ExecuteSettings    actionExecutor
	ExecuteArchive     actionExecutor
	ExecuteSplit       actionExecutor
	ExecuteRunner      actionExecutor
	PromoteSpriteToken actionExecutor
	ExecuteSprite      actionExecutor
	ExecuteWorkflow    actionExecutor
	ExecuteProject     func(context.Context, operatortool.Call) (json.RawMessage, error)
	StopRun            func(context.Context, hubscope.NativeScope, chat.Action) (chat.ActionExecution, error)
	CreateIssue        func(context.Context, hubscope.NativeScope, tracker.CreateIssue) (json.RawMessage, error)
	TransitionIssue    func(context.Context, hubscope.NativeScope, string, tracker.Transition, string) (json.RawMessage, error)
	MutateIssue        func(context.Context, hubscope.NativeScope, string, operatortool.WorkArguments) (json.RawMessage, error)
}

type ActionAuthorizationDeps struct {
	SettingsRequirement func(string, string) operatortool.Requirement
	CatalogWrite        func(string) bool
	CatalogRequirement  func(chat.Action) operatortool.Requirement
	Operator            func(context.Context) (hubapi.APICredential, error)
	ReadConversation    func(context.Context, hubscope.NativeScope, string) (conversations.ConversationRecord, error)
}

type ActionContextDeps struct {
	Now                func() time.Time
	TurnTimeout        time.Duration
	AccessTime         func(context.Context, time.Time) context.Context
	Organization       func(context.Context, tracker.OrganizationID) context.Context
	RestoreConnection  func(context.Context, string) error
	OriginatingContext func(context.Context, string, string, string) (context.Context, error)
}

type MoveAnswerDeps struct {
	ReadTenant  func(context.Context, tracker.OrganizationID, func(tenantstore.Reader) error) error
	ReadAttempt func(context.Context, hubscope.NativeScope, string, string) (tracker.NativeAttempt, error)
}

type TurnWriter func(context.Context, string, func(context.Context, tenantstore.Writer, *conversations.ConversationRecord, time.Time) error, ...func(context.Context, *conversations.ConversationPublicationPlan) error) error

type ActionState struct {
	Proposal          *chat.Action
	Decision          chat.ActionStatus
	RecoveredDecision chat.ActionStatus
	InputHash         string
	Claim             ActionClaim
	CompletedResult   *chat.ActionExecution
}

type ActionClaim struct {
	Decision  chat.ActionStatus
	InputHash string
	MessageID string
	Sequence  int64
	CreatedAt time.Time
}

type ActionHTTPDeps struct {
	InvalidRequest   func(echo.Context, error) error
	APIError         func(echo.Context, error, ...any) error
	ReadConversation func(context.Context, hubscope.NativeScope, string) (conversations.ConversationRecord, error)
	Authorize        func(context.Context, hubscope.NativeScope, bool) error
	AuthorizeAction  func(context.Context, chat.Action) (context.Context, error)
	ReadState        func(context.Context, chat.Action) (ActionState, error)
	Claim            func(context.Context, chat.Action) (ActionClaim, error)
	CatalogWrite     func(string) bool
	Execute          actionExecutor
	Publish          func(context.Context, chat.Action, ActionClaim) error
	RecordCompletion func(context.Context, chat.Action, chat.ActionExecution) error
}
