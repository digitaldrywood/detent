package orchestrator

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/digitaldrywood/detent/internal/activity"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/efficiency"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hostpressure"
	"github.com/digitaldrywood/detent/internal/orchestrator/runtimehealth"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	releasepkg "github.com/digitaldrywood/detent/internal/release"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/scheduler"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/toolcache"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	defaultPollInterval                 = 30 * time.Second
	defaultRunningReconcileInterval     = 2 * time.Minute
	defaultWorkspaceCleanupIdleTTL      = 24 * time.Hour
	defaultWorkspaceCleanupSweep        = 10 * time.Minute
	defaultGitHubGraphQLWarnRemaining   = 500
	defaultGitHubGraphQLMinReserve      = 1000
	defaultGitHubRESTMinReserve         = 1000
	defaultMaxConcurrentAgents          = 1
	defaultMaxRetryBackoff              = 5 * time.Minute
	defaultOverloadRetryDelay           = 45 * time.Second
	defaultContinuationRetry            = time.Second
	defaultFailureRetryBaseDelay        = 10 * time.Second
	maxMergeWorkerRunnerFailures        = 3
	mergeWorkerCurrentHeadCIWaitTimeout = time.Hour

	deliverableConfigurationFailureCause       = "deliverable_configuration_failure"
	budgetProjectionCeilingFailureCause        = "budget_projection_ceiling"
	continuationDispatchBackoff                = 100 * time.Millisecond
	runUpdateBufferSize                        = 128
	maxRecentEvents                            = 50
	blockedStatusState                         = "Blocked"
	blockedReasonDependency                    = "blocked by non-terminal dependency"
	mergeWorkerTerminalStateMissing            = "merge worker completed without reaching a terminal issue or pull request state"
	mergeWorkerRetryExhaustedReason            = "merge_worker_retry_exhausted"
	mergeWorkerCurrentHeadCIWaitExceededReason = scheduler.DecisionReasonMergeWorkerCurrentHeadCIExceeded
	mergeWorkerDurationExceededReason          = "merge_worker_duration_exceeded"
	mergeFallbackRequiresReworkReason          = "merge_fallback_requires_rework"
)

var (
	ErrMissingConnector                = errors.New("orchestrator connector is required")
	ErrSchedulingClaimLost             = errors.New("scheduling claim lost")
	ErrSchedulingClaimAwaitingDelivery = errors.New("completion awaits delivery within the current lease")
	ErrSchedulingUnavailable           = errors.New("scheduling source unavailable")
	ErrStopped                         = errors.New("orchestrator stopped")
	ErrCapacityClearQueueFull          = errors.New("capacity clear already pending")
)

type Config struct {
	IssueContract                 *workflowconfig.IssueContract
	IssueContractRolloutAt        time.Time
	LocalIntakeDisabled           bool
	Policy                        policy.Descriptor
	PollInterval                  time.Duration
	RefreshFailureThreshold       int
	MaxConcurrentAgents           int
	MaxConcurrentAgentsByState    map[string]int
	NativeLandingCapacity         int
	DispatchPriorityByState       []string
	DispatchPriorityByLabel       []string
	PrioritizeUnblockers          bool
	MergeFastPathEnabled          bool
	MergeFairnessAge              time.Duration
	MergeMethod                   string
	DeliverableKind               string
	MergeWorkerStartupTimeout     time.Duration
	MergeWorkerMaxDuration        time.Duration
	ResumeOrphanedSessions        bool
	StopRunTargetState            string
	StopRunPriorityNames          map[int]string
	MaxConcurrentAgentsPerHost    int
	MaxRetryBackoff               time.Duration
	OverloadRetryDelay            time.Duration
	BillingMode                   string
	RateWindowPacing              workflowconfig.RateWindowPacing
	Project                       scheduler.ProjectCandidate
	SchedulingRepository          string
	Claiming                      ClaimingConfig
	AutoPromote                   AutoPromoteConfig
	Plan                          gate.PlanConfig
	DependencySource              string
	StatusLabelPrefix             string
	TrackerKind                   string
	TrackerStatusSource           string
	TrackerStatusField            string
	TrackerStatusLabelPrefix      string
	TrackerStateMap               map[string]string
	LaneSignalStates              []string
	DependencyAutoUnblock         DependencyAutoUnblockConfig
	BlockedRecovery               BlockedRecoveryConfig
	Operator                      OperatorConfig
	BlockerAutoPromote            BlockerAutoPromoteConfig
	AdmissionTargetState          string
	ActiveStates                  []string
	ObservedStates                []string
	TerminalStates                []string
	Authorization                 selector.Selector
	SelectorContext               selector.Context
	WorkerHosts                   []string
	WorkerHostSelection           string
	WorkerHostCaps                map[string]int
	BudgetRefusalCooldown         time.Duration
	WorkspaceCleanupIdleTTL       time.Duration
	WorkspaceCleanupSweepInterval time.Duration
	HostCache                     toolcache.Policy
	ContinuationRetryDelay        time.Duration
	FailureRetryBaseDelay         time.Duration
	SelectorPersona               string
	GitHubGraphQLWarnRemaining    int64
	GitHubGraphQLMinReserve       int64
	GitHubRESTMinReserve          int64
	ForgeHost                     string
	OutputTruncationMaxBytes      int
	EfficiencyThresholds          efficiency.Thresholds
	StrandedActiveThreshold       time.Duration
	DispatchStallThreshold        time.Duration
	MemoryPressureSomeAvg60Max    float64
	MemoryPressurePollInterval    time.Duration
	IOPressureFullAvg10Max        float64
	IOPressureDegradedMaxAgents   int
	IOPressurePollInterval        time.Duration
	CPUPressureSomeAvg10Max       float64
	CPUPressureDegradedMaxAgents  int
	CPUPressurePollInterval       time.Duration
}

type ClaimingConfig struct {
	Enabled           bool
	OwnershipSet      bool
	OwnershipMode     string
	AssigneeRequired  bool
	Owner             string
	AssigneeLogin     string
	OwnerField        string
	LeaseField        string
	LeaseTTL          time.Duration
	HeartbeatInterval time.Duration
}

type SchedulingRequest struct {
	BeginDiscovery          func(context.Context) (context.Context, context.CancelFunc)
	LandingCapacity         int
	DispatchPriorityByState []string
	DispatchPriorityByLabel []string
	PrioritizeUnblockers    bool
	CandidateReady          func(context.Context, connector.Issue) bool
	CandidateKnownWait      func(connector.Issue) bool
	CandidateAdmitted       func(connector.Issue)
	CandidateAdmission      func(connector.Issue) (func(), bool)
	CandidateClaimObserved  func(context.Context, connector.Issue, bool, string, *providercapacity.Requirement)
	CandidateLimit          int
	AdmissionLimit          int
	ProviderRequirement     func(context.Context, connector.Issue, []providercapacity.Report) (providercapacity.Requirement, error)
	LegacyPlanStop          string
	PlanProviderRequirement func(context.Context, connector.Issue, []providercapacity.Report) (providercapacity.Requirement, error)
	Policy                  policy.Descriptor
	ProjectID               string
	Repository              string
	WorkflowStates          []string
	Filter                  connector.IssueFilterHint
}

type SchedulingSource interface {
	HeartbeatInterval() time.Duration
	FetchCandidateIssues(context.Context, SchedulingRequest) ([]connector.Issue, error)
	AdoptClaim(context.Context, connector.Issue, time.Time) (Claimed, error)
	RenewClaim(context.Context, string, time.Time) (Claimed, error)
	ReleaseClaim(context.Context, string, string) error
}

type nativeAdmissionObserver interface {
	ObserveNativeAdmission(string, tracker.NativeAdmissionContext)
}

type candidateChangeWaiter interface {
	WaitCandidateChanges(context.Context, string, chan<- struct{})
}

