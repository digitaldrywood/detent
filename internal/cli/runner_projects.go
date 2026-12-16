package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/onboarding"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/requirements"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	commandshell "github.com/digitaldrywood/detent/internal/shell"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type runnerProjects struct {
	mu                   sync.Mutex
	client               *hubclient.Client
	cfg                  globalconfig.Config
	setup                *project.RunnerSetup
	logger               *slog.Logger
	checks               map[string]runnerauth.LocalChecks
	problems             map[string]runnerauth.Problem
	requirementProblems  map[string][]runnerauth.Problem
	requirementsEval     *requirements.Evaluator
	lastRefresh          time.Time
	lastIdentity         runnerauth.Identity
	lastRetention        workspace.RetentionTotals
	membershipGen        uint64
	retentionMembership  *runnerRetentionMembership
	knownProjectWorkdirs map[string]string
	apply                func(context.Context, globalconfig.Config) error
	runtime              func() globalconfig.Config
	checkout             func(context.Context, globalconfig.Project, string) error
	preparing            map[string]*runnerProjectPreparation
	observed             map[string]time.Time
	progress             map[string]onboarding.Progress
	inspect              func(context.Context, globalconfig.Config, string, ...func(runnerauth.LocalChecks)) runnerauth.LocalChecks
}

type runnerRetentionMembership struct {
	workdirs        map[string]struct{}
	projectIDs      map[string]struct{}
	projectWorkdirs map[string]string
}

const (
	runnerReadinessRecheck      = 30 * time.Second
	requirementEvaluationBudget = 5 * time.Second
)

func runnerProjectObservationDue(previous runnerauth.LocalChecks, reported bool, observedAt, now time.Time) (prepare, observe bool) {
	if !reported || previous.Checkout != "passed" || previous.Setup != "passed" {
		return true, false
	}
	return false, now.Sub(observedAt) >= runnerReadinessRecheck
}

type runnerProjectPreparation struct {
	mu       sync.Mutex
	snapshot runnerauth.LocalChecks
	selected globalconfig.Project
	cancel   context.CancelFunc
	done     chan struct{}
	checks   runnerauth.LocalChecks
	err      error
}

func (p *runnerProjects) prepare(ctx context.Context, name string) error {
	p.mu.Lock()
	p.syncRuntimeLocked()
	cfg := p.cfg
	p.mu.Unlock()
	return p.prepareConfiguration(ctx, cfg, name)
}

func (p *runnerProjects) providerConfiguration() globalconfig.Config {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.syncRuntimeLocked()
	return p.cfg
}

func (p *runnerProjects) reportedProblems() []runnerauth.Problem {
	p.mu.Lock()
	defer p.mu.Unlock()
	base := make([]runnerauth.Problem, 0, len(p.problems))
	for _, problem := range p.problems {
		base = append(base, problem)
	}
	base = runnerauth.MergeProblems(nil, base, time.Now())
	if len(base) >= runnerauth.MaxReportedProblems {
		return base[:runnerauth.MaxReportedProblems]
	}
	var reqProblems []runnerauth.Problem
	for _, projectProblems := range p.requirementProblems {
		reqProblems = append(reqProblems, projectProblems...)
	}
	reqProblems = runnerauth.MergeProblems(nil, reqProblems, time.Now())
	remaining := runnerauth.MaxReportedProblems - len(base)
	if len(reqProblems) > remaining {
		reqProblems = reqProblems[:remaining]
	}
	return append(base, reqProblems...)
}

func (p *runnerProjects) projectRequirementsBlocked(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requirementProblems[name]) > 0 {
		return true
	}
	for local, nativeID := range p.cfg.Client.NativeProjects {
		if nativeID == name && len(p.requirementProblems[local]) > 0 {
			return true
		}
	}
	return false
}

func (p *runnerProjects) requirementsEvaluator() requirements.Evaluator {
	p.mu.Lock()
	eval := p.requirementsEval
	p.mu.Unlock()
	if eval != nil {
		return *eval
	}
	return requirements.Evaluator{}
}

func (p *runnerProjects) evaluateRequirements(ctx context.Context, cfg globalconfig.Config) {
	baseEval := p.requirementsEvaluator()
	type lookPathResult struct {
		path string
		err  error
	}
	type versionResult struct {
		out string
		err error
	}
	lookPathCache := make(map[string]lookPathResult)
	versionCache := make(map[string]versionResult)
	lookPathFn := baseEval.LookPath
	if lookPathFn == nil {
		lookPathFn = exec.LookPath
	}
	eval := baseEval
	eval.LookPath = func(file string) (string, error) {
		if cached, ok := lookPathCache[file]; ok {
			return cached.path, cached.err
		}
		path, err := lookPathFn(file)
		lookPathCache[file] = lookPathResult{path: path, err: err}
		return path, err
	}
	runVersionFn := baseEval.RunVersion
	if runVersionFn == nil {
		runVersionFn = requirements.RunVersionCommand
	}
	eval.RunVersion = func(runCtx context.Context, binaryPath string, args ...string) (string, error) {
		key := binaryPath + "\x00" + strings.Join(args, "\x00")
		if cached, ok := versionCache[key]; ok {
			return cached.out, cached.err
		}
		out, err := runVersionFn(runCtx, binaryPath, args...)
		if runCtx.Err() == nil {
			versionCache[key] = versionResult{out: out, err: err}
		}
		return out, err
	}

	evalCtx, cancel := context.WithTimeout(ctx, requirementEvaluationBudget)
	defer cancel()

	p.mu.Lock()
	previous := maps.Clone(p.requirementProblems)
	p.mu.Unlock()

	managerProjects := project.ManagerConfigFromGlobal(cfg).Projects
	next := make(map[string][]runnerauth.Problem, len(managerProjects))
	for _, selected := range managerProjects {
		if evalCtx.Err() != nil {
			if prev := previous[selected.ID]; len(prev) > 0 {
				next[selected.ID] = prev
			}
			continue
		}
		if !runnerCheckoutReady(evalCtx, selected) {
			if evalCtx.Err() != nil {
				if prev := previous[selected.ID]; len(prev) > 0 {
					next[selected.ID] = prev
				}
			}
			continue
		}
		workflow, err := project.LoadWorkflowContext(evalCtx, selected)
		if err != nil {
			if evalCtx.Err() != nil {
				if prev := previous[selected.ID]; len(prev) > 0 {
					next[selected.ID] = prev
				}
			}
			continue
		}
		projectID := firstNonBlankString(cfg.Client.NativeProjects[selected.ID], selected.ID)
		problems := eval.Evaluate(evalCtx, projectID, workflow.Config.Requirements)
		if evalCtx.Err() != nil {
			if prev := previous[selected.ID]; len(prev) > 0 {
				next[selected.ID] = prev
			}
			continue
		}
		if len(problems) > 0 {
			next[selected.ID] = problems
		}
	}
	p.mu.Lock()
	p.requirementProblems = next
	p.mu.Unlock()
}

