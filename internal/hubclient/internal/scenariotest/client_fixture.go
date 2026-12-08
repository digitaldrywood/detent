package scenariotest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/checkpoint"
	"github.com/digitaldrywood/detent/internal/hubclient/dispatch"
	"github.com/digitaldrywood/detent/internal/hubclient/internal/testsupport"

	executioncontract "github.com/digitaldrywood/detent/internal/hubclient/execution"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func CreateTestClient(t testing.TB, config Config, constructors ...Constructors) (*Client, error) {
	t.Helper()
	config.SessionTimings = api.SessionTimings{FlushInterval: 20 * time.Millisecond, ReportBackoff: 10 * time.Millisecond}
	if config.HTTPClient == nil {
		transport := http.DefaultTransport
		if standard, ok := transport.(*http.Transport); ok {
			transport = standard.Clone()
		}
		config.HTTPClient = &http.Client{Transport: transport}
	}
	lease := *config.HTTPClient
	if transport, ok := lease.Transport.(*http.Transport); ok {
		lease.Transport = transport.Clone()
	}
	config.LeaseHTTPClient = &lease
	fixture := &ClientFixture{Config: config, HTTPClient: config.HTTPClient, leaseHTTPClient: &lease}
	if len(constructors) > 0 {
		fixture.constructors = constructors[0]
	}
	fixture.BaseURL, _ = url.Parse(config.URL)
	clock := config.Now
	if clock == nil {
		clock = time.Now
	}
	config.Now = func() time.Time { return clock().Add(time.Duration(fixture.Offset.Load())) }
	config.ArtifactSettings = func() (string, int64) {
		fixture.mu.RLock()
		defer fixture.mu.RUnlock()
		return fixture.Config.ArtifactServiceID, fixture.Config.ArtifactBytes
	}
	original := config.TokenSource
	if original != nil {
		config.TokenSource = func() string {
			fixture.mu.RLock()
			source := fixture.Config.TokenSource
			fixture.mu.RUnlock()
			return source()
		}
	}
	requestClient := *config.HTTPClient
	fixture.Requests = testsupport.NewTransport(requestClient.Transport)
	requestClient.Transport = fixture.Requests
	fixture.HTTPClient = &requestClient
	config.HTTPClient = &requestClient
	renewalClient := *config.LeaseHTTPClient
	fixture.renewals = testsupport.NewTransport(renewalClient.Transport)
	renewalClient.Transport = fixture.renewals
	fixture.leaseHTTPClient = &renewalClient
	config.LeaseHTTPClient = &renewalClient

	client, err := New(config)
	if err != nil {
		return nil, err
	}
	clientFixtures.Store(client, fixture)
	t.Cleanup(func() {
		clientFixtures.Delete(client)
		fixture.HTTPClient.CloseIdleConnections()
		renewalClient.CloseIdleConnections()
	})
	return client, nil
}

func FixtureSchedulerMachine(scheduler *Scheduler) Machine {
	value, ok := SchedulerFixtures.Load(scheduler)
	if !ok {
		panic("scheduler fixture is not registered")
	}
	return value.(*SchedulerFixture).Config.Machine
}

var SchedulerFixtures sync.Map

type Scheduler = dispatch.Scheduler

type SchedulerFixture struct {
	Config SchedulerConfig
	now    atomic.Pointer[time.Time]
}

func FixtureClient(client *Client) *ClientFixture {
	value, ok := clientFixtures.Load(client)
	if !ok {
		panic("client fixture is not registered")
	}
	return value.(*ClientFixture)
}

type SchedulerConfig = dispatch.SchedulerConfig

func NewTestScheduler(client *Client, config SchedulerConfig) (*Scheduler, error) {
	if config.Machine.DisplayName == "" {
		config.Machine.DisplayName = config.Machine.Hostname
	}
	if config.CapacityConfiguration == nil {
		limit := config.Machine.Capacity
		config.CapacityConfiguration = func(context.Context, *runnerauth.CapacityRequest) *runnerauth.CapacityConfig {
			return &runnerauth.CapacityConfig{Revision: policy.Digest([]byte("fixture capacity")), LocalLimit: limit, ClientLimit: limit, RuntimeLimit: limit, ObservedAt: time.Now().UTC()}
		}
	}
	clock := config.Now
	if clock == nil {
		clock = time.Now
	}
	state := &SchedulerFixture{Config: config}
	config.Now = func() time.Time {
		if instant := state.now.Load(); instant != nil {
			return *instant
		}
		return clock()
	}
	constructors := FixtureClient(client).constructors
	config.ExecutionFactory = func(host executioncontract.ExecutionHost, view executioncontract.ExecutionClaim) executioncontract.Execution {
		return Wrap(constructors.New(host, view), view)
	}
	config.CompletionRestorer = func(host executioncontract.ExecutionHost, ctx context.Context, request orchestrator.SchedulingRequest, issue connector.Issue, saved json.RawMessage) (orchestrator.Claimed, error) {
		return checkpoint.RestoreCompletion(func(ctx context.Context, view executioncontract.ExecutionClaim, state checkpoint.State) (executioncontract.Execution, error) {
			actual, err := constructors.Recovered(host, ctx, view, state)
			if err != nil {
				return nil, err
			}
			return Wrap(actual, view), nil
		}, host, ctx, request, issue, saved)
	}
	if config.CapacityConfiguration == nil && client.Enrolled() {
		capacity := max(1, config.Machine.Capacity)
		config.CapacityConfiguration = func(context.Context, *runnerauth.CapacityRequest) *runnerauth.CapacityConfig {
			return &runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: capacity, ClientLimit: capacity, RuntimeLimit: capacity, ObservedAt: config.Now()}
		}
	}
	scheduler, err := dispatch.NewScheduler(client, config)
	if err == nil {
		SchedulerFixtures.Store(scheduler, state)
	}
	return scheduler, err
}