type Dependencies struct {
	TrimHostCache       func(context.Context, toolcache.Policy, time.Time) error
	Connector           connector.Connector
	Scheduling          SchedulingSource
	Runner              Runner
	WorkspaceReaper     WorkspaceReaper
	WorkflowMetrics     WorkflowMetricsRecorder
	LaneLedger          store.LaneLedgerStore
	Efficiency          efficiency.Recorder
	LifecycleExporter   efficiency.LifecycleExporter
	WorkAttempts        store.WorkAttemptStore
	MergeRequiredChecks store.MergeRequiredCheckStore
	AgentResume         store.AgentResumeStore
	OrphanSessions      store.OrphanSessionStore
	ValidatorMemo       store.ValidatorMemoStore
	SecurityAudits      store.SecurityAuditStore
	Activity            *activity.Broker
	Release             releasepkg.Coordinator
	GlobalDispatchGate  scheduler.ProjectDispatchGate
	DispatchPacer       runpkg.DispatchPacer
	ReadMemoryPressure  func(context.Context) (hostpressure.Sample, error)
	ReadIOPressure      func(context.Context) (hostpressure.Sample, error)
	ReadCPUPressure     func(context.Context) (hostpressure.Sample, error)
	Now                 func() time.Time
	Logger              *slog.Logger
	WorkerProcesses     WorkerProcessStore
	ReapWorkerProcess   WorkerProcessReapFunc
	WorkerReapGrace     time.Duration
}

type WorkerProcessStore interface {
	ListActiveWorkerProcesses(context.Context) ([]store.WorkerProcess, error)
	MarkSessionWorkerProcessReaped(context.Context, int64, store.WorkerProcessReap) error
}

type WorkerProcessReapFunc func(context.Context, procgroup.Identity, time.Duration) (procgroup.TerminationOutcome, error)

type runDurationLimitFactory func(context.Context, time.Duration, error) (context.Context, context.CancelFunc)

type mergeWorkerStartupTimer interface {
	Stop() bool
}

type mergeWorkerStartupTimerFactory func(time.Duration, func()) mergeWorkerStartupTimer

type WorkspaceReapResult = runpkg.WorkspaceReapResult

type WorkspaceReaper = runpkg.WorkspaceReaper

type WorkspaceReconciler = runpkg.WorkspaceReconciler

type WorkspaceReconcileResult = runpkg.WorkspaceReconcileResult

type RuntimeUpdate struct {
	Config         Config
	Connector      connector.Connector
	Release        releasepkg.Coordinator
	ReplaceRelease bool
}

type Orchestrator struct {
	cfg                 Config
	connector           connector.Connector
	scheduling          SchedulingSource
	workflowMetrics     WorkflowMetricsRecorder
	laneLedger          store.LaneLedgerStore
	laneWriteMu         sync.Mutex
	laneWrites          map[string]store.LaneWrite
	laneWriteResults    map[string]string
	laneWriteOrigin     string
	laneWriteAction     string
	laneObservations    map[string]store.LaneObservation
	efficiency          efficiency.Recorder
	lifecycleExporter   efficiency.LifecycleExporter
	workAttempts        store.WorkAttemptStore
	mergeRequiredChecks store.MergeRequiredCheckStore
	operatorStops       store.OperatorStopStore

	agentResume             store.AgentResumeStore
	orphanSessions          store.OrphanSessionStore
	supervisor              *runpkg.Supervisor
	validator               Validator
	securityAuditor         SecurityAuditor
	reaper                  WorkspaceReaper
	quarantineWarnings      map[string]struct{}
	trimHostCache           func(context.Context, toolcache.Policy, time.Time) error
	logger                  *slog.Logger
	globalDispatchGate      scheduler.ProjectDispatchGate
	globalDispatchReady     chan struct{}
	globalDispatchPending   map[string]pendingGlobalDispatch
	standaloneHostPressure  scheduler.HostPressure
	readMemoryPressure      func(context.Context) (hostpressure.Sample, error)
	readIOPressure          func(context.Context) (hostpressure.Sample, error)
	readCPUPressure         func(context.Context) (hostpressure.Sample, error)
	validatorMu             sync.Mutex
	validatorWG             sync.WaitGroup
	validatorRuns           map[string]Running
	validatorTokenTotals    TokenTotals
	validatorResults        map[string]validatorStageResult
	validatorFailures       map[string]validatorStageFailure
	validatorMemo           store.ValidatorMemoStore
	securityAuditStore      store.SecurityAuditStore
	securityAuditMu         sync.Mutex
	securityAuditWG         sync.WaitGroup
	securityAuditRuns       map[string]struct{}
	activity                *activity.Broker
	release                 releasepkg.Coordinator
	capacityController      runpkg.CapacityController
	providerCapacity        runpkg.ProviderCapacityResolver
	workerHostChecker       runpkg.WorkerHostChecker
	capacityStatus          runpkg.CapacityStatusController
	capacityReader          runpkg.CapacityReader
	validatorCapacity       runpkg.ValidatorCapacityController
	recoveryInspector       runpkg.BlockedRecoveryInspector
	workspaceHoldInspector  runpkg.WorkspaceBranchHoldInspector
	dailyBudgetStatus       runpkg.DailyBudgetStatusProvider
	issueBudgetStatus       runpkg.IssueBudgetStatusProvider
	githubRESTBudgetProber  runpkg.GitHubRESTBudgetProber
	githubRESTBudgetProbes  map[string]time.Time
	now                     func() time.Time
	workerProcesses         WorkerProcessStore
	reapWorkerProcess       WorkerProcessReapFunc
	workerReapGrace         time.Duration
	mergeWorkerLimit        runDurationLimitFactory
	mergeWorkerStartupTimer mergeWorkerStartupTimerFactory
	heartbeats              *heartbeatManager
	ownershipStartupLogged  bool
	dispatchStartMu         sync.Mutex
	dispatchLifecycleMu     sync.Mutex
	capacityClearMu         sync.Mutex
	dispatchStarts          int
	dispatchStartsDone      chan struct{}
	dispatchDone            chan struct{}
	localIntakeDisabled     atomic.Bool
	projectID               string
	dispatchGateSampleMu    sync.Mutex
	dispatchGateSamples     map[dispatchGateSampleKey]time.Time
	initialStateReady       chan struct{}
	initialStatePublished   sync.Once
	drainRequests           chan drainRequest
	forceRequests           chan forceRequest
	interruptRequests       chan interruptRequest
	recoveryRequests        chan workAttemptRecoveryRequest
	operatorMoves           chan operatorMoveRequest
	configUpdates           chan configUpdateRequest
	refreshes               chan manualRefreshRequest
	reconciles              chan targetedRefreshRequest
	capacityClearRequests   chan capacityClearRequest
	credentialChanges       chan backendCredentialChangeRequest
	trackerClearRequests    chan trackerClearRequest
	forgeClearRequests      chan forgeClearRequest
	stopRequests            chan stopRunRequest
	modelPermitRequests     chan modelPermitRequest
	runResults              chan runpkg.Completion
	runUpdates              chan runUpdate
	validatorCapacityEvents chan validatorCapacityEvent
	done                    chan struct{}
	pendingStops            map[string]*pendingStopRun
	completedStops          map[string]StopRunResult
	refreshSeq              atomic.Uint64
	workerGeneration        atomic.Uint64
	latestState             atomic.Pointer[State]
	completionState         atomic.Pointer[State]
	latestRuntimeState      atomic.Pointer[runtimeState]
	refreshProgress         atomic.Pointer[telemetry.RefreshProgress]
	tickWatchdog            *runtimehealth.TickWatchdog

	workspaceCleanupResults      chan workspaceCleanupResult
	workspaceCleanupCancel       context.CancelFunc
	workspaceCleanupWG           sync.WaitGroup
	workspaceCleanupRemaining    *int
	workspaceCleanupLocal        bool
	workspaceCleanupParentErr    func() error
	workspaceCleanupStageBase    func() context.Context
	workspaceCleanupPassDeadline time.Time
	workspaceCleanupWithTimeout  func(context.Context, time.Duration) (context.Context, context.CancelFunc)
}

type runtimeState struct {
	WorkAttempts []telemetry.WorkAttempt
	Running      map[string]Running
	Claimed      map[string]Claimed
}

type validatorStageResult struct {
	Result    gate.ValidatorResult
	Commented bool
}

type validatorStageFailure struct {
	Attempt     int
	NextRetryAt time.Time
	Error       string
}