func (p *runnerProjects) evaluateProjectRequirements(ctx context.Context, cfg globalconfig.Config, name string) {
	eval := p.requirementsEvaluator()
	for _, selected := range project.ManagerConfigFromGlobal(cfg).Projects {
		if selected.ID != name {
			continue
		}
		if !runnerCheckoutReady(ctx, selected) {
			return
		}
		workflow, err := project.LoadWorkflowContext(ctx, selected)
		if err != nil {
			return
		}
		projectID := firstNonBlankString(cfg.Client.NativeProjects[selected.ID], selected.ID)
		problems := eval.Evaluate(ctx, projectID, workflow.Config.Requirements)
		p.mu.Lock()
		if len(problems) == 0 {
			delete(p.requirementProblems, name)
		} else {
			if p.requirementProblems == nil {
				p.requirementProblems = make(map[string][]runnerauth.Problem)
			}
			p.requirementProblems[name] = problems
		}
		p.mu.Unlock()
		return
	}
}

func (p *runnerProjects) recordSetupProblem(name string, checks runnerauth.LocalChecks, err error) {
	delete(p.problems, name)
	if err == nil {
		return
	}
	code := "settings_invalid"
	if runnerauth.IsHubConnectivityError(err) {
		code = "hub_connectivity_degraded"
	}
	problem := runnerauth.NewProblem(code)
	problem.ProjectID = p.cfg.Client.NativeProjects[name]
	problem.Subject = "checkout"
	problem.ErrorOutput = err.Error()
	problem.ReportedAt = time.Now()
	if checks.CheckoutMessage != "" {
		problem.Message, problem.FixHint = checks.CheckoutMessage, checks.CheckoutFix
	}
	if checks.ConfigurationMessage != "" {
		problem.Message = checks.ConfigurationMessage
	}
	if checks.ConfigurationFix != "" {
		problem.FixHint = checks.ConfigurationFix
	}
	if p.problems == nil {
		p.problems = make(map[string]runnerauth.Problem)
	}
	p.problems[name] = runnerauth.SanitizeProblem(problem)
	p.logger.Warn("prepare assigned runner project failed", "project", name, "attribution", "instance", "error", err)
}

func (p *runnerProjects) prepareConfiguration(ctx context.Context, cfg globalconfig.Config, name string) error {
	for _, selected := range project.ManagerConfigFromGlobal(cfg).Projects {
		if selected.ID != name {
			continue
		}
		if !runnerCheckoutReady(ctx, selected) {
			native, err := p.client.Native(tracker.OrganizationID(cfg.Client.OrganizationID), tracker.ProjectID(cfg.Client.NativeProjects[name]))
			if err != nil {
				return err
			}
			definition, err := native.Project(ctx)
			if err != nil {
				return err
			}
			clone := p.checkout
			if clone == nil {
				clone = prepareRunnerCheckout
			}
			cloneURL := definition.CloneURL
			if cloneURL == "" && definition.Repository != "" {
				cloneURL = "https://github.com/" + definition.Repository + ".git"
			}
			if err := clone(ctx, selected, cloneURL); err != nil {
				return err
			}
		}
		if id := cfg.Client.NativeProjects[name]; id != "" {
			selected.ID = id
		}
		if err := p.setup.Prepare(ctx, selected); err != nil {
			return err
		}
		p.evaluateProjectRequirements(ctx, cfg, name)
		return nil
	}
	return fmt.Errorf("runner project checkout %s is unavailable", name)
}

