package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hostmetrics"
	"github.com/digitaldrywood/detent/internal/instancelock"
	isolationpolicy "github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/skills"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

type RunnerState struct {
	problems             []runnerauth.Problem
	settingsRejected     bool
	configurations       map[tracker.ProjectID]runnerauth.ProjectConfiguration
	routingMu            sync.Mutex
	routing              *runnerauth.RoutingSnapshot
	routingChanged       chan struct{}
	localPolicies        map[tracker.ProjectID]string
	heartbeat            MachineHeartbeatReport
	heartbeatPath        string
	hostMetricsSupported bool
	mu                   sync.Mutex
	path                 string
	readOnly             bool
}

func NewRunnerReader(config Config) (*Client, error) {
	client, err := New(config)
	if err != nil {
		return nil, err
	}
	if client.runner == nil {
		return nil, errors.New("runner reader requires enrolled credentials")
	}
	client.runner.readOnly = true
	return client, nil
}

var identityFileLocks sync.Map

// lockIdentityFile holds the runner identity file for one read-modify-write.
// Every Client in a process shares one mutex per identity file, so concurrent
// callers in the same runner wait for each other; the file lock still refuses
// another process.
func lockIdentityFile(path string) (func() error, error) {
	key := path
	if absolute, err := filepath.Abs(path); err == nil {
		key = absolute
	}
	value, _ := identityFileLocks.LoadOrStore(key, &sync.Mutex{})
	mu, ok := value.(*sync.Mutex)
	if !ok {
		return nil, errors.New("runner identity lock registry is corrupt")
	}
	mu.Lock()
	lock, err := instancelock.Acquire(path + ".lock")
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	return func() error {
		defer mu.Unlock()
		return lock.Close()
	}, nil
}

func runnerSpriteName(hostname string) string {
	if info, err := os.Stat("/.sprite/api.sock"); err == nil && info.Mode()&os.ModeSocket != 0 {
		return hostname
	}
	return ""
}

func RunnerOrganizationPath(organization tracker.OrganizationID) (string, error) {
	if !strings.HasPrefix(string(organization), "org_") || strings.ContainsAny(string(organization), "/?#%\\") {
		return "", errors.New("runner organization ID is invalid")
	}
	return "/api/v2/organizations/" + string(organization), nil
}

func (c *Client) runnerRequest(ctx context.Context, token, method, path string, input, output any) error {
	if err := runnerauth.ValidateHubURL(c.baseURL.String()); err != nil {
		return err
	}
	transport := *c.currentHTTPClient()
	transport.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	raw := &Client{baseURL: c.baseURL, tokenSource: func() string { return token }, httpClient: &transport, connectivity: c.connectivity}
	return raw.request(ctx, method, path, input, output)
}

func (c *Client) CreateRunnerEnrollment(ctx context.Context, organization tracker.OrganizationID, request runnerauth.EnrollmentRequest) (runnerauth.Enrollment, error) {
	var result runnerauth.Enrollment
	if c.runner != nil || c.tokenSource == nil {
		return result, errors.New("runner enrollment requires administrator credentials")
	}
	base, err := RunnerOrganizationPath(organization)
	if err != nil {
		return result, err
	}
	err = c.runnerRequest(ctx, c.tokenSource(), http.MethodPost, base+"/runner-enrollments", request, &result)
	return result, err
}

func (c *Client) RevokeRunner(ctx context.Context, organization tracker.OrganizationID, binding runnerauth.Binding) error {
	if c.runner != nil || c.tokenSource == nil {
		return errors.New("runner revocation requires administrator credentials")
	}
	base, err := RunnerOrganizationPath(organization)
	if err != nil {
		return err
	}
	if !binding.Valid() {
		return errors.New("runner identity is invalid")
	}
	return c.runnerRequest(ctx, c.tokenSource(), http.MethodDelete, base+"/runners/"+binding.RunnerID, nil, nil)
}

func (c *Client) runnerToken(ctx context.Context) (token string, resultErr error) {
	file, err := c.runnerCredential(ctx, false)
	return file.Credential, err
}