type modelPermitRequest struct {
	issueID string
	reply   chan error
}

type drainRequest struct {
	at    time.Time
	reply chan struct{}
}

type forceRequest struct {
	ctx   context.Context //nolint:containedctx // ForceQuit carries caller cancellation through the event loop.
	at    time.Time
	reply chan error
}

type interruptRequest struct {
	reason string
	reply  chan struct{}
}

type configUpdateRequest struct {
	update RuntimeUpdate
	reply  chan struct{}
}

type runUpdate struct {
	progress *workerProgress
	issueID  string
	usage    runpkg.UsageUpdate
	applied  chan struct{}
}

type capacityClearRequest struct {
	immediate bool
	scope     string
	at        time.Time
	reply     chan capacityClearReply
}

type capacityClearReply struct {
	cleared []BackendOutage
}

type trackerClearRequest struct {
	at    time.Time
	reply chan trackerClearReply
}

type trackerClearReply struct {
	cleared []TrackerCondition
}

type forgeClearRequest struct {
	host  string
	at    time.Time
	reply chan forgeClearReply
}

type forgeClearReply struct {
	cleared []ForgeCondition
}

func New(cfg Config, deps Dependencies) (*Orchestrator, error) {
	cfg = normalizeConfig(cfg)
	if rollout, ok := deps.WorkflowMetrics.(interface {
		IssueContractRolloutAt(context.Context) (time.Time, error)
	}); ok && cfg.IssueContract != nil {
		var err error
		cfg.IssueContractRolloutAt, err = rollout.IssueContractRolloutAt(context.Background())
		if err != nil {
			return nil, err
		}
	}
	if deps.Connector == nil {
		return nil, ErrMissingConnector
	}

	runner := deps.Runner
	if runner == nil {
		runner = FakeRunner{}
	}
	reaper := deps.WorkspaceReaper
	var workerHostChecker runpkg.WorkerHostChecker
	if candidate, ok := runner.(runpkg.WorkerHostChecker); ok {
		workerHostChecker = candidate
	}
	if reaper == nil {
		if candidate, ok := runner.(WorkspaceReaper); ok {
			reaper = candidate
		}
	}
	var validator Validator
	if candidate, ok := runner.(Validator); ok {
		validator = candidate
	}
	var securityAuditor SecurityAuditor
	if candidate, ok := runner.(SecurityAuditor); ok {
		securityAuditor = candidate
	}
	var capacityController runpkg.CapacityController
	var providerCapacity runpkg.ProviderCapacityResolver
	if candidate, ok := runner.(runpkg.ProviderCapacityResolver); ok {
		providerCapacity = candidate
	}
	if candidate, ok := runner.(runpkg.CapacityController); ok {
		capacityController = candidate
	}
	var validatorCapacity runpkg.ValidatorCapacityController
	if candidate, ok := runner.(runpkg.ValidatorCapacityController); ok {
		validatorCapacity = candidate
	}
	var blockedRecoveryInspector runpkg.BlockedRecoveryInspector
	if candidate, ok := runner.(runpkg.BlockedRecoveryInspector); ok {
		blockedRecoveryInspector = candidate
	}
	var workspaceHoldInspector runpkg.WorkspaceBranchHoldInspector
	if candidate, ok := runner.(runpkg.WorkspaceBranchHoldInspector); ok {
		workspaceHoldInspector = candidate
	}
	var capacityStatus runpkg.CapacityStatusController
	if candidate, ok := runner.(runpkg.CapacityStatusController); ok {
		capacityStatus = candidate
	}
	var capacityReader runpkg.CapacityReader
	if candidate, ok := runner.(runpkg.CapacityReader); ok {
		capacityReader = candidate
	}
	var dailyBudgetStatus runpkg.DailyBudgetStatusProvider
	if candidate, ok := runner.(runpkg.DailyBudgetStatusProvider); ok {
		dailyBudgetStatus = candidate
	}
	var issueBudgetStatus runpkg.IssueBudgetStatusProvider
	if candidate, ok := runner.(runpkg.IssueBudgetStatusProvider); ok {
		issueBudgetStatus = candidate
	}
	var githubRESTBudgetProber runpkg.GitHubRESTBudgetProber
	if candidate, ok := runner.(runpkg.GitHubRESTBudgetProber); ok {
		githubRESTBudgetProber = candidate
	}

	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	validatorMemo := deps.ValidatorMemo
	if validatorMemo == nil {
		if candidate, ok := deps.WorkflowMetrics.(store.ValidatorMemoStore); ok {
			validatorMemo = candidate
		}
	}
	securityAuditStore := deps.SecurityAudits
	if securityAuditStore == nil {
		if candidate, ok := deps.WorkflowMetrics.(store.SecurityAuditStore); ok {
			securityAuditStore = candidate
		}
	}
	agentResume := deps.AgentResume
	if agentResume == nil {
		if candidate, ok := deps.WorkAttempts.(store.AgentResumeStore); ok {
			agentResume = candidate
		}
	}
	orphanSessions := deps.OrphanSessions
	if orphanSessions == nil {
		if candidate, ok := deps.WorkAttempts.(store.OrphanSessionStore); ok {
			orphanSessions = candidate
		}
	}
	if orphanSessions == nil {
		if candidate, ok := deps.WorkflowMetrics.(store.OrphanSessionStore); ok {
			orphanSessions = candidate
		}
	}
	if agentResume == nil {
		if candidate, ok := deps.WorkflowMetrics.(store.AgentResumeStore); ok {
			agentResume = candidate
		}
	}
	laneLedger := deps.LaneLedger
	if laneLedger == nil {
		if ledger, ok := deps.WorkflowMetrics.(store.LaneLedgerStore); ok {
			laneLedger = ledger
		}
	}
	if laneLedger == nil {
		if ledger, ok := deps.WorkAttempts.(store.LaneLedgerStore); ok {
			laneLedger = ledger
		}
	}
	mergeRequiredChecks := deps.MergeRequiredChecks
	if mergeRequiredChecks == nil {
		if candidate, ok := deps.WorkAttempts.(store.MergeRequiredCheckStore); ok {
			mergeRequiredChecks = candidate
		}
	}
	if mergeRequiredChecks == nil {
		if candidate, ok := deps.WorkflowMetrics.(store.MergeRequiredCheckStore); ok {
			mergeRequiredChecks = candidate
		}
	}
	var operatorStops store.OperatorStopStore
	if candidate, ok := deps.WorkAttempts.(store.OperatorStopStore); ok {
		operatorStops = candidate
	}
	if operatorStops == nil {
		if candidate, ok := deps.WorkflowMetrics.(store.OperatorStopStore); ok {
			operatorStops = candidate
		}
	}
	workerProcesses := deps.WorkerProcesses
	if workerProcesses == nil {
		if candidate, ok := deps.WorkAttempts.(WorkerProcessStore); ok {
			workerProcesses = candidate
		}
	}
	if workerProcesses == nil {
		if candidate, ok := deps.WorkflowMetrics.(WorkerProcessStore); ok {
			workerProcesses = candidate
		}
	}
	reapWorkerProcess := deps.ReapWorkerProcess
	if reapWorkerProcess == nil {
		reapWorkerProcess = procgroup.Terminate
	}
	workerReapGrace := deps.WorkerReapGrace
	if workerReapGrace <= 0 {
		workerReapGrace = procgroup.DefaultTerminationGrace
	}
	readMemoryPressure := deps.ReadMemoryPressure
	if readMemoryPressure == nil {
		readMemoryPressure = hostpressure.ReadMemory
	}
	readIOPressure := deps.ReadIOPressure
	if readIOPressure == nil {
		readIOPressure = hostpressure.ReadIO
	}
	readCPUPressure := deps.ReadCPUPressure
	if readCPUPressure == nil {
		readCPUPressure = hostpressure.ReadCPU
	}

	supervisor, err := runpkg.NewSupervisor(runner, runpkg.SupervisorConfig{
		MaxRetryBackoff:       cfg.MaxRetryBackoff,
		FailureRetryBaseDelay: cfg.FailureRetryBaseDelay,
		OverloadRetryDelay:    cfg.OverloadRetryDelay,
		Now:                   now,
		Logger:                logger,
		DispatchPacer:         deps.DispatchPacer,
	})
	if err != nil {
		return nil, err
	}

	orchestrator := &Orchestrator{
		cfg:                 cfg,
		connector:           deps.Connector,
		scheduling:          deps.Scheduling,
		workflowMetrics:     deps.WorkflowMetrics,
		laneLedger:          laneLedger,
		efficiency:          deps.Efficiency,
		lifecycleExporter:   deps.LifecycleExporter,
		workAttempts:        deps.WorkAttempts,
		mergeRequiredChecks: mergeRequiredChecks,
		operatorStops:       operatorStops,

		agentResume:             agentResume,
		orphanSessions:          orphanSessions,
		supervisor:              supervisor,
		validator:               validator,
		securityAuditor:         securityAuditor,
		reaper:                  reaper,
		trimHostCache:           deps.TrimHostCache,
		logger:                  logger,
		globalDispatchGate:      deps.GlobalDispatchGate,
		readMemoryPressure:      readMemoryPressure,
		readIOPressure:          readIOPressure,
		readCPUPressure:         readCPUPressure,
		validatorRuns:           map[string]Running{},
		validatorResults:        map[string]validatorStageResult{},
		validatorFailures:       map[string]validatorStageFailure{},
		validatorMemo:           validatorMemo,
		securityAuditStore:      securityAuditStore,
		securityAuditRuns:       map[string]struct{}{},
		activity:                deps.Activity,
		release:                 deps.Release,
		workerProcesses:         workerProcesses,
		reapWorkerProcess:       reapWorkerProcess,
		workerReapGrace:         workerReapGrace,
		projectID:               cfg.Project.ID,
		capacityController:      capacityController,
		providerCapacity:        providerCapacity,
		workerHostChecker:       workerHostChecker,
		capacityStatus:          capacityStatus,
		capacityReader:          capacityReader,
		validatorCapacity:       validatorCapacity,
		recoveryInspector:       blockedRecoveryInspector,
		workspaceHoldInspector:  workspaceHoldInspector,
		dailyBudgetStatus:       dailyBudgetStatus,
		issueBudgetStatus:       issueBudgetStatus,
		githubRESTBudgetProber:  githubRESTBudgetProber,
		githubRESTBudgetProbes:  map[string]time.Time{},
		now:                     now,
		dispatchGateSamples:     map[dispatchGateSampleKey]time.Time{},
		initialStateReady:       make(chan struct{}),
		drainRequests:           make(chan drainRequest),
		forceRequests:           make(chan forceRequest),
		interruptRequests:       make(chan interruptRequest),
		recoveryRequests:        make(chan workAttemptRecoveryRequest),
		operatorMoves:           make(chan operatorMoveRequest),
		configUpdates:           make(chan configUpdateRequest),
		refreshes:               make(chan manualRefreshRequest, 1),
		reconciles:              make(chan targetedRefreshRequest, 128),
		capacityClearRequests:   make(chan capacityClearRequest, 1),
		credentialChanges:       make(chan backendCredentialChangeRequest),
		trackerClearRequests:    make(chan trackerClearRequest),
		forgeClearRequests:      make(chan forgeClearRequest),
		stopRequests:            make(chan stopRunRequest),
		modelPermitRequests:     make(chan modelPermitRequest),
		runResults:              make(chan runpkg.Completion, max(cfg.MaxConcurrentAgents, 1)),
		runUpdates:              make(chan runUpdate, runUpdateBufferSize),
		validatorCapacityEvents: make(chan validatorCapacityEvent, max(cfg.MaxConcurrentAgents, 1)),
		done:                    make(chan struct{}),
		pendingStops:            map[string]*pendingStopRun{},
		completedStops:          map[string]StopRunResult{},
		tickWatchdog:            runtimehealth.NewTickWatchdog(cfg.Project.ID, cfg.PollInterval, logger),
	}
	orchestrator.setLocalIntakeDisabled(cfg.LocalIntakeDisabled)
	orchestrator.heartbeats = newHeartbeatManager(cfg, deps.Connector, deps.WorkAttempts, now, logger, deps.Scheduling)
	return orchestrator, nil
}

