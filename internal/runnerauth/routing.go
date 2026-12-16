package runnerauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/digitaldrywood/detent/internal/activehours"
	"github.com/digitaldrywood/detent/internal/hostmetrics"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const HeartbeatTimeout = 2 * time.Minute

const MaxDisplayNameBytes = 200

const InvalidDisplayName = "Runner display name must contain 1 to 200 bytes without control characters"

func NormalizeDisplayName(raw string) (string, bool) {
	return NormalizeDisplayNameForHost(raw, "")
}

func NormalizeDisplayNameForHost(raw, hostname string) (string, bool) {
	if !validDisplayNameCharacters(raw) {
		return "", false
	}
	name := strings.TrimSpace(raw)
	if name == "" {
		if !validDisplayNameCharacters(hostname) {
			return "", false
		}
		name = strings.TrimSpace(hostname)
	}
	return name, name != "" && len(name) <= MaxDisplayNameBytes
}

func validDisplayNameCharacters(name string) bool {
	return utf8.ValidString(name) && !strings.ContainsFunc(name, unicode.IsControl)
}

const MaxHostServicesEncodedBytes = 16 << 10

type Routing struct {
	ProjectRankOverrides        map[tracker.ProjectID]int    `json:"-"`
	Scope                       string                       `json:"scope,omitempty"`
	ProjectConfigurationCommand *ProjectConfigurationCommand `json:"-"`
	UpdateRequest               *UpdateRequest               `json:"update_request,omitempty"`
	CapacityRequest             *CapacityRequest             `json:"capacity_request,omitempty"`
	DisplayName                 string                       `json:"display_name"`
	MachineUse                  string                       `json:"machine_use,omitempty"`
	Tags                        []string                     `json:"tags"`
	State                       string                       `json:"state"`
	CapacityLimit               int                          `json:"capacity_limit"`
	ProjectCapacityLimits       map[tracker.ProjectID]int    `json:"project_capacity_limits"`
	ProjectRanks                map[tracker.ProjectID]int    `json:"project_ranks,omitempty"`
	ProjectIDs                  []tracker.ProjectID          `json:"project_ids"`
	IsolationTier               string                       `json:"isolation_tier"`
	HostServices                []string                     `json:"host_services"`
	Availability                Availability                 `json:"availability"`
}

type Availability struct {
	Timezone     string         `json:"timezone"`
	Windows      []string       `json:"windows"`
	WindowSlots  map[string]int `json:"window_slots,omitempty"`
	HardDeadline string         `json:"hard_deadline"`
}

type ClaimSlot struct {
	ID       tracker.LeaseID `json:"lease_id"`
	RunnerID string          `json:"runner_id"`
}

type ReleasedExecution struct {
	ProjectID  tracker.ProjectID        `json:"project_id"`
	WorkItemID tracker.NativeWorkItemID `json:"work_item_id"`
	AttemptID  string                   `json:"attempt_id"`
}

type AttemptLeaseState string

const (
	AttemptLeaseLive     AttemptLeaseState = "live"
	AttemptLeaseExpired  AttemptLeaseState = "expired"
	AttemptLeaseReplaced AttemptLeaseState = "replaced"
	AttemptLeaseFinished AttemptLeaseState = "finished"
)

type AttemptWorker struct {
	ProjectID    tracker.ProjectID           `json:"project_id"`
	WorkItemID   tracker.NativeWorkItemID    `json:"work_item_id"`
	AttemptID    string                      `json:"attempt_id"`
	LeaseID      tracker.LeaseID             `json:"lease_id"`
	FencingToken tracker.FencingToken        `json:"fencing_token,string"`
	MachineID    tracker.MachineID           `json:"machine_id"`
	LeaseState   AttemptLeaseState           `json:"lease_state"`
	ExpiresAt    time.Time                   `json:"expires_at"`
	Worker       tracker.NativeAttemptWorker `json:"worker"`
}

const AttemptWorkerPageSize = 100

type AttemptTermination struct {
	WorkItemID   tracker.NativeWorkItemID `json:"work_item_id"`
	AttemptID    string                   `json:"attempt_id"`
	LeaseID      tracker.LeaseID          `json:"lease_id"`
	FencingToken tracker.FencingToken     `json:"fencing_token,string"`
}