func (p *runnerProjects) startPreparation(ctx context.Context, cfg globalconfig.Config, selected globalconfig.Project, refreshCheckout bool) *runnerProjectPreparation {
	ctx, cancel := context.WithCancel(ctx)
	run := &runnerProjectPreparation{selected: selected, cancel: cancel, done: make(chan struct{})}
	progress := p.progress[selected.ID]
	emit := func(checks runnerauth.LocalChecks) {
		run.mu.Lock()
		run.snapshot = checks
		run.mu.Unlock()
	}
	inspect := p.inspect
	if inspect == nil {
		inspect = runnerProjectLocalChecks
	}
	go func() {
		defer close(run.done)
		defer cancel()
		run.checks = runnerauth.LocalChecks{Checkout: "running", Configuration: "pending", Doctor: "pending", Provider: "pending", Setup: "pending"}
		emit(run.checks)
		defer func() {
			if run.err != nil {
				run.checks.Setup = "failed"
				if run.checks.Checkout == "running" {
					run.checks.Checkout = "failed"
					run.checks.CheckoutAt = time.Now().UTC()
				}
				if run.checks.Configuration == "running" {
					run.checks.Configuration = "failed"
					run.checks.ConfigurationAt = time.Now().UTC()
				}
			}
			emit(run.checks)
		}()
		clone := p.checkout
		if clone == nil {
			clone = prepareRunnerCheckout
		}
		native, err := p.client.Native(tracker.OrganizationID(cfg.Client.OrganizationID), tracker.ProjectID(cfg.Client.NativeProjects[selected.ID]))
		if err != nil {
			run.err = err
			return
		}
		definition, err := native.Project(ctx)
		if err != nil {
			run.err = err
			return
		}
		cloneURL := definition.CloneURL
		if cloneURL == "" && definition.Repository != "" {
			cloneURL = "https://github.com/" + definition.Repository + ".git"
		}
		if _, err := os.Stat(filepath.Join(selected.Workdir, ".git")); err != nil {
			run.err = clone(ctx, selected, cloneURL)
		}
		if run.err == nil && refreshCheckout {
			run.err = refreshRunnerCheckout(ctx, selected)
		}
		if run.err != nil {
			run.checks.Checkout, run.checks.Setup = "failed", "failed"
			var checkoutErr *runnerCheckoutError
			if errors.As(run.err, &checkoutErr) {
				run.checks.CheckoutMessage, run.checks.CheckoutFix = checkoutErr.guidance(), checkoutErr.fix
			}
			return
		}
		run.checks.Checkout, run.checks.CheckoutAt = "passed", time.Now().UTC()
		run.checks.Configuration = "running"
		emit(run.checks)
		verification := selected
		if progress.Repository == "generate" {
			verification.WorkflowRef = ""
			run.err = createRunnerStarterFiles(verification, definition.Repository)
			if run.err != nil {
				run.checks.Configuration = "failed"
				run.checks.Setup = "failed"
				return
			}
		}
		cfg.Projects = []globalconfig.Project{verification}
		setupProject := project.ManagerConfigFromGlobal(cfg).Projects[0]
		_, run.err = project.LoadWorkflowContext(ctx, setupProject)
		if run.err == nil {
			if id := cfg.Client.NativeProjects[selected.ID]; id != "" {
				setupProject.ID = id
			}
			run.err = p.setup.Prepare(ctx, setupProject)
			if run.err != nil {
				run.checks.Configuration = "passed"
				run.checks.ConfigurationAt = time.Now().UTC()
				run.checks.Doctor, run.checks.DoctorAt = "failed", time.Now().UTC()
				run.checks.Setup = "failed"
				return
			}
		}
		setup := "pending"
		if run.err == nil {
			setup = "passed"
		}
		run.checks = inspect(ctx, cfg, selected.ID, func(checks runnerauth.LocalChecks) { checks.Setup = setup; emit(checks) })
		run.checks.Setup = setup
		if run.checks.Configuration != "passed" || run.err != nil {
			return
		}
		var descriptor policy.Descriptor
		_, _, descriptor, run.err = resolveRunnerProjectPolicy(ctx, cfg, selected.ID)
		if run.err == nil {
			run.err = native.ReportObservedPolicy(ctx, descriptor)
		}
		if run.err != nil {
			run.checks.Setup = "failed"
		}
	}()
	return run
}

