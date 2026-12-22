package nativechange

import (
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/api/conversationclient"
)

type APIError = api.APIError

type Client = api.Client

type Config = api.Config

type ConversationBindRequest = conversationclient.ConversationBindRequest
type ConversationBindResponse = conversationclient.ConversationBindResponse
type ConversationControl = conversationclient.ConversationControl
type ConversationControlsPage = conversationclient.ConversationControlsPage
type ConversationExpected = conversationclient.ConversationExpected
type ConversationIdentity = conversationclient.ConversationIdentity
type ConversationTurnEventsRequest = conversationclient.ConversationTurnEventsRequest
type ConversationUnbindRequest = conversationclient.ConversationUnbindRequest

var ErrNoClaimableWork = api.ErrNoClaimableWork

var ErrStaleConversation = conversationclient.ErrStaleConversation

var ErrUnavailable = api.ErrUnavailable

type Machine = api.Machine

type NativeClient = api.NativeClient
type NativeConnector = api.NativeConnector

type NativePullRequestReference = api.NativePullRequestReference

func New(config Config) (*Client, error) { return api.New(config) }
func NewNativeConnector(client *NativeClient) (*NativeConnector, error) {
	return api.NewNativeConnector(client)
}

type SessionTimings = api.SessionTimings

type FleetClient = api.FleetClient
