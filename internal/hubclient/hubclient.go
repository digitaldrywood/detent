package hubclient

import (
	"context"

	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/api/conversationclient"
	"github.com/digitaldrywood/detent/internal/hubclient/api/operatorclient"
	"github.com/digitaldrywood/detent/internal/hubclient/dispatch"
	"github.com/digitaldrywood/detent/internal/hubclient/nativechange"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type APIError = api.APIError

type Client = api.Client

type Config = api.Config
type ConversationAttachment = conversationclient.ConversationAttachment
type ConversationBindRequest = conversationclient.ConversationBindRequest
type ConversationBindResponse = conversationclient.ConversationBindResponse
type ConversationControl = conversationclient.ConversationControl
type ConversationControlsPage = conversationclient.ConversationControlsPage
type ConversationExpected = conversationclient.ConversationExpected
type ConversationIdentity = conversationclient.ConversationIdentity
type ConversationTurnEventsRequest = conversationclient.ConversationTurnEventsRequest
type ConversationUnbindRequest = conversationclient.ConversationUnbindRequest

func EnrollRunner(ctx context.Context, path string, organization tracker.OrganizationID, enrollment string, machine Machine) (identity runnerauth.Identity, resultErr error) {
	return api.EnrollRunner(ctx, path, organization, enrollment, machine)
}

var ErrNoClaimableWork = api.ErrNoClaimableWork
var ErrNoWorkspace = api.ErrNoWorkspace
var ErrStaleConversation = conversationclient.ErrStaleConversation
var ErrStaleWorkspace = api.ErrStaleWorkspace
var ErrUnavailable = api.ErrUnavailable
var ErrWorkspacesNotServed = api.ErrWorkspacesNotServed

type FleetClient = operatorclient.FleetClient

type Machine = api.Machine

type NativeClient = api.NativeClient
type NativeConnector = api.NativeConnector

type NativePullRequestReference = api.NativePullRequestReference

func New(config Config) (*Client, error) { return api.New(config) }

func NewFleetClient(client *Client, organization tracker.OrganizationID, projects map[string]tracker.ProjectID) (*FleetClient, error) {
	return operatorclient.NewFleetClient(client, organization, projects)
}
func NewNativeConnector(client *NativeClient) (*NativeConnector, error) {
	return api.NewNativeConnector(client)
}
func NewRunnerReader(config Config) (*Client, error) { return api.NewRunnerReader(config) }
func NewWorkspaceClaimer(native *NativeClient, config WorkspaceLaneConfig) (*WorkspaceClaimer, error) {
	return api.NewWorkspaceClaimer(native, config)
}

func RefreshRunner(ctx context.Context, path string, rotate bool) (identity runnerauth.Identity, resultErr error) {
	return api.RefreshRunner(ctx, path, rotate)
}

type WorkspaceActionRunReport = api.WorkspaceActionRunReport
type WorkspaceBindRequest = api.WorkspaceBindRequest
type WorkspaceBindResponse = api.WorkspaceBindResponse
type WorkspaceCheckout = api.WorkspaceCheckout
type WorkspaceClaimState = api.WorkspaceClaimState
type WorkspaceClaimer = api.WorkspaceClaimer

type WorkspaceHeartbeatRequest = api.WorkspaceHeartbeatRequest
type WorkspaceHeartbeatResponse = api.WorkspaceHeartbeatResponse
type WorkspaceIdentity = api.WorkspaceIdentity

const WorkspaceItemLabel = api.WorkspaceItemLabel

type WorkspaceLaneConfig = api.WorkspaceLaneConfig
type WorkspaceUnbindRequest = api.WorkspaceUnbindRequest

type Scheduler = dispatch.Scheduler
type SchedulerConfig = dispatch.SchedulerConfig

func NewScheduler(client *Client, config SchedulerConfig) (*Scheduler, error) {
	if config.ExecutionFactory == nil {
		config.ExecutionFactory = nativechange.NewExecution
	}
	if config.CompletionRestorer == nil {
		config.CompletionRestorer = nativechange.RestoreCompletion
	}
	return dispatch.NewScheduler(client, config)
}