func (p *runnerProjects) refresh(ctx context.Context, scheduler *hubclient.Scheduler) error {
	p.mu.Lock()
	locked := true
	defer func() {
		if locked {
			p.mu.Unlock()
		}
	}()
	if !p.lastRefresh.IsZero() && time.Now().Before(p.lastRefresh.Add(p.cfg.Client.HeartbeatInterval())) {
		return nil
	}
	p.lastRefresh = time.Now()
	if p.cfg.Client.IdentityFile == "" {
		p.syncRuntimeLocked()
		cfg := p.cfg
		previous := maps.Clone(p.checks)
		p.mu.Unlock()
		locked = false
		p.evaluateRequirements(ctx, cfg)
		return p.refreshTokenProjectChecks(ctx, scheduler, cfg, previous)
	}
	for _, id := range p.cfg.Client.NativeProjects {
		native, err := p.client.Native(tracker.OrganizationID(p.cfg.Client.OrganizationID), tracker.ProjectID(id))
		if err != nil {
			return err
		}
		supported, err := native.HubFeature(ctx, tracker.NativeProjectCheckoutCapability)
		if err != nil {
			return err
		}
		if !supported {
			cfg := p.cfg
			p.mu.Unlock()
			locked = false
			p.evaluateRequirements(ctx, cfg)
			return nil
		}
		break
	}
	identity, err := p.client.RunnerIdentity(ctx)
	if err != nil {
		return err
	}
	identityChanged := !slices.Equal(p.lastIdentity.ProjectIDs, identity.ProjectIDs)
	p.lastIdentity = identity
	needsApply := p.syncRuntimeLocked()
	before := p.cfg
	p.recordProjectWorkdirsLocked(before)
	resolved, err := runnerProjectsForIdentity(ctx, p.cfg, p.client, identity, false, false)
	if err != nil {
		return err
	}
	p.cfg = resolved
	changed := needsApply || !reflect.DeepEqual(before, p.cfg)
	preparingChanged := false
	if p.preparing == nil {
		p.preparing = make(map[string]*runnerProjectPreparation)
	}
	for name, run := range p.preparing {
		if !slices.ContainsFunc(p.cfg.Projects, func(selected globalconfig.Project) bool { return reflect.DeepEqual(selected, run.selected) }) {
			run.cancel()
			select {
			case <-run.done:
				delete(p.preparing, name)
				preparingChanged = true
			default:
			}
			delete(p.checks, name)
			delete(p.problems, name)
			delete(p.requirementProblems, name)
			delete(p.observed, name)
			delete(p.progress, name)
		}
	}
	for name := range p.checks {
		if _, allowed := p.cfg.Client.NativeProjects[name]; !allowed {
			delete(p.checks, name)
			delete(p.problems, name)
			delete(p.requirementProblems, name)
			delete(p.observed, name)
			delete(p.progress, name)
		}
	}
	for _, selected := range p.cfg.Projects {
		previous, reported := p.checks[selected.ID]
		requested := false
		native, err := p.client.Native(identity.OrganizationID, tracker.ProjectID(p.cfg.Client.NativeProjects[selected.ID]))
		if err != nil {
			return err
		}
		supported, err := native.HubFeature(ctx, tracker.NativeLocalChecksCapability)
		if err != nil {
			return err
		}
		if supported {
			progress, err := native.SetupProgress(ctx)
			if err != nil {
				return err
			}
			if p.progress == nil {
				p.progress = make(map[string]onboarding.Progress)
			}
			requested = progress.Revision != p.progress[selected.ID].Revision
			if p.preparing[selected.ID] == nil {
				p.progress[selected.ID] = progress
			}
		}
		run := p.preparing[selected.ID]
		if run != nil && !reflect.DeepEqual(run.selected, selected) {
			continue
		}
		if run == nil {
			prepare, observe := runnerProjectObservationDue(previous, reported, p.observed[selected.ID], time.Now())
			if requested {
				prepare = true
			}
			if !prepare && !observe {
				continue
			}
			run = p.startPreparation(ctx, p.cfg, selected, observe || reported && previous.Checkout == "passed")
			p.preparing[selected.ID] = run
			preparingChanged = true
			setup := "pending"
			if previous.Setup == "passed" {
				setup = "passed"
			}
			p.checks[selected.ID] = runnerauth.LocalChecks{Checkout: "running", Configuration: "pending", Setup: setup, Doctor: "pending", Provider: "pending",
				BackendSignIn: previous.BackendSignIn, ProviderAt: previous.ProviderAt}
			continue
		}
		select {
		case <-run.done:
			run.cancel()
			delete(p.preparing, selected.ID)
			preparingChanged = true
			if p.observed == nil {
				p.observed = make(map[string]time.Time)
			}
			p.observed[selected.ID] = time.Now()
			checks := run.checks
			if checks.ProviderAt.IsZero() {
				checks.BackendSignIn = previous.BackendSignIn
				checks.ProviderAt = previous.ProviderAt
			}
			p.checks[selected.ID] = checks
			changed = changed || !reflect.DeepEqual(previous, checks)
			p.recordSetupProblem(selected.ID, run.checks, run.err)
		default:
			run.mu.Lock()
			if run.snapshot.Checkout != "" {
				snapshot := run.snapshot
				if snapshot.ProviderAt.IsZero() {
					snapshot.BackendSignIn = previous.BackendSignIn
					snapshot.ProviderAt = previous.ProviderAt
				}
				if previous.Setup == "passed" && snapshot.Setup == "pending" {
					snapshot.Setup = "passed"
				}
				p.checks[selected.ID] = snapshot
			}
			run.mu.Unlock()
		}
	}
	projects := make(map[string]tracker.ProjectID, len(p.cfg.Client.NativeProjects))
	for name, id := range p.cfg.Client.NativeProjects {
		projects[name] = tracker.ProjectID(id)
	}
	if err := scheduler.SetNativeProjects(identity.OrganizationID, projects, p.checks); err != nil {
		return err
	}
	current := p.cfg
	var registered globalconfig.Config
	if p.runtime != nil {
		registered = p.runtime()
	}
	current.Projects = nil
	for _, selected := range p.cfg.Projects {
		if p.checks[selected.ID].Setup == "passed" {
			current.Projects = append(current.Projects, selected)
			continue
		}
		for _, active := range registered.Projects {
			if active.ID == selected.ID && registered.Client.NativeProjects[active.ID] == p.cfg.Client.NativeProjects[selected.ID] {
				current.Projects = append(current.Projects, active)
				break
			}
		}
	}
	needsMembershipRefresh := changed || preparingChanged || identityChanged || p.retentionMembership == nil
	if needsMembershipRefresh {
		p.invalidateRetentionMembershipLocked()
	}
	evaluatedCfg := p.cfg
	p.mu.Unlock()
	locked = false
	p.evaluateRequirements(ctx, evaluatedCfg)
	if p.runtime != nil {
		projectsChanged := len(registered.Projects) != len(current.Projects) || (len(current.Projects) > 0 && !reflect.DeepEqual(registered.Projects, current.Projects))
		changed = projectsChanged || !maps.Equal(registered.Client.NativeProjects, current.Client.NativeProjects)
		needsMembershipRefresh = needsMembershipRefresh || changed
	}
	if changed && p.apply != nil {
		if err := p.apply(ctx, current); err != nil {
			return err
		}
		p.invalidateRetentionMembership()
	}
	if needsMembershipRefresh {
		p.refreshRetentionMembership(scheduler)
	}
	if needsMembershipRefresh || len(current.Projects) == 0 {
		p.reclaimDetachedCheckouts(ctx, scheduler)
	}
	return nil
}