type AttemptWorkerPage struct {
	PendingTerminations []AttemptTermination `json:"pending_terminations,omitempty"`
	ProjectID           tracker.ProjectID    `json:"project_id"`
	Workers             []AttemptWorker      `json:"workers"`
	Next                string               `json:"next"`
}

type ClaimState struct {
	ReleasedExecutions []ReleasedExecution          `json:"released_executions,omitempty"`
	HostCapacity       int                          `json:"host_capacity"`
	RunnerCapacity     int                          `json:"runner_capacity"`
	Slots              []ClaimSlot                  `json:"slots"`
	PolicyIDs          map[tracker.ProjectID]string `json:"policy_ids"`
}

type AttemptWorkerInventory struct {
	RunnerID string             `json:"runner_id"`
	Page     *AttemptWorkerPage `json:"attempt_workers"`
}

type RoutingSnapshot struct {
	ProviderCapacityDeclarations []providercapacity.Declaration `json:"provider_capacity_declarations,omitempty"`
	ProjectConfiguration         *ProjectConfiguration          `json:"project_configuration,omitempty"`
	RepositoryListRequest        string                         `json:"repository_list_request,omitempty"`
	HostMetricsAcknowledged      []hostmetrics.Acknowledgment   `json:"host_metrics_acknowledged,omitempty"`
	Changes                      *HeartbeatChanges              `json:"changes,omitempty"`
	TargetRunnerVersion          string                         `json:"target_runner_version,omitempty"`
	ClaimState                   *ClaimState                    `json:"claim_state,omitempty"`
	ProjectConfigurationRequest  *ProjectConfigurationRequest   `json:"project_configuration_request,omitempty"`
	GitHubIntake                 *tracker.GitHubBatchTask       `json:"github_intake,omitempty"`
	RunnerID                     string                         `json:"runner_id"`
	Revision                     int64                          `json:"revision"`
	Routing                      Routing                        `json:"routing"`
}

type HeartbeatChanges struct {
	Cursor             string          `json:"cursor"`
	Reset              bool            `json:"reset"`
	Items              []HeartbeatItem `json:"items"`
	PolicyID           string          `json:"policy_id"`
	CapabilitiesDigest string          `json:"capabilities_digest"`
	Claimable          bool            `json:"claimable"`
}

type HeartbeatItem struct {
	ID             tracker.NativeWorkItemID `json:"work_item_id"`
	Revision       tracker.Revision         `json:"revision,string"`
	LastActivityAt time.Time                `json:"last_activity_at"`
}

type RoutingChange struct {
	Routing
	ExpectedRevision int64 `json:"expected_revision"`
}

type RunnerNameChange struct {
	ExpectedRevision int64  `json:"expected_revision"`
	DisplayName      string `json:"display_name"`
}

type HostChange struct {
	ExpectedRevision int64  `json:"expected_revision"`
	DisplayName      string `json:"display_name"`
	Capacity         int    `json:"capacity"`
}

type Runner struct {
	UpdateTargetVersion string                    `json:"-"`
	UpdateTargetHeld    bool                      `json:"-"`
	Lifecycle           *Lifecycle                `json:"lifecycle,omitempty"`
	BackendIsolation    map[string][]string       `json:"backend_isolation,omitempty"`
	Update              *UpdateObservation        `json:"update,omitempty"`
	CapacityConfig      *CapacityConfig           `json:"capacity_configuration,omitempty"`
	ProjectUsed         map[tracker.ProjectID]int `json:"project_used,omitempty"`
	Problems            []Problem                 `json:"problems"`
	Connectivity        *ConnectivitySummary      `json:"connectivity,omitempty"`
	ProviderCapacity    []providercapacity.View   `json:"provider_capacity,omitempty"`
	Binding
	Routing
	OrganizationID   tracker.OrganizationID `json:"organization_id"`
	Revision         int64                  `json:"revision"`
	Hostname         string                 `json:"hostname"`
	HostDisplayName  string                 `json:"host_display_name"`
	HostRevision     int64                  `json:"host_revision"`
	HostCapacity     int                    `json:"host_capacity"`
	HostUsed         int                    `json:"host_used"`
	ReportedCapacity int                    `json:"reported_capacity"`
	Used             int                    `json:"used"`
	OS               string                 `json:"os"`
	Architecture     string                 `json:"architecture"`
	AntigravityHome  string                 `json:"antigravity_home,omitempty"`
	Health           string                 `json:"health"`
	ConnectionHealth string                 `json:"connection_health"`
	LastHeartbeatAt  time.Time              `json:"last_heartbeat_at"`
	CheckOnly        bool                   `json:"check_only,omitempty"`
	Operations       []string               `json:"operations"`
	Leases           []RunnerLease          `json:"leases"`
}