func (c *Client) runnerCredential(ctx context.Context, refreshIdentity bool) (result runnerauth.File, resultErr error) {
	if c.runner.readOnly {
		return c.readRunnerCredential(ctx)
	}
	if !refreshIdentity {
		file, err := c.loadRunnerCredential()
		if err != nil {
			return result, err
		}
		if file.PendingCredential == "" && time.Now().Add(runnerauth.CredentialTTL/2).Before(file.Identity.ExpiresAt) {
			return file, nil
		}
	}
	c.runner.mu.Lock()
	defer c.runner.mu.Unlock()
	release, err := lockIdentityFile(c.runner.path)
	if err != nil {
		return result, err
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	file, err := c.loadRunnerCredential()
	if err != nil {
		return result, err
	}
	file, err = c.prepareRunnerCredential(ctx, c.runner.path, file, false)
	if err != nil {
		return result, err
	}
	if refreshIdentity {
		identity, err := c.readRunnerIdentity(ctx, file, file.Credential)
		if err != nil {
			return result, err
		}

		file.Identity = identity
		if err := runnerauth.Save(c.runner.path, file); err != nil {
			return result, err
		}
	}
	return file, nil
}

func (c *Client) loadRunnerCredential() (runnerauth.File, error) {
	file, err := runnerauth.Load(c.runner.path)
	if err != nil {
		return runnerauth.File{}, err
	}
	if file.HubURL != strings.TrimRight(c.baseURL.String(), "/") {
		return runnerauth.File{}, errors.New("runner identity belongs to a different Hub")
	}
	return file, nil
}

func (c *Client) readRunnerCredential(ctx context.Context) (runnerauth.File, error) {
	file, err := c.loadRunnerCredential()
	if err != nil {
		return runnerauth.File{}, err
	}
	validated, err := c.validateRunnerReadCredential(ctx, file)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
		return validated, err
	}
	latest, loadErr := c.rotatedRunnerCredential(file)
	if loadErr != nil {
		return runnerauth.File{}, loadErr
	}
	if latest.Credential == file.Credential {
		return runnerauth.File{}, err
	}
	return c.validateRunnerReadCredential(ctx, latest)
}

func (c *Client) rotatedRunnerCredential(file runnerauth.File) (runnerauth.File, error) {
	latest, err := runnerauth.Load(c.runner.path)
	if err != nil {
		return runnerauth.File{}, err
	}
	if latest.Identity.Binding != file.Identity.Binding || latest.Identity.OrganizationID != file.Identity.OrganizationID || latest.HubURL != file.HubURL {
		return runnerauth.File{}, errors.New("runner identity binding cannot be replaced")
	}
	if latest.PendingCredential != "" {
		latest.Credential = latest.PendingCredential
	}
	return latest, nil
}

func (c *Client) validateRunnerReadCredential(ctx context.Context, file runnerauth.File) (runnerauth.File, error) {
	identity, err := c.readRunnerIdentity(ctx, file, file.Credential)
	if err != nil {
		return runnerauth.File{}, err
	}
	if !time.Now().Before(identity.ExpiresAt) {
		return runnerauth.File{}, errors.New("runner credential has expired")
	}
	file.Identity = identity
	return file, nil
}

func (c *Client) runnerRead(ctx context.Context, request func(string) error) error {
	file, err := c.readRunnerCredential(ctx)
	if err != nil {
		return err
	}
	err = request(file.Credential)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
		return err
	}
	latest, loadErr := c.rotatedRunnerCredential(file)
	if loadErr != nil {
		return loadErr
	}
	if latest.Credential == file.Credential {
		return err
	}
	latest, loadErr = c.validateRunnerReadCredential(ctx, latest)
	if loadErr != nil {
		return loadErr
	}
	return request(latest.Credential)
}

func (c *Client) readRunnerIdentity(ctx context.Context, file runnerauth.File, token string) (runnerauth.Identity, error) {
	base, err := RunnerOrganizationPath(file.Identity.OrganizationID)
	if err != nil {
		return runnerauth.Identity{}, err
	}
	var identity runnerauth.Identity
	if err := c.runnerRequest(ctx, token, http.MethodGet, base+"/runners/"+file.Identity.RunnerID, nil, &identity); err != nil {
		return runnerauth.Identity{}, err
	}
	return identity, validateRunnerResponse(file, identity)
}