func (p *runnerProjects) recordProjectWorkdirsLocked(cfg globalconfig.Config) {
	if p.knownProjectWorkdirs == nil {
		p.knownProjectWorkdirs = make(map[string]string)
	}
	for _, selected := range cfg.Projects {
		if selected.Workdir == "" {
			continue
		}
		if selected.ID != "" {
			p.knownProjectWorkdirs[selected.ID] = selected.Workdir
		}
		if nativeID := cfg.Client.NativeProjects[selected.ID]; nativeID != "" {
			p.knownProjectWorkdirs[nativeID] = selected.Workdir
		}
	}
}

func (p *runnerProjects) invalidateRetentionMembershipLocked() {
	p.membershipGen++
	p.retentionMembership = nil
}

func (p *runnerProjects) invalidateRetentionMembership() {
	p.mu.Lock()
	p.invalidateRetentionMembershipLocked()
	p.mu.Unlock()
}

func (p *runnerProjects) currentRetentionMembership(scheduler *hubclient.Scheduler) *runnerRetentionMembership {
	p.mu.Lock()
	membership := p.retentionMembership
	p.mu.Unlock()
	if membership != nil {
		return membership
	}
	return p.refreshRetentionMembership(scheduler)
}

func (p *runnerProjects) refreshRetentionMembership(scheduler *hubclient.Scheduler) *runnerRetentionMembership {
	for {
		p.mu.Lock()
		gen := p.membershipGen
		rawWorkdirs := make([]string, 0, len(p.cfg.Projects)+len(p.preparing))
		rawProjectWorkdirs := maps.Clone(p.knownProjectWorkdirs)
		if rawProjectWorkdirs == nil {
			rawProjectWorkdirs = make(map[string]string, len(p.cfg.Projects)+len(p.preparing))
		}
		projectIDs := make(map[string]struct{}, len(p.lastIdentity.ProjectIDs)+len(p.cfg.Client.NativeProjects)+len(p.cfg.Projects)+len(p.preparing))
		for _, selected := range p.cfg.Projects {
			if selected.Workdir != "" {
				rawWorkdirs = append(rawWorkdirs, selected.Workdir)
				if selected.ID != "" {
					rawProjectWorkdirs[selected.ID] = selected.Workdir
				}
				if nativeID := p.cfg.Client.NativeProjects[selected.ID]; nativeID != "" {
					rawProjectWorkdirs[nativeID] = selected.Workdir
				}
			}
			if selected.ID != "" {
				projectIDs[selected.ID] = struct{}{}
			}
		}
		for name, id := range p.cfg.Client.NativeProjects {
			if p.client != nil && p.client.Enrollment() != nil {
				if desired := p.client.CurrentProjectConfiguration(tracker.ProjectID(id)); desired != nil && !desired.Registered {
					continue
				}
			}
			if name != "" {
				projectIDs[name] = struct{}{}
			}
			if id != "" {
				projectIDs[id] = struct{}{}
			}
		}
		for name, run := range p.preparing {
			if name != "" {
				projectIDs[name] = struct{}{}
			}
			if run != nil && run.selected.Workdir != "" {
				rawWorkdirs = append(rawWorkdirs, run.selected.Workdir)
				if name != "" {
					rawProjectWorkdirs[name] = run.selected.Workdir
				}
				if nativeID := p.cfg.Client.NativeProjects[name]; nativeID != "" {
					rawProjectWorkdirs[nativeID] = run.selected.Workdir
				}
			}
		}
		identityProjectIDs := slices.Clone(p.lastIdentity.ProjectIDs)
		runtimeFn := p.runtime
		client := p.client
		p.mu.Unlock()

		for _, id := range identityProjectIDs {
			if client != nil && client.Enrollment() != nil {
				if desired := client.CurrentProjectConfiguration(id); desired != nil && !desired.Registered {
					continue
				}
			}
			if id != "" {
				projectIDs[string(id)] = struct{}{}
			}
		}
		if runtimeFn != nil {
			registered := runtimeFn()
			for _, selected := range registered.Projects {
				if selected.Workdir != "" {
					rawWorkdirs = append(rawWorkdirs, selected.Workdir)
					if selected.ID != "" {
						rawProjectWorkdirs[selected.ID] = selected.Workdir
					}
					if nativeID := registered.Client.NativeProjects[selected.ID]; nativeID != "" {
						rawProjectWorkdirs[nativeID] = selected.Workdir
					}
				}
				if selected.ID != "" {
					projectIDs[selected.ID] = struct{}{}
				}
			}
			for name, id := range registered.Client.NativeProjects {
				if client != nil && client.Enrollment() != nil {
					if desired := client.CurrentProjectConfiguration(tracker.ProjectID(id)); desired != nil && !desired.Registered {
						continue
					}
				}
				if name != "" {
					projectIDs[name] = struct{}{}
				}
				if id != "" {
					projectIDs[id] = struct{}{}
				}
			}
		}
		activeClaimProjects := make(map[string]struct{})
		if scheduler != nil {
			for _, claim := range scheduler.ActiveExecutions() {
				if claim.Source != nil {
					if pid := string(claim.Source.NativeClient().ProjectID()); pid != "" {
						activeClaimProjects[pid] = struct{}{}
					}
				}
			}
		}
		workdirs := make(map[string]struct{}, len(rawWorkdirs))
		for _, workdir := range rawWorkdirs {
			if workdir != "" {
				workdirs[canonicalCheckoutPath(workdir)] = struct{}{}
			}
		}
		retainedRawWorkdirs := make(map[string]string, len(rawProjectWorkdirs))
		projectWorkdirs := make(map[string]string, len(rawProjectWorkdirs))
		for pid, workdir := range rawProjectWorkdirs {
			if pid == "" || workdir == "" {
				continue
			}
			_, assigned := projectIDs[pid]
			_, claimed := activeClaimProjects[pid]
			if !assigned && !claimed {
				continue
			}
			retainedRawWorkdirs[pid] = workdir
			projectWorkdirs[pid] = canonicalCheckoutPath(workdir)
		}
		membership := &runnerRetentionMembership{
			workdirs:        workdirs,
			projectIDs:      projectIDs,
			projectWorkdirs: projectWorkdirs,
		}
		p.mu.Lock()
		if p.membershipGen == gen {
			p.knownProjectWorkdirs = retainedRawWorkdirs
			p.retentionMembership = membership
			p.mu.Unlock()
			return membership
		}
		p.mu.Unlock()
	}
}