type RunnerLease struct {
	ProviderReservation *providercapacity.Reservation `json:"provider_reservation,omitempty"`
	ID                  tracker.LeaseID               `json:"lease_id"`
	FencingToken        tracker.FencingToken          `json:"fencing_token,string"`
	WorkItemID          tracker.NativeWorkItemID      `json:"work_item_id"`
	Title               string                        `json:"title"`
	ProjectID           tracker.ProjectID             `json:"project_id"`
	Policy              policy.Descriptor             `json:"policy"`
	ExpiresAt           time.Time                     `json:"expires_at"`
	Exclusions          []Exclusion                   `json:"exclusions"`
}

type LeaseValidation struct {
	Runner
	Lease tracker.NativeLease `json:"lease"`
}

type Exclusion struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type Eligibility struct {
	RepositoryList    *RepositoryList `json:"repository_list,omitempty"`
	OtherProjectCount int             `json:"other_project_count,omitempty"`
	LocalChecks       *LocalChecks    `json:"local_checks,omitempty"`
	Runner            Runner          `json:"runner"`
	Exclusions        []Exclusion     `json:"exclusions"`
}

type Fleet struct {
	Runners  []Runner                     `json:"runners"`
	Editable bool                         `json:"editable"`
	Projects map[string]tracker.ProjectID `json:"projects"`
}

type ProjectEligibility struct {
	Project    string            `json:"project"`
	Policy     policy.Descriptor `json:"policy"`
	Runners    []Eligibility     `json:"runners"`
	Exclusions []Exclusion       `json:"exclusions"`
}

func HasCheckWorkerTag(tags []string) bool {
	for _, tag := range tags {
		switch strings.ToLower(strings.TrimSpace(tag)) {
		case "remote_check", "remote-check", "check_worker", "check-worker":
			return true
		}
	}
	return false
}

func (r Routing) IsCheckWorker() bool {
	return HasCheckWorkerTag(r.Tags)
}

func (r Runner) IsCheckWorker() bool {
	return r.CheckOnly || r.Routing.IsCheckWorker()
}

func (r Routing) Normalized() Routing {
	if r.Scope == "" {
		r.Scope = "projects"
	}
	r.Tags = (policy.Requirements{RequiredTags: r.Tags}).Normalized().RequiredTags
	if r.Tags == nil {
		r.Tags = []string{}
	}
	r.ProjectCapacityLimits = maps.Clone(r.ProjectCapacityLimits)
	r.ProjectIDs = slices.Clone(r.ProjectIDs)
	if r.ProjectIDs == nil {
		r.ProjectIDs = []tracker.ProjectID{}
	}
	slices.Sort(r.ProjectIDs)
	if r.IsolationTier == "" {
		r.IsolationTier = "sandbox"
	}
	r.HostServices = slices.Clone(r.HostServices)
	if r.HostServices == nil {
		r.HostServices = []string{}
	}
	for i := range r.HostServices {
		r.HostServices[i] = strings.TrimSpace(r.HostServices[i])
	}
	config := (activehours.Config{Timezone: r.Availability.Timezone, Windows: r.Availability.Windows}).Normalize()
	r.Availability.Timezone = config.Timezone
	r.Availability.Windows = config.Windows
	r.Availability.WindowSlots = maps.Clone(r.Availability.WindowSlots)
	r.Availability.HardDeadline = strings.TrimSpace(r.Availability.HardDeadline)
	return r
}