func (c *Client) prepareRunnerCredential(ctx context.Context, path string, file runnerauth.File, forceRenew bool) (runnerauth.File, error) {
	base, err := RunnerOrganizationPath(file.Identity.OrganizationID)
	if err != nil {
		return file, err
	}
	base += "/runners/" + file.Identity.RunnerID
	var identity runnerauth.Identity
	if file.PendingCredential != "" {
		err := c.runnerRequest(ctx, file.PendingCredential, http.MethodGet, base, nil, &identity)
		if err != nil {
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
				return file, err
			}
			if err := c.runnerRequest(ctx, file.Credential, http.MethodPost, base+"/rotate", runnerauth.Rotation{Credential: file.PendingCredential}, &identity); err != nil {
				return file, err
			}
		}
		if err := validateRunnerResponse(file, identity); err != nil {
			return file, err
		}
		file.Credential, file.PendingCredential, file.Identity = file.PendingCredential, "", identity
		if err := runnerauth.Save(path, file); err != nil {
			return file, err
		}
	}
	if forceRenew || !time.Now().Add(runnerauth.CredentialTTL/2).Before(file.Identity.ExpiresAt) {
		if err := c.runnerRequest(ctx, file.Credential, http.MethodPost, base+"/renew", struct{}{}, &identity); err != nil {
			return file, err
		}
		if err := validateRunnerResponse(file, identity); err != nil {
			return file, err
		}
		file.Identity = identity
		if err := runnerauth.Save(path, file); err != nil {
			return file, err
		}
	}
	return file, nil
}

func validateRunnerResponse(file runnerauth.File, identity runnerauth.Identity) error {
	if identity.Binding != file.Identity.Binding || identity.OrganizationID != file.Identity.OrganizationID || identity.ExpiresAt.IsZero() || !runnerauth.ValidOperations(identity.Operations) {
		return errors.New("hub returned an unexpected runner identity")
	}
	return nil
}

func EnrollRunner(ctx context.Context, path string, organization tracker.OrganizationID, enrollment string, machine Machine) (identity runnerauth.Identity, resultErr error) {
	release, err := lockIdentityFile(path)
	if err != nil {
		return identity, err
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	file, err := runnerauth.Load(path)
	if err != nil {
		return identity, err
	}
	if file.Identity.OrganizationID != "" && file.Identity.OrganizationID != organization {
		return identity, errors.New("runner belongs to a different organization")
	}
	file.Identity.OrganizationID = organization
	base, err := RunnerOrganizationPath(organization)
	if err != nil {
		return identity, err
	}
	client, err := New(Config{URL: file.HubURL, TokenSource: func() string { return file.Credential }, HTTPClient: &http.Client{Timeout: 30 * time.Second}})
	if err != nil {
		return identity, err
	}
	if err := runnerauth.Save(path, file); err != nil {
		return identity, err
	}
	err = client.runnerRequest(ctx, file.Credential, http.MethodGet, base+"/runners/"+file.Identity.RunnerID, nil, &identity)
	if err != nil {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
			return identity, err
		}
		request := runnerauth.Redemption{IsolationTier: machine.IsolationTier, BackendIsolation: machine.BackendIsolation, Binding: file.Identity.Binding, Credential: file.Credential, Hostname: machine.Hostname, DisplayName: machine.DisplayName, Capacity: machine.Capacity, Version: machine.Version, OS: runtime.GOOS, Architecture: runtime.GOARCH}
		request.SpriteName = runnerSpriteName(machine.Hostname)
		if err := client.runnerRequest(ctx, enrollment, http.MethodPost, base+"/runner-enrollments/redeem", request, &identity); err != nil {
			return identity, err
		}
	}
	if err := validateRunnerResponse(file, identity); err != nil {
		return identity, err
	}
	file.Identity = identity
	return identity, runnerauth.Save(path, file)
}

func (c *Client) RunnerIdentity(ctx context.Context) (runnerauth.Identity, error) {
	if c.runner == nil {
		return runnerauth.Identity{}, errors.New("runner identity requires enrolled credentials")
	}
	file, err := c.runnerCredential(ctx, true)
	return file.Identity, err
}