func (p *runnerProjects) checkoutRetentionScope(scheduler *hubclient.Scheduler) *workspace.ProjectCheckoutRetention {
	p.mu.Lock()
	workspaceRoot := p.cfg.WorkspaceRoot
	client := p.client
	p.mu.Unlock()

	if workspaceRoot == "" {
		return nil
	}
	p.currentRetentionMembership(scheduler)
	return &workspace.ProjectCheckoutRetention{
		WorkspaceRoot: workspaceRoot,
		IsWorkdirActive: func(canonicalWorkdir string) bool {
			membership := p.currentRetentionMembership(scheduler)
			if _, active := membership.workdirs[canonicalWorkdir]; active {
				return true
			}
			if scheduler != nil {
				for _, claim := range scheduler.ActiveExecutions() {
					if claim.Source == nil {
						continue
					}
					if membership.projectWorkdirs[string(claim.Source.NativeClient().ProjectID())] == canonicalWorkdir {
						return true
					}
				}
			}
			return false
		},
		IsProjectActive: func(projectID string) bool {
			if projectID == "" {
				return false
			}
			membership := p.currentRetentionMembership(scheduler)
			if _, active := membership.projectIDs[projectID]; active {
				return true
			}
			if client != nil && client.Enrollment() != nil {
				if desired := client.CurrentProjectConfiguration(tracker.ProjectID(projectID)); desired != nil && desired.Registered {
					return true
				}
			}
			if scheduler != nil {
				for _, claim := range scheduler.ActiveExecutions() {
					if claim.Source != nil && string(claim.Source.NativeClient().ProjectID()) == projectID {
						return true
					}
				}
			}
			return false
		},
	}
}

func (p *runnerProjects) reclaimDetachedCheckouts(ctx context.Context, scheduler *hubclient.Scheduler) {
	scope := p.checkoutRetentionScope(scheduler)
	if scope == nil {
		return
	}
	p.mu.Lock()
	logger := p.logger
	p.mu.Unlock()

	sweepCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	totals, err := workspace.SweepProjectCheckouts(sweepCtx, workspace.RetentionRequest{
		Now:              time.Now().UTC(),
		ProjectCheckouts: scope,
	}, logger)
	if totals.Workdir != "" {
		p.mu.Lock()
		p.lastRetention = totals
		p.mu.Unlock()
	}
	if err != nil && logger != nil {
		logger.Warn("runner checkout retention failed", "workspace_root", scope.WorkspaceRoot, "error", err)
	}
}

func (p *runnerProjects) lastRetentionTotals() workspace.RetentionTotals {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastRetention
}

func (p *runnerProjects) refreshTokenProjectChecks(ctx context.Context, scheduler *hubclient.Scheduler, cfg globalconfig.Config, previous map[string]runnerauth.LocalChecks) error {
	reports := make(map[string]runnerauth.LocalChecks, len(cfg.Client.NativeProjects))
	projects := make(map[string]tracker.ProjectID, len(cfg.Client.NativeProjects))
	for name, id := range cfg.Client.NativeProjects {
		projects[name] = tracker.ProjectID(id)
		checks, observed := previous[name]
		if observed && checks.Configuration == "passed" {
			if _, workflow, _, err := resolveRunnerProjectPolicy(ctx, cfg, name); err == nil {
				collectRunnerProviderChecks(ctx, workflow.Config, probeRunnerProviderAuth, &checks)
				reports[name] = checks
				continue
			}
		}
		setup := checks.Setup
		checks = runnerProjectLocalChecks(ctx, cfg, name)
		checks.Setup = setup
		reports[name] = checks
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := scheduler.SetNativeProjects(tracker.OrganizationID(cfg.Client.OrganizationID), projects, reports); err != nil {
		return err
	}
	p.checks = reports
	return nil
}

func (p *runnerProjects) runnerSetupDeclared(ctx context.Context, name string) *bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.syncRuntimeLocked()
	for _, selected := range project.ManagerConfigFromGlobal(p.cfg).Projects {
		if selected.ID != name {
			continue
		}
		if id := p.cfg.Client.NativeProjects[name]; id != "" {
			selected.ID = id
		}
		workflow, err := project.LoadWorkflowContext(ctx, selected)
		if err != nil {
			return nil
		}
		return new(workflow.Config.Hooks.RunnerSetup != "")
	}
	return nil
}