func (o *Orchestrator) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	o.globalDispatchReady = make(chan struct{}, 1)
	o.globalDispatchPending = make(map[string]pendingGlobalDispatch)
	defer o.cancelPendingGlobalDispatches()
	defer func() {
		o.capacityClearMu.Lock()
		defer o.capacityClearMu.Unlock()
		close(o.done)
	}()
	defer o.markGlobalProjectIdle()
	watchdogCtx, stopWatchdog := context.WithCancel(ctx)
	watchdogDone := make(chan struct{})
	go func() {
		defer close(watchdogDone)
		o.tickWatchdog.Run(watchdogCtx)
	}()
	defer func() {
		stopWatchdog()
		<-watchdogDone
	}()
	heartbeatCtx, stopHeartbeats := context.WithCancel(ctx)
	heartbeatsDone := make(chan struct{})
	var heartbeatResults <-chan heartbeatResult
	if o.heartbeats != nil {
		heartbeatResults = o.heartbeats.results
	}
	go func() {
		defer close(heartbeatsDone)
		o.heartbeats.Run(heartbeatCtx)
	}()
	defer func() {
		stopHeartbeats()
		<-heartbeatsDone
	}()

	ticker := time.NewTicker(o.cfg.PollInterval)
	defer ticker.Stop()
	candidateChanges := make(chan struct{}, 1)
	waitCtx, stopCandidateWait := context.WithCancel(ctx)
	waitDone := make(chan struct{})
	if waiter, ok := o.scheduling.(candidateChangeWaiter); ok {
		go func() {
			defer close(waitDone)
			waiter.WaitCandidateChanges(waitCtx, o.projectID, candidateChanges)
		}()
	} else {
		close(waitDone)
	}
	defer func() {
		stopCandidateWait()
		<-waitDone
	}()

	state := newState(o.cfg)
	defer o.stopWorkspaceCleanup()
	defer func() {
		stopRun()
		stopHeartbeats()
		<-heartbeatsDone
		o.releaseShutdownClaims(ctx, &state)
	}()
	o.startTick(&state, time.Now())
	o.publishState(ctx, &state)
	recoveryTiming := runtimehealth.NewRefreshTiming(o.logger, o.cfg.Project.ID, false)
	recoveryTiming.SetMessage("project startup recovery timing")
	recoveryTiming.SetProgress(&o.refreshProgress)
	recoveryTiming.Next("recovery")
	o.recoverDurableWorkAttempts(ctx, &state, time.Now())
	logRefreshTiming(ctx, recoveryTiming, ctx.Err() == nil, &state)
	o.publishState(ctx, &state)
	if err := ctx.Err(); err != nil {
		return err
	}
	initialTickAt := time.Now()
	o.startTick(&state, initialTickAt)
	o.tick(ctx, &state, initialTickAt)
	o.finishTick(ctx, &state)
	o.publishState(ctx, &state)
	resetTicker(ticker, state.PollInterval)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case now := <-ticker.C:
			state.syncWorkerProgress()
			o.startTick(&state, now)
			o.tick(ctx, &state, now)
			o.finishTick(ctx, &state)
			resetTicker(ticker, state.PollInterval)
		case <-candidateChanges:
			if state.Draining {
				continue
			}
			state.syncWorkerProgress()
			now := o.clockNow()
			o.startTick(&state, now)
			o.tick(ctx, &state, now)
			o.finishTick(ctx, &state)
			resetTicker(ticker, state.PollInterval)
		case request := <-o.refreshes:
			state.syncWorkerProgress()
			o.startTick(&state, time.Now())
			o.tickManual(ctx, &state, request)
			o.finishTick(ctx, &state)
			resetTicker(ticker, state.PollInterval)
		case request := <-o.reconciles:
			state.syncWorkerProgress()
			o.startTick(&state, time.Now())
			o.reconcileTarget(ctx, &state, request)
			o.finishTick(ctx, &state)
			resetTicker(ticker, state.PollInterval)
		case request := <-o.capacityClearRequests:
			state.syncWorkerProgress()
			cleared := o.clearBackendCapacity(&state, request.scope, request.at, request.immediate)
			if request.reply != nil {
				request.reply <- capacityClearReply{cleared: cleared}
			}
		case request := <-o.credentialChanges:
			state.syncWorkerProgress()
			scheduled, err := o.scheduleBackendCredentialProbe(ctx, &state, request.scope, request.at)
			request.reply <- backendCredentialChangeReply{scheduled: scheduled, err: err}
			if err == nil && scheduled {
				o.startTick(&state, request.at)
				o.tick(ctx, &state, request.at)
				o.finishTick(ctx, &state)
				resetTicker(ticker, state.PollInterval)
			}
		case request := <-o.trackerClearRequests:
			state.syncWorkerProgress()
			request.reply <- trackerClearReply{cleared: o.clearTrackerAvailability(&state, request.at)}
		case request := <-o.forgeClearRequests:
			state.syncWorkerProgress()
			request.reply <- forgeClearReply{cleared: o.clearForgeAvailability(&state, request.host, request.at)}
		case request := <-o.stopRequests:
			state.syncWorkerProgress()
			before := len(state.Running)
			o.handleStopRunRequest(ctx, &state, request)
			if len(state.Running) < before {
				o.refillProjectSlotsExcluding(ctx, &state, o.clockNow(), request.request.IssueID)
			}
		case request := <-o.modelPermitRequests:
			state.syncWorkerProgress()
			request.reply <- o.handleModelPermitRequest(&state, request.issueID)
		case <-o.globalDispatchReady:
			state.syncWorkerProgress()
			o.dispatchGrantedRequests(ctx, &state, o.clockNow())
		case result := <-o.workspaceCleanupResults:
			o.finishWorkspaceCleanup(&state, result)
		case result := <-o.runResults:
			state.syncWorkerProgress()
			o.startCompletion(ctx, &state)
			o.handleQueuedRunResults(ctx, &state, result)
			o.publishState(ctx, &state)
			o.completionState.Store(nil)
			continue
		case update := <-o.runUpdates:
			state.syncWorkerProgress()
			o.handleRunUpdate(&state, update)
			if update.applied != nil {
				close(update.applied)
			}
		case result := <-heartbeatResults:
			state.syncWorkerProgress()
			before := len(state.Running)
			o.handleHeartbeatResult(&state, result)
			if len(state.Running) < before {
				o.refillProjectSlots(ctx, &state, o.clockNow())
			}
		case event := <-o.validatorCapacityEvents:
			state.syncWorkerProgress()
			o.handleValidatorCapacityEvent(&state, event)
		case request := <-o.drainRequests:
			stopCandidateWait()
			o.cancelPendingGlobalDispatches()
			state.syncWorkerProgress()
			o.startDrain(&state, request.at)
			o.publishState(ctx, &state)
			request.reply <- struct{}{}
			continue
		case request := <-o.forceRequests:
			state.syncWorkerProgress()
			err := o.forceQuit(request.ctx, &state, request.at)
			o.publishState(ctx, &state)
			request.reply <- err
			continue
		case request := <-o.interruptRequests:
			state.syncWorkerProgress()
			for _, issueID := range sortedKeys(state.Running) {
				o.cancelRunning(&state, issueID, request.reason)
			}
			o.cancelValidatorRuns(request.reason)
			o.publishState(ctx, &state)
			request.reply <- struct{}{}
			continue
		case request := <-o.recoveryRequests:
			state.syncWorkerProgress()
			before := len(state.Running)
			var response WorkAttemptRecoveryResponse
			var err error
			if request.receiptOnly {
				response, err = o.workAttemptRecoveryReceipt(ctx, request.request.ProjectID, request.request.AttemptID, request.at)
				if err == nil {
					response = o.describeWorkAttemptRecovery(ctx, &state, response)
				}
			} else {
				response, err = o.handleWorkAttemptRecovery(ctx, &state, request.request, request.at)
			}
			request.reply <- workAttemptRecoveryReply{response: response, err: err}
			if len(state.Running) < before {
				o.refillProjectSlots(ctx, &state, o.clockNow())
			}
			if !request.receiptOnly && err == nil && response.Queued {
				resetTicker(ticker, time.Millisecond)
			}
		case request := <-o.operatorMoves:
			o.cancelPendingGlobalDispatches()
			state.syncWorkerProgress()
			before := len(state.Running)
			result := o.applyOperatorMove(ctx, &state, request.request, request.at)
			request.reply <- result.OperatorMoveResult
			if result.ready || len(state.Running) < before {
				o.refillProjectSlots(ctx, &state, o.clockNow())
			}
		case update := <-o.configUpdates:
			o.cancelPendingGlobalDispatches()
			state.syncWorkerProgress()
			o.applyRuntimeUpdate(&state, update.update, ticker)
			o.refillProjectSlots(ctx, &state, o.clockNow())
			o.finishTick(ctx, &state)
			update.reply <- struct{}{}
		}
		o.publishState(ctx, &state)
	}
}