func (r Routing) Validate() error {
	if r.MachineUse != "" && r.MachineUse != "shared" && r.MachineUse != "dedicated" {
		return errors.New("machine use must be shared or dedicated")
	}
	if r.UpdateRequest != nil {
		if err := r.UpdateRequest.Validate(); err != nil {
			return err
		}
	}
	if r.CapacityRequest != nil {
		if err := r.CapacityRequest.Validate(); err != nil {
			return err
		}
	}
	if err := (policy.Requirements{RequiredTags: r.Tags}).Validate(); err != nil {
		return err
	}
	if !slices.Contains([]string{"active", "draining", "disabled"}, r.State) || r.CapacityLimit < 0 || r.CapacityLimit > 10000 {
		return errors.New("runner state must be active, draining or disabled and capacity must be between 0 and 10000")
	}
	if r.Scope != "" && r.Scope != "projects" && r.Scope != "organization" || r.Scope == "organization" && len(r.ProjectIDs) != 0 {
		return errors.New("runner scope must be projects or organization; organization scope has no project list")
	}
	if len(r.ProjectIDs) > 100 {
		return errors.New("runner access is limited to 100 projects")
	}
	for i, id := range r.ProjectIDs {
		if id == "" || slices.Contains(r.ProjectIDs[:i], id) {
			return errors.New("runner project access must contain unique project IDs")
		}
	}
	if len(r.ProjectCapacityLimits) > 100 {
		return errors.New("runner project capacity limits are limited to 100 projects")
	}
	for id, capacity := range r.ProjectCapacityLimits {
		if id == "" || capacity < 0 || capacity > 10000 {
			return errors.New("runner project capacity limits require project IDs and counts between 0 and 10000")
		}
	}
	for id, rank := range r.ProjectRanks {
		if id == "" || rank < 0 || int64(rank) > 2147483647 {
			return errors.New("runner project ranks require project IDs and nonnegative 32-bit ranks")
		}
	}
	if r.IsolationTier != "sandbox" && r.IsolationTier != "native-trusted" {
		return errors.New("runner isolation tier must be sandbox or native-trusted")
	}
	if len(r.HostServices) > 32 {
		return errors.New("runner host services are limited to 32")
	}
	for _, service := range r.HostServices {
		if err := validateHostService(service); err != nil {
			return err
		}
	}
	if err := ValidateHostServicesBudget(r.HostServices); err != nil {
		return err
	}
	if len(r.Availability.Windows) > 64 {
		return errors.New("runner availability is limited to 64 windows")
	}
	config := activehours.Config{Timezone: r.Availability.Timezone, Windows: r.Availability.Windows}
	if problems := config.ValidateNonOverlapping("availability"); len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	for window, slots := range r.Availability.WindowSlots {
		if !slices.Contains(r.Availability.Windows, window) || slots < 0 || slots > 10000 {
			return errors.New("availability.window_slots must name an existing window with a count between 0 and 10000")
		}
	}
	if r.Availability.HardDeadline != "" {
		deadline, err := time.ParseDuration(r.Availability.HardDeadline)
		if err != nil || deadline <= 0 || config.IsZero() {
			return errors.New("availability.hard_deadline requires a positive duration and a window")
		}
	}
	return nil
}

func validateHostService(service string) error {
	if strings.HasPrefix(service, "tcp:") {
		host, rawPort, err := net.SplitHostPort(strings.TrimPrefix(service, "tcp:"))
		port, portErr := strconv.Atoi(rawPort)
		if err != nil || portErr != nil || host != "127.0.0.1" || port < 1 || port > 65535 {
			return errors.New("host services require tcp:127.0.0.1:<port>")
		}
		return nil
	}
	socketPath, ok := strings.CutPrefix(service, "unix:")
	if !ok || !path.IsAbs(socketPath) || path.Clean(socketPath) != socketPath {
		return errors.New("host services require an absolute unix socket path")
	}
	name := strings.ToLower(path.Base(socketPath))
	for _, privileged := range []string{"docker", "podman", "containerd", "crio", "buildkit", "libvirt", "kubelet"} {
		if strings.Contains(name, privileged) {
			return fmt.Errorf("host service %q grants host administration", service)
		}
	}
	return nil
}

func ValidateHostServicesBudget(services []string) error {
	if len(services) == 0 {
		return nil
	}
	minBytes := len(`,"host_services":[]`) + len(services) - 1
	if minBytes > MaxHostServicesEncodedBytes {
		return errors.New("runner host services exceed the encoded lease response budget")
	}
	for _, service := range services {
		if len(service) > MaxHostServicesEncodedBytes-minBytes-2 {
			return errors.New("runner host services exceed the encoded lease response budget")
		}
		minBytes += len(service) + 2
	}
	encoded, err := json.Marshal(services)
	if err != nil {
		return err
	}
	if len(`,"host_services":`)+len(encoded) > MaxHostServicesEncodedBytes {
		return errors.New("runner host services exceed the encoded lease response budget")
	}
	return nil
}