func (c *Client) UpdateRunnerSigningKey(ctx context.Context, ownership runnerauth.SigningKeyOwnership) (runnerauth.Identity, error) {
	if c.runner == nil {
		return runnerauth.Identity{}, errors.New("runner signing key update requires enrolled credentials")
	}
	file, err := c.runnerCredential(ctx, false)
	if err != nil {
		return runnerauth.Identity{}, err
	}
	base, err := RunnerOrganizationPath(file.Identity.OrganizationID)
	if err != nil {
		return runnerauth.Identity{}, err
	}
	var identity runnerauth.Identity
	if err := c.runnerRequest(ctx, file.Credential, http.MethodPut, base+"/runners/"+file.Identity.RunnerID+"/signing-key", ownership, &identity); err != nil {
		return runnerauth.Identity{}, err
	}
	if err := validateRunnerResponse(file, identity); err != nil {
		return runnerauth.Identity{}, err
	}
	return identity, nil
}

func RefreshRunner(ctx context.Context, path string, rotate bool) (identity runnerauth.Identity, resultErr error) {
	release, err := lockIdentityFile(path)
	if err != nil {
		return identity, err
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	file, err := runnerauth.Load(path)
	if err != nil {
		return identity, err
	}
	client, err := New(Config{URL: file.HubURL, TokenSource: func() string { return file.Credential }, HTTPClient: &http.Client{Timeout: 30 * time.Second}})
	if err != nil {
		return identity, err
	}
	if rotate && file.PendingCredential == "" {
		file.PendingCredential, err = apikey.GenerateToken()
		if err != nil {
			return identity, err
		}
		if err := runnerauth.Save(path, file); err != nil {
			return identity, err
		}
	}
	file, err = client.prepareRunnerCredential(ctx, path, file, !rotate)
	return file.Identity, err
}

func (c *NativeClient) HeartbeatMachine(ctx context.Context, machine Machine) error {
	if machine.Skills != nil {
		supported, err := c.HubFeature(ctx, tracker.NativeRunnerSkillsCapability)
		if err != nil {
			return err
		}
		if !supported {
			machine.Skills = nil
		}
	}
	if c.client.runner == nil {
		machine.HostMetrics = nil
	} else {
		supported, err := c.HubFeature(ctx, tracker.NativeHostMetricsCapability)
		if err != nil {
			return err
		}
		if !supported {
			machine.HostMetrics = nil
		}
	}
	if machine.ProjectConfiguration != nil {
		supported, err := c.HubFeature(ctx, tracker.NativeHubProjectConfigurationCapability)
		if err != nil {
			return err
		}
		if !supported {
			machine.ProjectConfiguration = nil
		}
	}
	if machine.ProjectConfiguration != nil && machine.ProjectConfiguration.Diagnostics != nil {
		supported, err := c.HubFeature(ctx, tracker.NativeProjectDiagnosticsCapability)
		if err != nil {
			return err
		}
		if !supported {
			machine.ProjectConfiguration.Diagnostics = nil
		}
	}
	if machine.Update != nil {
		supported, err := c.HubFeature(ctx, tracker.NativeRunnerUpdateCapability)
		if err != nil {
			return err
		}
		if !supported {
			machine.Update = nil
		}
	}
	// Optional observations must never exceed the Hub's advertised schema.
	// Omission leaves diagnostic authority absent; it does not attest success.
	if machine.CapacityConfig != nil {
		supported, err := c.HubFeature(ctx, tracker.NativeRunnerCapacityCapability)
		if err != nil {
			return err
		}
		if !supported {
			machine.CapacityConfig = nil
		}
	}
	if machine.LocalChecks != nil {
		supported, err := c.HubFeature(ctx, tracker.NativeLocalChecksCapability)
		if err != nil {
			return err
		}
		if !supported {
			machine.LocalChecks = nil
		}
	}
	if machine.LocalChecks != nil && machine.LocalChecks.CommitSigning != "" {
		supported, err := c.HubFeature(ctx, tracker.NativeRunnerCommitPolicyCapability)
		if err != nil {
			return err
		}
		if !supported {
			checks := *machine.LocalChecks
			checks.CommitName, checks.CommitEmail, checks.CommitSigning = "", "", ""
			machine.LocalChecks = &checks
		}
	}
	if machine.LocalChecks != nil && (machine.LocalChecks.CheckoutMessage != "" || machine.LocalChecks.CheckoutFix != "") {
		supported, err := c.HubFeature(ctx, tracker.NativeProjectCheckoutCapability)
		if err != nil {
			return err
		}
		if !supported {
			checks := *machine.LocalChecks
			checks.CheckoutMessage, checks.CheckoutFix = "", ""
			machine.LocalChecks = &checks
		}
	}
	if machine.LocalChecks != nil && machine.LocalChecks.RunnerSetupDeclared != nil {
		supported, err := c.HubFeature(ctx, tracker.NativeRunnerSetupDeclarationCapability)
		if err != nil {
			return err
		}
		if !supported {
			checks := *machine.LocalChecks
			checks.RunnerSetupDeclared = nil
			machine.LocalChecks = &checks
		}
	}
	if machine.LocalChecks != nil && machine.LocalChecks.Setup != "" {
		supported, err := c.HubFeature(ctx, tracker.NativeRunnerSetupCapability)
		if err != nil {
			return err
		}
		if !supported {
			checks := *machine.LocalChecks
			checks.Setup = ""
			machine.LocalChecks = &checks
		}
	}
	if machine.Admission != nil {
		supported, err := c.HubFeature(ctx, tracker.NativeAdmissionObservationCapability)
		if err != nil {
			return err
		}
		if !supported || machine.Admission.Context.Validate() != nil {
			machine.Admission = nil
		} else if raw, err := json.Marshal(machine.Admission); err != nil || len(raw) > 8192-64 {
			machine.Admission = nil
		}
	}
	capacity := machine.Capacity
	if c.client.runner != nil {
		availability, err := c.client.runner.availability()
		if err != nil {
			machine.Capacity = 0
		} else {
			machine.Capacity, err = availability.Capacity(time.Now(), capacity)
			if err != nil {
				return err
			}
		}
	}
	return c.heartbeatMachine(ctx, machine, capacity, true)
}

func (c *NativeClient) heartbeatMachine(ctx context.Context, machine Machine, capacity int, refresh bool) error {
	var changeCursor *string
	if c.client.runner != nil {
		supported, err := c.HubFeature(ctx, tracker.NativeHeartbeatChangesCapability)
		if err != nil {
			return err
		}
		if supported {
			cursor := c.changeCursor()
			changeCursor = &cursor
		}
	}
	problems := machine.Problems
	var rejected bool
	if c.client.runner != nil {
		problems, rejected = c.client.runner.heartbeatProblems(ctx, machine)
	}
	request := HeartbeatPayload(machine, problems, rejected)
	request.ChangeCursor = changeCursor
	if summary := c.client.ConnectivitySummary(); summary != nil && !summary.Empty() {
		request.Connectivity = summary
	}
	if c.client.runner == nil {
		return c.client.request(ctx, http.MethodPost, c.base()+"/machines/"+url.PathEscape(string(machine.ID))+"/heartbeat", request, nil)
	}
	var snapshot runnerauth.RoutingSnapshot
	if err := c.client.request(ctx, http.MethodPost, c.base()+"/machines/"+url.PathEscape(string(machine.ID))+"/heartbeat", request, &snapshot); err != nil {
		c.client.capabilitiesMu.Lock()
		c.client.capabilitiesDigest, c.client.capabilitiesAt = "", time.Time{}
		c.client.capabilitiesMu.Unlock()
		return err
	}
	metricsSupported := c.hostMetricsSupported()
	c.client.runner.RememberHeartbeat(c.base()+"/machines/"+url.PathEscape(string(machine.ID))+"/heartbeat", request, metricsSupported)

	snapshot.Routing = snapshot.Routing.Normalized()
	identity, err := runnerauth.Load(c.client.runner.path)
	if err != nil {
		return err
	}
	if snapshot.RunnerID != identity.Identity.RunnerID || snapshot.Revision < 1 {
		return errors.Join(ErrUnavailable, errors.New("hub returned an unexpected runner routing identity"))
	}
	if err := snapshot.Routing.Validate(); err != nil {
		c.client.runner.RejectSettings(true)
		return errors.Join(ErrUnavailable, err)
	}
	if machine.HostMetricsAcknowledged != nil && len(machine.HostMetrics) > 0 {
		*machine.HostMetricsAcknowledged = snapshot.HostMetricsAcknowledged
	}
	c.ApplyHeartbeatChanges(snapshot.Changes)
	c.client.runner.ApplyRouting(snapshot)
	if err := c.client.observeRunnerRouting(ctx, snapshot.Routing.State); err != nil {
		return err
	}
	if err := runnerauth.SaveRoutingCache(c.client.runner.path, snapshot); err != nil {
		slog.Default().Warn("runner routing cache not updated", "error", err)
	}
	reported, err := snapshot.Routing.Availability.Capacity(time.Now(), capacity)
	if err != nil {
		return err
	}
	if refresh && reported != machine.Capacity {
		machine.Capacity = reported
		machine.HostMetrics = nil
		return c.heartbeatMachine(ctx, machine, capacity, false)
	}

	var commandErr error
	if snapshot.GitHubIntake != nil && c.githubBatch != nil {
		commandErr = c.githubBatch(ctx, *snapshot.GitHubIntake)
	}
	if snapshot.RepositoryListRequest != "" {
		commandErr = errors.Join(commandErr, c.reportRepositoryList(ctx, snapshot.RepositoryListRequest))
	}
	return commandErr
}

func (r *RunnerState) ApplyRouting(snapshot runnerauth.RoutingSnapshot) {
	snapshot.ProviderCapacityDeclarations = slices.Clone(snapshot.ProviderCapacityDeclarations)
	snapshot.Routing.Availability.Windows = slices.Clone(snapshot.Routing.Availability.Windows)
	snapshot.Routing.Availability.WindowSlots = maps.Clone(snapshot.Routing.Availability.WindowSlots)
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	previous := r.routing
	changes := snapshot.Changes
	modeChanged := previous != nil && (previous.Changes == nil) != (changes == nil)
	if modeChanged || changes != nil && (changes.Reset || len(changes.Items) > 0 || changes.Claimable || previous == nil || previous.Changes == nil || changes.Claimable != previous.Changes.Claimable) {
		r.notifyClaimChange()
	}
	if snapshot.ClaimState != nil {
		state := *snapshot.ClaimState
		state.Slots = slices.Clone(state.Slots)
		slices.SortFunc(state.Slots, func(a, b runnerauth.ClaimSlot) int { return strings.Compare(string(a.ID), string(b.ID)) })
		state.PolicyIDs = maps.Clone(state.PolicyIDs)
		snapshot.ClaimState = &state
	}
	if previous != nil && previous.ClaimState != nil && snapshot.ClaimState != nil {
		policies := maps.Clone(previous.ClaimState.PolicyIDs)
		if policies == nil {
			policies = make(map[tracker.ProjectID]string)
		}
		maps.Copy(policies, snapshot.ClaimState.PolicyIDs)
		snapshot.ClaimState.PolicyIDs = policies
	}
	if previous != nil && (previous.Routing.State != snapshot.Routing.State || !reflect.DeepEqual(previous.ClaimState, snapshot.ClaimState) || previous.Routing.Availability.Timezone != snapshot.Routing.Availability.Timezone || previous.Routing.Availability.HardDeadline != snapshot.Routing.Availability.HardDeadline || !slices.Equal(previous.Routing.Availability.Windows, snapshot.Routing.Availability.Windows) || !maps.Equal(previous.Routing.Availability.WindowSlots, snapshot.Routing.Availability.WindowSlots)) {
		r.notifyClaimChange()
	}
	if snapshot.ProjectConfiguration != nil {
		if r.configurations == nil {
			r.configurations = make(map[tracker.ProjectID]runnerauth.ProjectConfiguration)
		}
		r.configurations[tracker.ProjectID(snapshot.ProjectConfiguration.ProjectID)] = *snapshot.ProjectConfiguration
	}
	r.routing = &snapshot
	r.settingsRejected = false
}

func (r *RunnerState) IsolationTier() string {
	if r == nil {
		return ""
	}
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	if r.routing != nil {
		return r.routing.Routing.IsolationTier
	}
	if snapshot, err := runnerauth.LoadRoutingCache(r.path); err == nil {
		return snapshot.Routing.IsolationTier
	}
	return ""
}

func (r *RunnerState) availability() (runnerauth.Availability, error) {
	availability, _, err := r.availabilityState()
	return availability, err
}

func (r *RunnerState) availabilityState() (runnerauth.Availability, <-chan struct{}, error) {
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	if r.routing == nil {
		snapshot, err := runnerauth.LoadRoutingCache(r.path)
		if err != nil {
			return runnerauth.Availability{}, nil, errors.Join(ErrUnavailable, err)
		}
		r.routing = &snapshot
	}
	if r.routingChanged == nil {
		r.routingChanged = make(chan struct{})
	}
	return r.routing.Routing.Availability, r.routingChanged, nil
}

func (r *RunnerState) capacityRequest() *runnerauth.CapacityRequest {
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	if r.routing == nil || r.routing.Routing.CapacityRequest == nil || r.routing.Routing.CapacityRequest.Capacity != r.routing.Routing.CapacityLimit {
		return nil
	}
	copy := *r.routing.Routing.CapacityRequest
	return &copy
}

func (r *RunnerState) updateRequest() *runnerauth.UpdateRequest {
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	if r.routing == nil || r.routing.Routing.UpdateRequest == nil {
		return nil
	}
	copy := *r.routing.Routing.UpdateRequest
	return &copy
}

func (r *RunnerState) projectConfigurationRequest() *runnerauth.ProjectConfigurationRequest {
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	if r.routing == nil || r.routing.ProjectConfigurationRequest == nil {
		return nil
	}
	copy := *r.routing.ProjectConfigurationRequest
	return &copy
}

func (r *RunnerState) notifyClaimChange() {
	if r.routingChanged != nil {
		close(r.routingChanged)
	}
	r.routingChanged = make(chan struct{})
}

func (r *RunnerState) setLocalPolicy(project tracker.ProjectID, id string) {
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	if r.localPolicies == nil {
		r.localPolicies = make(map[tracker.ProjectID]string)
	}
	if r.localPolicies[project] != id {
		r.localPolicies[project] = id
		r.notifyClaimChange()
	}
}

func (r *RunnerState) claimSlot(lease tracker.NativeLease, acquired bool) {
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	if r.routing == nil || r.routing.ClaimState == nil {
		return
	}
	state := *r.routing.ClaimState
	slots := slices.Clone(state.Slots)
	index := slices.IndexFunc(slots, func(slot runnerauth.ClaimSlot) bool { return slot.ID == lease.ID })
	if acquired && index < 0 {
		state.Slots = append(slots, runnerauth.ClaimSlot{ID: lease.ID, RunnerID: r.routing.RunnerID})
		slices.SortFunc(state.Slots, func(a, b runnerauth.ClaimSlot) int { return strings.Compare(string(a.ID), string(b.ID)) })
		r.routing.ClaimState = &state
		r.notifyClaimChange()
	} else if !acquired && index >= 0 {
		state.Slots = slices.Delete(slots, index, index+1)
		r.routing.ClaimState = &state
		r.notifyClaimChange()
	}
}

func (r *RunnerState) setApprovedPolicy(project tracker.ProjectID, id string) {
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	if r.routing == nil || r.routing.ClaimState == nil {
		return
	}
	state := *r.routing.ClaimState
	if current, ok := state.PolicyIDs[project]; ok && current == id {
		return
	}
	state.PolicyIDs = maps.Clone(state.PolicyIDs)
	if state.PolicyIDs == nil {
		state.PolicyIDs = make(map[tracker.ProjectID]string)
	}
	state.PolicyIDs[project] = id
	r.routing.ClaimState = &state
	r.notifyClaimChange()
}

type MachineHeartbeatReport struct {
	HostMetrics          []hostmetrics.Summary               `json:"host_metrics,omitempty"`
	Admission            *tracker.NativeAdmissionObservation `json:"admission,omitempty"`
	SpriteName           string                              `json:"sprite_name,omitempty"`
	Update               *runnerauth.UpdateObservation       `json:"update,omitempty"`
	CapacityConfig       *runnerauth.CapacityConfig          `json:"capacity_configuration,omitempty"`
	ProjectConfiguration *runnerauth.ProjectConfiguration    `json:"project_configuration,omitempty"`
	LocalChecks          *runnerauth.LocalChecks             `json:"local_checks,omitempty"`
	Problems             []runnerauth.Problem                `json:"problems"`
	ProtocolMajor        int                                 `json:"protocol_major,omitempty"`
	SettingsRejected     bool                                `json:"settings_rejected,omitempty"`
	BackendIsolation     isolationpolicy.Report              `json:"backend_isolation"`
	ProviderReports      []providercapacity.Report           `json:"provider_reports"`
	DisplayName          string                              `json:"display_name"`
	Capacity             int                                 `json:"capacity"`
	Version              string                              `json:"version"`
	OS                   string                              `json:"os"`
	Architecture         string                              `json:"architecture"`
	AntigravityHome      *string                             `json:"antigravity_home,omitempty"`
	// The workspace claim gate matches these against a workspace's
	// requires set and checks the heartbeat that carried them is fresh.
	WorkspaceCapabilities *workspacesession.Capabilities  `json:"workspace_capabilities,omitempty"`
	WorkspaceIsolation    string                          `json:"workspace_isolation,omitempty"`
	Skills                *[]skills.ProviderSkill         `json:"skills,omitempty"`
	CheckoutRepository    *string                         `json:"checkout_repository,omitempty"`
	ChangeCursor          *string                         `json:"change_cursor,omitempty"`
	SigningKey            *runnerauth.SigningKeyOwnership `json:"signing_key,omitempty"`
	Connectivity          *runnerauth.ConnectivitySummary `json:"connectivity,omitempty"`
}

func HeartbeatPayload(machine Machine, problems []runnerauth.Problem, rejected bool) MachineHeartbeatReport {
	capabilities, isolation := machine.workspaceReport()
	return MachineHeartbeatReport{
		HostMetrics:           machine.HostMetrics,
		Admission:             machine.Admission,
		SpriteName:            runnerSpriteName(machine.Hostname),
		Update:                machine.Update,
		CapacityConfig:        machine.CapacityConfig,
		ProjectConfiguration:  machine.ProjectConfiguration,
		LocalChecks:           machine.LocalChecks,
		Problems:              problems,
		ProtocolMajor:         2,
		SettingsRejected:      rejected,
		BackendIsolation:      machine.BackendIsolation,
		ProviderReports:       machine.ProviderReports,
		DisplayName:           machine.DisplayName,
		Capacity:              machine.Capacity,
		Version:               machine.Version,
		OS:                    runtime.GOOS,
		Architecture:          runtime.GOARCH,
		AntigravityHome:       machine.antigravityHome(),
		WorkspaceCapabilities: capabilities,
		WorkspaceIsolation:    isolation,
		Skills:                machine.Skills,
		CheckoutRepository:    machine.CheckoutRepository,
		SigningKey:            machine.SigningKey,
	}
}

func (c *NativeClient) hostMetricsSupported() bool {
	c.client.capabilitiesMu.Lock()
	defer c.client.capabilitiesMu.Unlock()
	return slices.Contains(c.client.capabilities.Features, tracker.NativeHostMetricsCapability)
}

func (c *Client) CurrentProjectConfiguration(project tracker.ProjectID) *runnerauth.ProjectConfiguration {
	c.runner.routingMu.Lock()
	defer c.runner.routingMu.Unlock()
	view, ok := c.runner.configurations[project]
	if !ok {
		return nil
	}
	raw, err := json.Marshal(view)
	if err != nil {
		return nil
	}
	var result runnerauth.ProjectConfiguration
	if json.Unmarshal(raw, &result) != nil {
		return nil
	}
	return &result
}

func (c *Client) ReportRunnerLifecycle(ctx context.Context, report runnerauth.LifecycleCommand) error {
	file, err := runnerauth.Load(c.IdentityFile())
	if err != nil {
		return err
	}
	base, err := RunnerOrganizationPath(file.Identity.OrganizationID)
	if err != nil {
		return err
	}
	return c.Request(ctx, http.MethodPost, base+"/runners/"+url.PathEscape(file.Identity.RunnerID)+"/lifecycle", report, nil)
}

func (c *Client) SetRunnerRoutingObserver(observe func(context.Context, string) error) {
	c.runnerRoutingMu.Lock()
	defer c.runnerRoutingMu.Unlock()
	c.runnerRoutingObserver = observe
}

func (c *Client) observeRunnerRouting(ctx context.Context, state string) error {
	c.runnerRoutingMu.RLock()
	observe := c.runnerRoutingObserver
	c.runnerRoutingMu.RUnlock()
	if observe == nil {
		return nil
	}
	return observe(ctx, state)
}