func (o *Orchestrator) TickLiveness(now time.Time) telemetry.TickLiveness {
	if o == nil || o.tickWatchdog == nil {
		return telemetry.TickLiveness{Status: telemetry.TickLivenessStatusInitializing}
	}
	return o.tickWatchdog.Snapshot(now)
}

func (o *Orchestrator) startTick(state *State, at time.Time) {
	if o == nil {
		return
	}
	state.syncWorkerProgress()
	// Publish recovered and updated runtime ownership before tracker reads can
	// block the actor. Existing progress pointers keep heartbeats observable.
	o.publishRuntimeState(state)
	if o.tickWatchdog == nil || state == nil {
		return
	}
	nextRefreshAt := time.Time{}
	if state.PollInterval > 0 {
		nextRefreshAt = at.Add(state.PollInterval)
	}
	o.tickWatchdog.Advance(at, nextRefreshAt, state.PollInterval)
}

func (o *Orchestrator) finishTick(ctx context.Context, state *State) {
	if o == nil {
		return
	}
	if state != nil && state.PollInterval > 0 {
		state.NextRefreshAt = o.clockNow().Add(state.PollInterval)
	}
	o.publishState(ctx, state)
	o.refreshProgress.Store(nil)
	if o.tickWatchdog == nil || state == nil {
		return
	}
	o.tickWatchdog.Schedule(state.NextRefreshAt, state.PollInterval)
}

func (o *Orchestrator) startCompletion(ctx context.Context, state *State) {
	cloned := o.observableDispatchState(state.clone())
	o.snapshotDispatchModes(ctx, &cloned)
	for id, running := range cloned.Running {
		running.progress = nil
		cloned.Running[id] = running
	}
	cloned.RuntimeObservation = telemetry.SnapshotSection{
		Source:     telemetry.SnapshotSourceCached,
		ObservedAt: time.Now(),
		Complete:   true,
	}
	o.completionState.Store(&cloned)
}

func (o *Orchestrator) ClearBackendCapacity(ctx context.Context, scope string) ([]BackendOutage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	request := capacityClearRequest{
		scope: strings.TrimSpace(scope),
		at:    o.clockNow(),
		reply: make(chan capacityClearReply, 1),
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-o.done:
		return nil, ErrStopped
	case o.capacityClearRequests <- request:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-o.done:
		return nil, ErrStopped
	case reply := <-request.reply:
		return reply.cleared, nil
	}
}

func (o *Orchestrator) RequestBackendCapacityClear(ctx context.Context, scope string, immediate ...bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	request := capacityClearRequest{
		immediate: len(immediate) > 0 && immediate[0],
		scope:     strings.TrimSpace(scope),
		at:        o.clockNow(),
	}
	o.capacityClearMu.Lock()
	defer o.capacityClearMu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-o.done:
		return ErrStopped
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-o.done:
		return ErrStopped
	case o.capacityClearRequests <- request:
		return nil
	default:
		return ErrCapacityClearQueueFull
	}
}