func (p *runnerProjects) repository(ctx context.Context, name string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, selected := range p.cfg.Projects {
		if selected.ID == name {
			return runnerCheckoutRepository(ctx, selected)
		}
	}
	return ""
}

func (p *runnerProjects) syncRuntimeLocked() bool {
	if p.runtime == nil {
		return false
	}
	current := p.runtime()
	projects := slices.Clone(p.cfg.Projects)
	for i, selected := range projects {
		for _, next := range current.Projects {
			if next.ID == selected.ID {
				projects[i] = next
				break
			}
		}
	}
	current.Projects = projects
	current.Client.NativeProjects = p.cfg.Client.NativeProjects
	changed := !reflect.DeepEqual(p.runtime(), current)
	p.cfg = current
	if changed {
		p.invalidateRetentionMembershipLocked()
	}
	return changed
}

func resolveRunnerProjects(ctx context.Context, cfg globalconfig.Config, previous ...globalconfig.Config) (globalconfig.Config, error) {
	return resolveRunnerProjectsWithMode(ctx, cfg, false, previous...)
}

func resolveRunnerProjectsReadOnly(ctx context.Context, cfg globalconfig.Config) (globalconfig.Config, error) {
	return resolveRunnerProjectsWithMode(ctx, cfg, true)
}

func resolveRunnerProjectsWithMode(ctx context.Context, cfg globalconfig.Config, readOnly bool, previous ...globalconfig.Config) (globalconfig.Config, error) {
	if cfg.Client.IdentityFile == "" || cfg.WorkspaceRoot == "" {
		return cfg, nil
	}
	if err := validateCloudRunnerAuthorization(cfg.Projects); err != nil {
		return cfg, err
	}
	if len(previous) > 0 {
		current := previous[0]
		if cfg.Client.IdentityFile == current.Client.IdentityFile && cfg.Client.URL == current.Client.URL &&
			cfg.Client.OrganizationID == current.Client.OrganizationID && cfg.WorkspaceRoot == current.WorkspaceRoot {
			cfg.Projects = slices.Clone(current.Projects)
			cfg.Client.NativeProjects = maps.Clone(current.Client.NativeProjects)
		}
	}
	settings := cfg.Client.Normalized()
	newClient := hubclient.New
	if readOnly {
		newClient = hubclient.NewRunnerReader
	}
	client, err := newClient(hubclient.Config{URL: settings.URL, IdentityFile: settings.IdentityFile, HTTPClient: &http.Client{Timeout: settings.RequestTimeout()}})
	if err != nil {
		return cfg, err
	}
	identity, err := client.RunnerIdentity(ctx)
	if err != nil {
		return cfg, fmt.Errorf("read runner's allowed projects: %w", err)
	}
	resolved, err := runnerProjectsForIdentity(ctx, cfg, client, identity, !readOnly && len(previous) == 0, readOnly)
	if len(previous) > 0 && err == nil {
		resolved.Projects = slices.DeleteFunc(resolved.Projects, func(selected globalconfig.Project) bool {
			return !slices.ContainsFunc(previous[0].Projects, func(current globalconfig.Project) bool { return current.ID == selected.ID }) && !runnerCheckoutReady(ctx, selected)
		})
	}
	return resolved, err
}