func (r Runner) Exclusions(project tracker.ProjectID, requirements policy.Requirements, activeLease bool) []Exclusion {
	result := []Exclusion{}
	add := func(code, message string) { result = append(result, Exclusion{Code: code, Message: message}) }
	if !r.AllowsProject(project) {
		add("project_access_denied", "Runner owner has not allowed this project")
	}
	if !slices.Contains(r.Operations, Claim) {
		add("claim_not_permitted", "Runner credential does not permit claims")
	}
	if r.State == "disabled" {
		add("runner_disabled", "Runner is disabled")
	}
	if !activeLease && r.State == "draining" {
		add("runner_draining", "Runner is draining; active leases may finish")
	}
	if r.Health == "revoked" || r.Health == "expired" {
		add("runner_"+r.Health, "Runner credential is "+r.Health)
	}
	if !activeLease && (r.Health == "offline" || r.ConnectionHealth == "offline") {
		add("runner_offline", "Runner heartbeat is stale; work stays queued for this target")
	}
	if err := requirements.Match(r.RunnerID, string(r.MachineID), r.Tags); err != nil {
		add("selector_no_match", strings.TrimPrefix(err.Error(), "selector_no_match: "))
	}
	if !activeLease && r.HostUsed >= r.HostCapacity {
		add("host_capacity", "Shared host capacity is full or paused")
	}
	if !activeLease && r.RemainingCapacity(project) <= 0 {
		add("runner_capacity", "Runner capacity is full or paused")
	}
	if !activeLease && len(r.ProviderCapacity) > 0 {
		available := slices.ContainsFunc(r.ProviderCapacity, func(view providercapacity.View) bool {
			return view.Available()
		})
		if !available {
			add("provider_capacity", "All reported provider concurrency slots are fully reserved; work stays queued")
		}
	}
	return result
}

func (r Runner) RemainingCapacity(project tracker.ProjectID) int {
	remaining := min(r.CapacityLimit, r.ReportedCapacity) - r.Used
	if limit, configured := r.ProjectCapacityLimits[project]; configured {
		remaining = min(remaining, limit-r.ProjectUsed[project])
	}
	return remaining
}

func (a Availability) Evaluate(now time.Time) (activehours.Status, error) {
	return activehours.Evaluate(activehours.Config{Timezone: a.Timezone, Windows: a.Windows}, now, time.Time{})
}

func (a Availability) Capacity(now time.Time, capacity int) (int, error) {
	status, err := a.Evaluate(now)
	if err != nil || !status.Open {
		return 0, err
	}
	for _, window := range a.Windows {
		slots, counted := a.WindowSlots[window]
		if !counted {
			continue
		}
		status, err := activehours.Evaluate(activehours.Config{Timezone: a.Timezone, Windows: []string{window}}, now, time.Time{})
		if err != nil {
			return 0, err
		}
		if status.Open {
			capacity = min(capacity, slots)
		}
	}
	return capacity, nil
}

func (a Availability) Deadline(started time.Time) (time.Time, error) {
	if a.HardDeadline == "" {
		return time.Time{}, nil
	}
	delay, err := time.ParseDuration(a.HardDeadline)
	if err != nil || delay <= 0 {
		return time.Time{}, errors.New("availability hard deadline must be a positive duration")
	}
	status, err := a.Evaluate(started)
	if err != nil {
		return time.Time{}, err
	}
	if status.NextClose.IsZero() {
		return time.Time{}, nil
	}
	if !status.Open {
		cursor := started.AddDate(0, 0, -8)
		var closeTime time.Time
		for cursor.Before(started) {
			previous, err := a.Evaluate(cursor)
			if err != nil {
				return time.Time{}, err
			}
			if previous.NextClose.IsZero() || previous.NextClose.After(started) {
				break
			}
			closeTime = previous.NextClose
			cursor = closeTime
		}
		if closeTime.IsZero() {
			return time.Time{}, nil
		}
		return closeTime.Add(delay), nil
	}
	return status.NextClose.Add(delay), nil
}

func (r Runner) Status(now time.Time) string {
	if r.Health == "online" {
		status, err := r.Availability.Evaluate(now)
		if err == nil && !status.Open {
			return "outside_hours"
		}
	}
	return r.Health
}

func (r Routing) AllowsProject(project tracker.ProjectID) bool {
	return project != "" && (r.Scope == "organization" || slices.Contains(r.ProjectIDs, project))
}