func (o *Orchestrator) ClearTrackerAvailability(ctx context.Context) ([]TrackerCondition, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	request := trackerClearRequest{
		at:    o.clockNow(),
		reply: make(chan trackerClearReply, 1),
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-o.done:
		return nil, ErrStopped
	case o.trackerClearRequests <- request:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-o.done:
		return nil, ErrStopped
	case reply := <-request.reply:
		return reply.cleared, nil
	}
}

func resetTicker(ticker *time.Ticker, interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker.Reset(interval)
}

func (o *Orchestrator) UpdateConfig(ctx context.Context, cfg Config) error {
	return o.UpdateRuntime(ctx, RuntimeUpdate{Config: cfg})
}

func (o *Orchestrator) UpdateRuntime(ctx context.Context, update RuntimeUpdate) error {
	if ctx == nil {
		ctx = context.Background()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	previousIntakeDisabled := o.localIntakeDisabled.Load()
	if update.Config.LocalIntakeDisabled {
		o.setLocalIntakeDisabled(true)
	}
	request := configUpdateRequest{
		update: update,
		reply:  make(chan struct{}, 1),
	}
	select {
	case <-ctx.Done():
		o.setLocalIntakeDisabled(previousIntakeDisabled)
		return ctx.Err()
	case <-o.done:
		o.setLocalIntakeDisabled(previousIntakeDisabled)
		return ErrStopped
	case o.configUpdates <- request:
		return o.waitRuntimeUpdate(ctx, request)
	}
}

func (o *Orchestrator) waitRuntimeUpdate(ctx context.Context, request configUpdateRequest) error {

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-o.done:
		return ErrStopped
	case <-request.reply:
		return nil
	}
}

func (o *Orchestrator) DependencyIssues() []connector.Issue {
	state := o.latestState.Load()
	if state == nil {
		return nil
	}
	issues := make([]connector.Issue, len(state.BoardIssues))
	for i, issue := range state.BoardIssues {
		issues[i] = cloneIssue(issue)
	}
	return issues
}

func (o *Orchestrator) State(ctx context.Context) (State, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if o.latestState.Load() == nil {
		select {
		case <-ctx.Done():
			return State{}, ctx.Err()
		case <-o.done:
			return State{}, ErrStopped
		case <-o.initialStateReady:
		}
	}
	select {
	case <-ctx.Done():
		return State{}, ctx.Err()
	case <-o.done:
		return State{}, ErrStopped
	default:
		return o.publishedState(), nil
	}
}

func (o *Orchestrator) publishedState() State {
	runtime := o.latestRuntimeState.Load()
	completion := o.completionState.Load()
	var state State
	if completion != nil {
		state = completion.clone()
	} else {
		state = o.latestState.Load().clone()
	}
	state.LocalIntake.Enabled = o.LocalIntakeEnabled()
	if runtime != nil {
		state.Running = cloneRunning(runtime.Running)
		state.WorkAttempts = cloneTelemetryWorkAttempts(runtime.WorkAttempts)
		if completion == nil {
			state.Claimed = cloneClaimed(runtime.Claimed)
		}
	}
	if completion != nil {
		return o.observableValidatorState(state)
	}
	return o.observableState(state)
}

func (o *Orchestrator) observableState(state State) State {
	return o.observableValidatorState(o.observableDispatchState(state))
}

func (o *Orchestrator) observableValidatorState(state State) State {
	for _, running := range state.Running {
		if running.progress != nil {
			if heartbeat := running.progress.persisted.Load(); heartbeat != nil {
				o.applyWorkAttemptHeartbeatSnapshot(&state, running.WorkAttemptID, *heartbeat, running.LastMessageTruncation)
			}
		}
	}
	// Validator stages already own their lifecycle in validatorRuns. Include their
	// progress in observations without adding them to the dispatch state machine.
	o.validatorMu.Lock()
	state.TokenTotals = addTokenTotals(state.TokenTotals, o.validatorTokenTotals)
	for key, running := range cloneRunning(o.validatorRuns) {
		if state.Running == nil {
			state.Running = make(map[string]Running)
		}
		state.Running["validator:"+key] = running
	}
	o.validatorMu.Unlock()
	return state
}

func (o *Orchestrator) observableDispatchState(state State) State {
	pool := o.dispatchPoolSnapshot()
	state.PoolName = pool.Name
	state.PoolCapacity = pool.Capacity
	state.PoolAvailable = pool.Available
	state.PoolDraining = pool.Draining
	if progress := o.refreshProgress.Load(); progress != nil {
		state.RefreshProgress = *progress
	}
	return state
}

func (o *Orchestrator) publishState(ctx context.Context, state *State) {
	if o == nil || state == nil {
		return
	}
	o.snapshotLocalIntake(state)
	cloned := state.clone()
	o.snapshotDispatchModes(ctx, &cloned)
	o.snapshotNativeAdmission(&cloned)
	if observer, ok := o.scheduling.(nativeAdmissionObserver); ok {
		observer.ObserveNativeAdmission(o.cfg.Project.ID, *cloned.nativeAdmission)
	}
	o.publishRuntimeSnapshot(&runtimeState{
		WorkAttempts: cloned.WorkAttempts,
		Running:      cloned.Running,
		Claimed:      cloned.Claimed,
	})
	o.latestState.Store(&cloned)
	if o.initialStateReady != nil {
		o.initialStatePublished.Do(func() { close(o.initialStateReady) })
	}
}

func (o *Orchestrator) publishRuntimeState(state *State) {
	if o == nil || state == nil {
		return
	}
	o.publishRuntimeSnapshot(&runtimeState{
		WorkAttempts: cloneTelemetryWorkAttempts(state.WorkAttempts),
		Running:      cloneRunning(state.Running),
		Claimed:      cloneClaimed(state.Claimed),
	})
}

func (o *Orchestrator) publishRuntimeSnapshot(runtime *runtimeState) {
	terminalAttempts := make(map[int64]struct{})
	for _, attempt := range runtime.WorkAttempts {
		if attempt.Status == string(store.WorkAttemptStatusTerminal) && attempt.AttemptID > 0 {
			terminalAttempts[attempt.AttemptID] = struct{}{}
		}
	}
	for issueID, running := range runtime.Running {
		if _, terminal := terminalAttempts[running.WorkAttemptID]; terminal {
			delete(runtime.Running, issueID)
		}
	}
	o.latestRuntimeState.Store(runtime)
}

func (o *Orchestrator) Drain(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	o.BeginDrain()
	if err := o.WaitForDispatchQuiesced(ctx); err != nil {
		return err
	}

	request := drainRequest{
		at:    time.Now().UTC(),
		reply: make(chan struct{}, 1),
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-o.done:
		return ErrStopped
	case o.drainRequests <- request:
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-o.done:
		return ErrStopped
	case <-request.reply:
		return nil
	}
}

func (o *Orchestrator) ForceQuit(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	o.BeginDrain()
	if err := o.WaitForDispatchQuiesced(ctx); err != nil {
		return err
	}

	request := forceRequest{
		ctx:   ctx,
		at:    time.Now().UTC(),
		reply: make(chan error, 1),
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-o.done:
		return ErrStopped
	case o.forceRequests <- request:
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-o.done:
		return ErrStopped
	case err := <-request.reply:
		return err
	}
}

func (o *Orchestrator) InterruptRunning(ctx context.Context, reason string) error {
	if o == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	request := interruptRequest{
		reason: firstNonBlank(reason, "orchestrator.interrupt_running"),
		reply:  make(chan struct{}, 1),
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-o.done:
		return ErrStopped
	case o.interruptRequests <- request:
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-o.done:
		return ErrStopped
	case <-request.reply:
		return nil
	}
}