func EmptyProcessSource(context.Context, string) ([]int, error) { return nil, nil }

var clientFixtures sync.Map

func runnerSpriteName(hostname string) string {
	info, err := os.Stat("/.sprite/api.sock")
	if err == nil && info.Mode()&os.ModeSocket != 0 {
		return hostname
	}
	return ""
}

func FixtureRunnerRequest(t testing.TB, client *Client, token, method, path string, input, output any) error {
	t.Helper()
	fixture := FixtureClient(client)
	fixture.mu.RLock()
	config := fixture.Config
	fixture.mu.RUnlock()
	if err := runnerauth.ValidateHubURL(config.URL); err != nil {
		return err
	}
	config.IdentityFile = ""
	config.TokenSource = func() string { return token }
	raw, err := CreateTestClient(t, config, fixture.constructors)
	if err != nil {
		return err
	}
	return raw.Request(t.Context(), method, path, input, output)
}

type ClientFixture struct {
	Requests        *testsupport.Transport
	renewals        *testsupport.Transport
	constructors    Constructors
	mu              sync.RWMutex
	Config          Config
	BaseURL         *url.URL
	Offset          atomic.Int64
	HTTPClient      *http.Client
	leaseHTTPClient *http.Client
}

func (f *ClientFixture) bearerToken(ctx context.Context) (string, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.Config.IdentityFile != "" {
		file, err := runnerauth.Load(f.Config.IdentityFile)
		return "Bearer " + file.Credential, err
	}
	return "Bearer " + f.Config.TokenSource(), nil
}

func FixtureConfigureScheduler(t testing.TB, h *NativeChangeHub, configure func(*SchedulerConfig)) {
	t.Helper()
	value, ok := SchedulerFixtures.Load(h.Scheduler)
	if !ok {
		panic("scheduler fixture is not registered")
	}
	config := value.(*SchedulerFixture).Config
	configure(&config)
	if config.Machine.Capacity != value.(*SchedulerFixture).Config.Machine.Capacity {
		config.CapacityConfiguration = nil
		file, err := runnerauth.Load(FixtureClient(h.Scheduler.Transport()).Config.IdentityFile)
		if err != nil {
			t.Fatal(err)
		}
		fleet, err := NewFleetClient(h.Admin.Transport(), h.Organization, nil)
		if err != nil {
			t.Fatal(err)
		}
		current, err := fleet.Fleet(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range current.Runners {
			if entry.RunnerID != file.Identity.RunnerID {
				continue
			}
			entry.CapacityLimit = config.Machine.Capacity
			if err := fleet.UpdateRunner(t.Context(), entry.RunnerID, runnerauth.RoutingChange{ExpectedRevision: entry.Revision, Routing: entry.Routing}); err != nil {
				t.Fatal(err)
			}
			hostName := entry.HostDisplayName
			if hostName == "" {
				hostName = entry.Hostname
			}
			if err := fleet.UpdateHost(t.Context(), entry.MachineID, runnerauth.HostChange{ExpectedRevision: entry.HostRevision, DisplayName: hostName, Capacity: config.Machine.Capacity}); err != nil {
				t.Fatal(err)
			}
		}
	}
	scheduler, err := NewTestScheduler(h.Scheduler.Transport(), config)
	if err != nil {
		t.Fatal(err)
	}
	h.Scheduler = scheduler
}

func SetSchedulerNow(scheduler *Scheduler, instant time.Time) {
	value, ok := SchedulerFixtures.Load(scheduler)
	if !ok {
		panic("scheduler fixture is not registered")
	}
	if instant.IsZero() {
		value.(*SchedulerFixture).now.Store(nil)
	} else {
		value.(*SchedulerFixture).now.Store(&instant)
	}
}

type ExecutionRoundTrip = testsupport.RoundTrip

func clientTestPolicy() policy.Descriptor {
	return policy.Descriptor{
		SourceRevision: strings.Repeat("a", 40), SourceDigest: policy.Digest([]byte("source")), ConfigDigest: policy.Digest([]byte("config")),
		Gates: policy.Gates{Kind: "command", PlanReview: "human", PlanStopDigest: policy.Digest([]byte("Plan Review")), AutomatedReview: "optional", MergeMethod: "squash"},
	}.WithID()
}