func runnerProjectsForIdentity(ctx context.Context, cfg globalconfig.Config, client *hubclient.Client, identity runnerauth.Identity, prepare, readOnly bool) (globalconfig.Config, error) {
	if string(identity.OrganizationID) != cfg.Client.OrganizationID {
		return cfg, errors.New("runner organization does not match enrolled identity")
	}
	if err := validateCloudRunnerAuthorization(cfg.Projects); err != nil {
		return cfg, err
	}
	previous := cfg.Projects
	previousNative := cfg.Client.NativeProjects
	cfg.Projects = []globalconfig.Project{}
	cfg.Client.NativeProjects = map[string]string{}
	ids := slices.Clone(identity.ProjectIDs)
	slices.Sort(ids)
	for _, id := range ids {
		name := string(id)
		cfg.Client.NativeProjects[name] = string(id)
		native, err := client.Native(identity.OrganizationID, id)
		if err != nil {
			return cfg, err
		}
		remote, err := native.Project(ctx)
		if err != nil {
			if readOnly {
				var apiErr *hubclient.APIError
				authorityFailure := !errors.Is(err, hubclient.ErrUnavailable)
				if errors.As(err, &apiErr) {
					authorityFailure = apiErr.Status == http.StatusUnauthorized || apiErr.Status == http.StatusForbidden
				}
				if authorityFailure {
					return cfg, fmt.Errorf("read runner project: %w", err)
				}
			}
			slog.Error("runner project setup failed", "runner_id", identity.RunnerID, "project_id", id, "attribution", "instance", "error", err)
			if kept, ok := retainedRunnerProject(previous, previousNative, id, err); ok {
				delete(cfg.Client.NativeProjects, name)
				cfg.Client.NativeProjects[kept.ID] = string(id)
				cfg.Projects = append(cfg.Projects, kept)
			}
			continue
		}
		if remote.ID != id || remote.OrganizationID != identity.OrganizationID {
			return cfg, errors.New("hub returned an unexpected project identity")
		}
		repository := remote.Repository
		if repository == "" {
			repository, _ = doctorGitHubRepositoryFromRemoteURL(remote.CloneURL)
		}
		if repository == "" && remote.CloneURL == "" {
			slog.Info("Waiting for a repository: bind one in project setup", "runner_id", identity.RunnerID, "project_id", id)
			continue
		}
		locations := previous
		workdir, retainedName, err := runnerProjectCheckout(ctx, cfg.WorkspaceRoot, name, repository, locations)
		if err != nil {
			slog.Error("runner project setup failed", "runner_id", identity.RunnerID, "project_id", id, "attribution", "instance", "error", err)
			continue
		}
		if retainedName != "" && cfg.Client.NativeProjects[retainedName] == "" {
			delete(cfg.Client.NativeProjects, name)
			name = retainedName
			cfg.Client.NativeProjects[name] = string(id)
		}
		selected := globalconfig.Project{ID: name, Paused: true, Workflow: filepath.Join(workdir, "WORKFLOW.md"), WorkflowRef: "origin/HEAD", Workdir: workdir, Weight: 1, GlobalCache: cfg.Global.Cache.Normalized()}
		if configured, ok := configuredRunnerWorkflow(locations, name, workdir); ok {
			selected.Workflow, selected.WorkflowRef = configured.Workflow, configured.WorkflowRef
		}
		if prepare {
			cloneURL := remote.CloneURL
			if cloneURL == "" && repository != "" {
				cloneURL = "https://github.com/" + repository + ".git"
			}
			if err := prepareRunnerCheckout(ctx, selected, cloneURL); err != nil {
				slog.Error("runner project setup failed", "runner_id", identity.RunnerID, "project_id", id, "attribution", "instance", "error", err)
				continue
			}
		}
		if client.Enrollment() != nil {
			if desired := client.CurrentProjectConfiguration(id); desired != nil {
				if !desired.Registered {
					continue
				}
				selected.Paused = desired.Paused
				preserved := false
				if !desired.Applied {
					for _, prev := range previous {
						if prev.ID == selected.ID {
							if prev.GlobalWorker.AllowLocalBinding != nil {
								selected.GlobalWorker.AllowLocalBinding = new(*prev.GlobalWorker.AllowLocalBinding)
							}
							preserved = true
							break
						}
					}
				}
				if !preserved && selected.GlobalWorker.AllowLocalBinding == nil {
					selected.GlobalWorker.AllowLocalBinding = new(desired.AllowLocalBinding)
				}
			} else {
				for _, prev := range previous {
					if prev.ID == selected.ID {
						selected.Paused = prev.Paused
						if prev.GlobalWorker.AllowLocalBinding != nil {
							selected.GlobalWorker.AllowLocalBinding = new(*prev.GlobalWorker.AllowLocalBinding)
						}
						break
					}
				}
			}
		}
		cfg.Projects = append(cfg.Projects, selected)
	}
	return cfg, ctx.Err()
}

func validateCloudRunnerAuthorization(projects []globalconfig.Project) error {
	for _, project := range projects {
		if project.Authorization.Configured() || len(project.Authorization.Validate("authorization")) > 0 {
			return fmt.Errorf("cloud runners do not support host project authorization for %q; configure authorization in the approved project workflow", project.ID)
		}
	}
	return nil
}

func retainedRunnerProject(previous []globalconfig.Project, previousNative map[string]string, id tracker.ProjectID, err error) (globalconfig.Project, bool) {
	if !errors.Is(err, hubclient.ErrUnavailable) {
		return globalconfig.Project{}, false
	}
	for _, project := range previous {
		if previousNative[project.ID] == string(id) {
			return project, true
		}
	}
	return globalconfig.Project{}, false
}

func runnerProjectCheckout(ctx context.Context, root, name, repository string, retained []globalconfig.Project) (string, string, error) {
	target := filepath.Join(root, name)
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	candidates := make(map[string]string)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), workspace.CheckoutStagingPrefix) {
			continue
		}
		candidates[canonicalCheckoutPath(filepath.Join(root, entry.Name()))] = entry.Name()
	}
	for _, selected := range retained {
		candidates[canonicalCheckoutPath(selected.Workdir)] = selected.ID
	}
	var matches []string
	for candidate := range candidates {
		if _, err := os.Stat(filepath.Join(candidate, ".git")); err != nil {
			continue
		}
		cmd := exec.CommandContext(ctx, "git", "config", "--get", "remote.origin.url")
		cmd.Dir = candidate
		remote, err := commandshell.CommandOutput(ctx, cmd, false)
		if err != nil {
			continue
		}
		linked, _ := doctorGitHubRepositoryFromRemoteURL(strings.TrimSpace(string(remote)))
		if repository != "" && strings.EqualFold(linked, repository) {
			matches = append(matches, candidate)
		}
	}
	if len(matches) > 1 {
		return "", "", fmt.Errorf("multiple runner checkouts for %s require selecting the retained source", repository)
	}
	if len(matches) == 1 {
		return matches[0], candidates[matches[0]], nil
	}
	if _, err := os.Stat(filepath.Join(target, ".git")); err == nil {
		return "", "", fmt.Errorf("runner checkout %s does not match Cloud repository %s", target, repository)
	}
	return target, "", nil
}

func canonicalCheckoutPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

func configuredRunnerWorkflow(locations []globalconfig.Project, name, workdir string) (globalconfig.Project, bool) {
	for _, location := range locations {
		if location.ID == name && location.Workflow != "" && canonicalCheckoutPath(location.Workdir) == canonicalCheckoutPath(workdir) {
			return location, true
		}
	}
	return globalconfig.Project{}, false
}