func (o *Orchestrator) cancelValidatorRuns(reason string) {
	o.validatorMu.Lock()
	cancels := make([]func(), 0, len(o.validatorRuns))
	for key, running := range o.validatorRuns {
		if running.stop != nil {
			stop := running.stop
			cancels = append(cancels, func() { stop(runpkg.NewCancellationCause(context.Canceled, reason)) })
		} else if running.cancel != nil {
			cancels = append(cancels, running.cancel)
		}
		running.cancel = nil
		running.stop = nil
		o.validatorRuns[key] = running
	}
	o.validatorMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (o *Orchestrator) BeginDrain() {
	if o == nil {
		return
	}

	o.dispatchLifecycleMu.Lock()
	done := o.dispatchDoneLocked()
	select {
	case <-done:
		o.dispatchLifecycleMu.Unlock()
		return
	default:
		close(done)
	}
	o.dispatchLifecycleMu.Unlock()
	if o.globalDispatchGate != nil {
		o.globalDispatchGate.MarkIdle(scheduler.ProjectCandidate{ID: o.projectID})
	}
}

func (o *Orchestrator) dispatchDoneLocked() chan struct{} {
	if o.dispatchDone == nil {
		o.dispatchDone = make(chan struct{})
	}
	return o.dispatchDone
}

func (o *Orchestrator) beginDispatchDiscovery(ctx context.Context) (context.Context, context.CancelFunc) {
	o.dispatchLifecycleMu.Lock()
	done := o.dispatchDoneLocked()
	o.dispatchLifecycleMu.Unlock()
	discoveryCtx, cancel := context.WithCancel(ctx)
	select {
	case <-done:
		cancel()
	default:
		go func() {
			select {
			case <-done:
				cancel()
			case <-discoveryCtx.Done():
			}
		}()
	}
	return discoveryCtx, cancel
}

func (o *Orchestrator) WaitForDispatchQuiesced(ctx context.Context) error {
	if o == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	o.dispatchLifecycleMu.Lock()
	done := o.dispatchStartsDone
	o.dispatchLifecycleMu.Unlock()
	if done == nil {
		return nil
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return nil
	}
}

func (o *Orchestrator) beginDispatchStart() bool {
	o.dispatchLifecycleMu.Lock()
	defer o.dispatchLifecycleMu.Unlock()
	select {
	case <-o.dispatchDone:
		return false
	default:
	}
	if o.dispatchStarts == 0 {
		o.dispatchStartsDone = make(chan struct{})
	}
	o.dispatchStarts++
	return true
}

func (o *Orchestrator) finishDispatchStart() {
	o.dispatchLifecycleMu.Lock()
	defer o.dispatchLifecycleMu.Unlock()
	o.dispatchStarts--
	if o.dispatchStarts == 0 {
		close(o.dispatchStartsDone)
		o.dispatchStartsDone = nil
	}
}

func (o *Orchestrator) dispatchQuiesced() bool {
	if o == nil {
		return true
	}
	o.dispatchLifecycleMu.Lock()
	defer o.dispatchLifecycleMu.Unlock()
	select {
	case <-o.dispatchDone:
		return true
	default:
		return false
	}
}

func (o *Orchestrator) applyRuntimeUpdate(state *State, update RuntimeUpdate, ticker *time.Ticker) {
	cfg := normalizeConfig(update.Config)
	previousCfg := o.cfg
	cfg.IssueContractRolloutAt = previousCfg.IssueContractRolloutAt
	if o.cfg.Claiming.OwnershipMode != cfg.Claiming.OwnershipMode ||
		o.cfg.Claiming.AssigneeRequired != cfg.Claiming.AssigneeRequired {
		o.ownershipStartupLogged = false
	}
	if update.Connector != nil {
		o.connector = update.Connector
	}
	o.setLocalIntakeDisabled(cfg.LocalIntakeDisabled)
	o.cfg = cfg
	now := time.Now
	if o.now != nil {
		now = o.now
	}
	updatedAt := now()
	o.heartbeats.configure(cfg, o.connector, o.workAttempts)
	if update.ReplaceRelease {
		o.release = update.Release
		if update.Release == nil {
			state.Release = releasepkg.Status{}
		}
	}
	o.supervisor.UpdateConfig(runpkg.SupervisorConfig{
		MaxRetryBackoff:       cfg.MaxRetryBackoff,
		FailureRetryBaseDelay: cfg.FailureRetryBaseDelay,
		OverloadRetryDelay:    cfg.OverloadRetryDelay,
	})
	state.PollInterval = cfg.PollInterval
	state.RefreshFailureThreshold = cfg.RefreshFailureThreshold
	state.MaxConcurrentAgents = cfg.MaxConcurrentAgents
	state.BillingMode = cfg.BillingMode
	state.RateWindowPacing = cfg.RateWindowPacing
	state.StrandedActiveThreshold = cfg.StrandedActiveThreshold
	state.DispatchStallThreshold = cfg.DispatchStallThreshold
	o.updateHostPressure(state, func(shared *State) {
		refreshCachedHostPressure(shared, previousCfg, cfg, updatedAt)
	})
	state.AutoPromoteQuietDuration = cfg.AutoPromote.QuietDuration
	state.AutoPromote = cloneAutoPromoteConfig(cfg.AutoPromote)
	state.ActiveStates = append([]string(nil), cfg.ActiveStates...)
	state.TerminalStates = append([]string(nil), cfg.TerminalStates...)
	state.StopRunTargetState = cfg.StopRunTargetState
	state.PrioritizeUnblockers = cfg.PrioritizeUnblockers
	state.Instance = instanceSnapshot(cfg)
	state.Authorization = cloneSelector(cfg.Authorization)
	state.SelectorContext = cfg.SelectorContext
	if !state.LastRefreshAt.IsZero() && cfg.PollInterval > 0 {
		state.NextRefreshAt = state.LastRefreshAt.Add(cfg.PollInterval)
	}
	ticker.Reset(cfg.PollInterval)
}

func (o *Orchestrator) startDrain(state *State, now time.Time) {
	if state == nil {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if !state.Draining {
		state.Draining = true
		state.DrainStartedAt = now
		recordStateEvent(state, telemetry.ActivityEvent{
			At:      now,
			Event:   "shutdown_drain_started",
			Message: "shutdown drain started",
		})
	}
	o.markGlobalProjectIdle()
}

func (o *Orchestrator) forceQuit(ctx context.Context, state *State, now time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if state == nil {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	state.Draining = true
	if state.DrainStartedAt.IsZero() {
		state.DrainStartedAt = now
	}
	recordStateEvent(state, telemetry.ActivityEvent{
		At:      now,
		Event:   "shutdown_force_requested",
		Message: "shutdown force requested",
	})

	var err error
	for _, issueID := range sortedKeys(state.Running) {
		o.cancelRunning(state, issueID, "orchestrator.force_quit")
		o.heartbeats.remove(issueID)
		err = errors.Join(err, o.abandonClaim(ctx, issueID))
		delete(state.Running, issueID)
		delete(state.Claimed, issueID)
		delete(state.Retry, issueID)
		delete(state.BudgetRefusals, issueID)
		delete(state.PriorAttempts, issueID)
	}
	o.markGlobalProjectIdle()
	return err
}

func (o *Orchestrator) abandonClaim(ctx context.Context, issueID string) error {
	return o.abandonClaimWithReason(ctx, issueID, "orchestrator_release")
}

func (o *Orchestrator) abandonClaimWithReason(ctx context.Context, issueID string, reason string) error {
	if o.scheduling != nil {
		err := o.scheduling.ReleaseClaim(ctx, issueID, firstNonBlank(reason, "orchestrator_release"))
		if claimReleaseSettled(err) {
			o.heartbeats.remove(issueID)
		}
		return err
	}
	o.heartbeats.remove(issueID)
	return nil
}

const maxPendingClaimReleaseRetriesPerTick = 4

func claimReleaseSettled(err error) bool {
	if err == nil || errors.Is(err, runpkg.ErrExecutionAuthorityUnavailable) || errors.Is(err, ErrSchedulingClaimLost) {
		return true
	}
	var rejection interface{ CompletionRejected() }
	if errors.As(err, &rejection) {
		return true
	}
	var statusErr interface{ HTTPStatusCode() int }
	if errors.As(err, &statusErr) {
		code := statusErr.HTTPStatusCode()
		if code >= http.StatusBadRequest && code < http.StatusInternalServerError && code != http.StatusRequestTimeout && code != http.StatusConflict && code != http.StatusTooManyRequests {
			return true
		}
	}
	return false
}

func (o *Orchestrator) activeSchedulingExecution(issueID string) (runpkg.Execution, bool) {
	if source, ok := o.scheduling.(interface{ ActiveRunExecution(string) runpkg.Execution }); ok {
		return source.ActiveRunExecution(issueID), true
	}
	if source, ok := o.scheduling.(interface{ RunExecution(string) runpkg.Execution }); ok {
		return source.RunExecution(issueID), true
	}
	return nil, false
}

func (o *Orchestrator) abandonExecutionClaimWithReason(ctx context.Context, issueID string, reason string, execution runpkg.Execution) error {
	if execution == nil {
		return o.abandonClaimWithReason(ctx, issueID, reason)
	}
	active, hasExec := o.activeSchedulingExecution(issueID)
	if hasExec && active == execution {
		return o.abandonClaimWithReason(ctx, issueID, reason)
	}
	if hasExec && active != nil && active != execution {
		return nil
	}
	if releaser, ok := execution.(interface {
		ReleaseStaleClaim(context.Context, string) error
	}); ok {
		err := releaser.ReleaseStaleClaim(ctx, firstNonBlank(reason, "orchestrator_release"))
		if claimReleaseSettled(err) {
			o.heartbeats.remove(issueID)
		}
		return err
	}
	return nil
}

func (o *Orchestrator) retainPendingClaimRelease(state *State, issue connector.Issue, issueID string, reason string) {
	o.retainPendingExecutionClaimRelease(state, issue, issueID, reason, nil, false)
}

func (o *Orchestrator) retainPendingExecutionClaimRelease(state *State, issue connector.Issue, issueID string, reason string, execution runpkg.Execution, unretired bool) {
	o.heartbeats.remove(issueID)
	if state == nil || strings.TrimSpace(issueID) == "" {
		return
	}
	if state.pendingClaimReleases == nil {
		state.pendingClaimReleases = map[string]pendingClaimRelease{}
	}
	existing := state.pendingClaimReleases[issueID]
	if strings.TrimSpace(issue.ID) == "" {
		issue = existing.Issue
	}
	if execution == nil {
		execution = existing.Execution
	}
	if !unretired && existing.Unretired && (execution == nil || execution == existing.Execution) {
		unretired = true
	}
	state.pendingClaimReleases[issueID] = pendingClaimRelease{
		Issue:     cloneIssue(issue),
		Reason:    firstNonBlank(reason, existing.Reason, "orchestrator_release"),
		Execution: execution,
		Unretired: unretired,
	}
}

func (o *Orchestrator) releaseClaimWithRetry(ctx context.Context, state *State, issue connector.Issue, issueID string, reason string) error {
	return o.releaseExecutionClaimWithRetry(ctx, state, issue, issueID, reason, nil)
}

func (o *Orchestrator) releaseExecutionClaimWithRetry(ctx context.Context, state *State, issue connector.Issue, issueID string, reason string, execution runpkg.Execution) error {
	if state != nil {
		delete(state.Claimed, issueID)
	}
	err := o.abandonExecutionClaimWithReason(ctx, issueID, reason, execution)
	if claimReleaseSettled(err) {
		if state != nil {
			delete(state.pendingClaimReleases, issueID)
		}
		return err
	}
	o.retainPendingExecutionClaimRelease(state, issue, issueID, reason, execution, false)
	return err
}

func (o *Orchestrator) retryPendingClaimReleases(ctx context.Context, state *State, now time.Time) {
	if state == nil || len(state.pendingClaimReleases) == 0 {
		return
	}
	keys := sortedKeys(state.pendingClaimReleases)
	start := 0
	if state.pendingClaimReleaseCursor != "" {
		for index, key := range keys {
			if key > state.pendingClaimReleaseCursor {
				start = index
				break
			}
		}
	}
	attempted := 0
	for offset := range keys {
		if ctx.Err() != nil || attempted >= maxPendingClaimReleaseRetriesPerTick {
			return
		}
		issueID := keys[(start+offset)%len(keys)]
		pending, ok := state.pendingClaimReleases[issueID]
		if !ok {
			continue
		}
		if _, claimed := state.Claimed[issueID]; claimed {
			continue
		}
		if _, running := state.Running[issueID]; running {
			continue
		}
		if _, deferred := state.deferredCompletions[issueID]; deferred {
			continue
		}
		attempted++
		state.pendingClaimReleaseCursor = issueID
		if pending.Unretired {
			if pending.Execution == nil {
				continue
			}
			if active, hasExec := o.activeSchedulingExecution(issueID); hasExec && active != nil && active != pending.Execution {
				delete(state.pendingClaimReleases, issueID)
				continue
			}
			reaper, ok := pending.Execution.(interface {
				RetireProvider(context.Context) (bool, error)
			})
			if !ok {
				continue
			}
			retired, retireErr := reaper.RetireProvider(ctx)
			if retireErr != nil {
				if o.logger != nil {
					o.logger.Warn("pending unretired provider check failed", "issue_id", issueID, "identifier", pending.Issue.Identifier, "error", retireErr)
				}
				continue
			}
			if !retired {
				continue
			}
			pending.Unretired = false
			state.pendingClaimReleases[issueID] = pending
		}
		err := o.abandonExecutionClaimWithReason(ctx, issueID, pending.Reason, pending.Execution)
		if claimReleaseSettled(err) {
			delete(state.pendingClaimReleases, issueID)
			if o.logger != nil {
				o.logger.Info("pending claim release settled", "issue_id", issueID, "identifier", pending.Issue.Identifier)
			}
			continue
		}
		if o.logger != nil {
			o.logger.Warn("pending claim release retry failed", "issue_id", issueID, "identifier", pending.Issue.Identifier, "error", err)
		}
		recordStateEvent(state, telemetry.ActivityEvent{
			At:      now,
			Event:   "claim_release_retry_failed",
			Message: "pending claim lease release retry failed for " + issueLabel(pending.Issue) + ": " + err.Error(),
		})
		if errors.Is(err, context.DeadlineExceeded) {
			return
		}
	}
}

func (o *Orchestrator) releaseShutdownClaims(ctx context.Context, state *State) {
	claims := make(map[string]struct{}, state.UnsettledWork())
	for issueID := range state.Claimed {
		claims[issueID] = struct{}{}
	}
	for issueID := range state.deferredCompletions {
		claims[issueID] = struct{}{}
	}
	for issueID := range state.pendingClaimReleases {
		claims[issueID] = struct{}{}
	}
	for issueID := range state.Running {
		claims[issueID] = struct{}{}
		cancelRunning(state, issueID, "orchestrator.shutdown")
	}
	for issueID, running := range state.Running {
		if running.done == nil {
			continue
		}
		<-running.done
		o.heartbeats.remove(issueID)
	}
	o.supervisor.Wait()
	o.releaseRunningSlots(state)
	o.validatorWG.Wait()
	o.securityAuditWG.Wait()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), heartbeatOperationTimeout)
	defer cancel()
	for issueID := range claims {
		reason := ""
		var execution runpkg.Execution
		if pending, ok := state.pendingClaimReleases[issueID]; ok {
			active, hasExec := o.activeSchedulingExecution(issueID)
			stalePending := hasExec && active != nil && pending.Execution != nil && active != pending.Execution
			if !stalePending {
				reason = pending.Reason
				execution = pending.Execution
				if pending.Unretired {
					reaper, ok := execution.(interface {
						RetireProvider(context.Context) (bool, error)
					})
					if !ok {
						continue
					}
					retired, err := reaper.RetireProvider(ctx)
					if err != nil || !retired {
						continue
					}
				}
			}
		}
		if err := o.abandonExecutionClaimWithReason(ctx, issueID, reason, execution); err != nil {
			o.logger.Warn("release shutdown claim failed", "issue_id", issueID, "error", err)
		}
	}
}

func (o *Orchestrator) cleanupDrainedRun(ctx context.Context, state *State, issueID string) {
	if err := o.releaseClaimWithRetry(ctx, state, state.Claimed[issueID].Issue, issueID, "orchestrator_release"); err != nil && o.logger != nil {
		o.logger.Warn("abandon completed drain claim failed", "issue_id", issueID, "error", err)
	}
	delete(state.Retry, issueID)
	delete(state.BudgetRefusals, issueID)
	delete(state.PriorAttempts, issueID)

}
