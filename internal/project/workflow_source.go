package project

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	configwatcher "github.com/digitaldrywood/detent/internal/config/watcher"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/regularfile"
	"github.com/digitaldrywood/detent/internal/workspace"
)

var (
	errMissingWorkflowRefRoot = errors.New("workflow_ref requires project workdir")
	errRelativeWorkflowPath   = errors.New("workflow path must be absolute or home-relative when workflow_ref is empty")
	errUnsafeWorkflowPath     = errors.New("workflow path must stay inside the source root")
)

const workflowGitWaitDelay = time.Second

type workflowGitRefSource struct {
	sourceRoot string
	ref        string
	path       string
	readFile   func(string) ([]byte, error)
}

type gitRefWorkflowWatcher struct {
	currentProject func() globalconfig.Project
	agents         workflowconfig.Agents
	budget         workflowconfig.AgentBudgetDefaults
	worker         workflowconfig.WorkerDefaults
	source         workflowGitRefSource
	interval       time.Duration
	logger         *slog.Logger
	fallback       func(context.Context) (workflowconfig.Workflow, error)
}

func LoadWorkflow(cfg globalconfig.Project) (workflowconfig.Workflow, error) {
	return LoadWorkflowContext(context.Background(), cfg)
}

func LoadWorkflowContext(ctx context.Context, cfg globalconfig.Project) (workflow workflowconfig.Workflow, err error) {
	defer func() {
		if err != nil {
			// Definition parsing errors are project-local. Read failures retain
			// their infrastructure ownership even when the config loader attaches
			// definition metadata to them.
			var definitionErr *workflowconfig.ProjectDefinitionError
			var pathErr *os.PathError
			if errors.As(err, &definitionErr) && !errors.As(err, &pathErr) {
				err = projectDefinitionError{err: err}
			}
		}
		if err == nil {
			workflow.Config = applyProjectAgentDefaults(workflow.Config, cfg)
		}
	}()
	if strings.TrimSpace(cfg.WorkflowRef) == "" {
		workflowPath, err := plainWorkflowPath(cfg.Workflow)
		if err != nil {
			return workflowconfig.Workflow{}, projectDefinitionError{err: err}
		}
		return workflowconfig.LoadWorkflow(workflowPath)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	source, err := newWorkflowGitRefSource(cfg)
	if err != nil {
		return workflowconfig.Workflow{}, projectDefinitionError{err: err}
	}
	workflow, _, err = source.load(ctx)
	return workflow, err
}

func LoadWorkflowForScheduling(ctx context.Context, cfg globalconfig.Project, scheduling orchestrator.SchedulingSource) (workflowconfig.Workflow, error) {
	return loadWorkflowForScheduling(ctx, cfg, scheduling)
}

func loadWorkflowForScheduling(ctx context.Context, cfg globalconfig.Project, scheduling orchestrator.SchedulingSource) (workflowconfig.Workflow, error) {
	workflow, err := LoadWorkflowContext(ctx, cfg)
	if !errors.Is(err, workflowconfig.ErrNoProjectDefinition) {
		return workflow, err
	}
	source, ok := scheduling.(interface {
		ProjectWorkflowMarkdown(context.Context, string) (string, error)
	})
	if !ok {
		return workflow, err
	}
	markdown, sourceErr := source.ProjectWorkflowMarkdown(ctx, cfg.ID)
	if sourceErr != nil {
		return workflowconfig.Workflow{}, sourceErr
	}
	if markdown == "" {
		return workflow, fmt.Errorf("%w; author a Markdown workflow in Cloud project settings or supply the repository definition", err)
	}
	workflow, err = workflowconfig.ParseProjectDefinition(workflowconfig.ProjectDefinitionSources{WorkflowPath: "Cloud WORKFLOW.md", Workflow: []byte(markdown)})
	if err != nil {
		return workflowconfig.Workflow{}, err
	}
	workflow.Definition.Layout = workflowconfig.ProjectDefinitionCloud
	workflow.Config = applyProjectAgentDefaults(workflow.Config, cfg)
	return workflow, nil
}

func workflowSourceDisplayPath(cfg globalconfig.Project) string {
	if strings.TrimSpace(cfg.WorkflowRef) == "" {
		path, err := plainWorkflowPath(cfg.Workflow)
		if err != nil {
			return strings.TrimSpace(cfg.Workflow)
		}
		return path
	}
	source, err := newWorkflowGitRefSource(cfg)
	if err != nil {
		return strings.TrimSpace(cfg.Workflow)
	}
	return source.displayPath()
}

func workflowFileModifiedAt(cfg globalconfig.Project) time.Time {
	if strings.TrimSpace(cfg.WorkflowRef) != "" {
		return time.Time{}
	}
	path, err := plainWorkflowPath(cfg.Workflow)
	if err != nil {
		return time.Time{}
	}
	var modified time.Time
	for _, candidate := range []string{
		path,
		workflowconfig.DefinitionPath(path),
		workflowconfig.LocalWorkflowPath(path),
		workflowconfig.LocalDefinitionPath(path),
		filepath.Join(filepath.Dir(path), workflowconfig.BacklogAdmissionEffortFileAgents),
	} {
		info, err := os.Stat(candidate)
		if err == nil && info.ModTime().After(modified) {
			modified = info.ModTime()
		}
	}
	return modified.UTC()
}

func newWorkflowGitRefSource(cfg globalconfig.Project) (workflowGitRefSource, error) {
	sourceRoot := strings.TrimSpace(cfg.Workdir)
	if sourceRoot == "" {
		return workflowGitRefSource{}, errMissingWorkflowRefRoot
	}

	workflowPath, err := workflowRefPath(sourceRoot, cfg.Workflow)
	if err != nil {
		return workflowGitRefSource{}, err
	}

	ref := strings.TrimSpace(cfg.WorkflowRef)
	if ref == "" {
		return workflowGitRefSource{}, errors.New("workflow_ref must not be blank")
	}
	if strings.ContainsAny(ref, "\r\n") {
		return workflowGitRefSource{}, errors.New("workflow_ref must be a single line")
	}

	source := workflowGitRefSource{
		sourceRoot: sourceRoot,
		ref:        ref,
		path:       workflowPath,
	}
	source.readFile = source.readLocalFile
	return source, nil
}

func plainWorkflowPath(workflowPath string) (string, error) {
	workflowPath = strings.TrimSpace(workflowPath)
	if workflowPath == "" {
		return "", errors.New("workflow path must not be blank")
	}
	if filepath.IsAbs(workflowPath) {
		return filepath.Clean(workflowPath), nil
	}

	if workflowPath == "~" || strings.HasPrefix(workflowPath, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home workflow path: %w", err)
		}
		if workflowPath == "~" {
			return filepath.Clean(home), nil
		}
		return filepath.Join(home, strings.TrimPrefix(workflowPath, "~/")), nil
	}

	return "", errRelativeWorkflowPath
}

func workflowRefPath(sourceRoot string, workflowPath string) (string, error) {
	workflowPath = strings.TrimSpace(workflowPath)
	if workflowPath == "" {
		return "", errors.New("workflow path must not be blank")
	}

	if err := validateWorkflowParentTraversal(sourceRoot); err != nil {
		return "", fmt.Errorf("resolve source root: %w", err)
	}
	root, err := filepath.Abs(sourceRoot)
	if err != nil {
		return "", fmt.Errorf("resolve source root: %w", err)
	}
	if !filepath.IsAbs(workflowPath) {
		if !filepath.IsLocal(workflowPath) {
			return "", errUnsafeWorkflowPath
		}
		workflowPath = root + string(filepath.Separator) + workflowPath
	}
	if err := validateWorkflowParentTraversal(workflowPath); err != nil {
		return "", err
	}
	workflowPath = filepath.Clean(workflowPath)

	resolvedRoot, err := resolveWorkflowFilesystemPath(root)
	if err != nil {
		return "", fmt.Errorf("resolve source root: %w", err)
	}
	resolvedWorkflow, err := resolveWorkflowFilesystemPath(workflowPath)
	if err != nil {
		return "", fmt.Errorf("resolve workflow path: %w", err)
	}
	relative, err := filepath.Rel(resolvedRoot, resolvedWorkflow)
	if err != nil || relative == "." || !filepath.IsLocal(relative) {
		return "", errUnsafeWorkflowPath
	}

	for _, checkout := range []string{root, resolvedRoot} {
		if configured, err := filepath.Rel(checkout, workflowPath); err == nil && filepath.IsLocal(configured) {
			return filepath.ToSlash(configured), nil
		}
	}

	for parent := filepath.Dir(workflowPath); parent != filepath.Dir(parent); parent = filepath.Dir(parent) {
		if resolved, err := filepath.EvalSymlinks(parent); err == nil && resolved == resolvedRoot {
			if configured, err := filepath.Rel(parent, workflowPath); err == nil {
				return filepath.ToSlash(configured), nil
			}
		}
	}
	return filepath.ToSlash(relative), nil
}

func validateWorkflowParentTraversal(filename string) error {
	volume := filepath.VolumeName(filename)
	components := "/" + filepath.ToSlash(filename[len(volume):]) + "/"
	lastParent := strings.LastIndex(components, "/../")
	if lastParent < 0 {
		return nil
	}
	parent := filename[:len(volume)+lastParent+len("..")]
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return errUnsafeWorkflowPath
	}
	cleaned, err := filepath.EvalSymlinks(filepath.Clean(parent))
	if err != nil || cleaned != resolved {
		return errUnsafeWorkflowPath
	}
	return nil
}

func resolveWorkflowFilesystemPath(filename string) (string, error) {
	resolved, err := filepath.EvalSymlinks(filename)
	if !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	if _, statErr := os.Lstat(filename); statErr == nil {
		return "", errUnsafeWorkflowPath
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", statErr
	}
	parent := filepath.Dir(filename)
	if parent == filename {
		return "", err
	}
	resolvedParent, err := resolveWorkflowFilesystemPath(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolvedParent, filepath.Base(filename)), nil
}

func (s workflowGitRefSource) load(ctx context.Context) (workflowconfig.Workflow, string, error) {
	return s.loadSource(ctx, true)
}

func (s workflowGitRefSource) loadSource(ctx context.Context, includeLocal bool) (workflowconfig.Workflow, string, error) {
	revision, err := s.revision(ctx)
	if err != nil {
		return workflowconfig.Workflow{}, "", err
	}

	raw, _, err := s.loadOptionalRefFile(ctx, revision, s.path)
	if err != nil {
		return workflowconfig.Workflow{}, revision, fmt.Errorf("load workflow from %s:%s: %w", revision, s.path, err)
	}
	configPath := path.Join(path.Dir(s.path), "detent.yaml")
	configRaw, hasConfig, err := s.loadOptionalRefFile(ctx, revision, configPath)
	if err != nil {
		return workflowconfig.Workflow{}, revision, err
	}
	agentsPath := path.Join(path.Dir(s.path), workflowconfig.BacklogAdmissionEffortFileAgents)
	agentsRaw, hasAgents, err := s.loadOptionalRefFile(ctx, revision, agentsPath)
	if err != nil {
		return workflowconfig.Workflow{}, revision, err
	}
	localWorkflowPath := s.localPath()
	localConfigPath := s.localConfigPath()
	var localRaw, localConfigRaw []byte
	var hasLocalWorkflow, hasLocalConfig bool
	if includeLocal {
		localRaw, hasLocalWorkflow, err = readOptionalWorkflowSourceFile(ctx, localWorkflowPath, s.readFile)
		if err != nil {
			return workflowconfig.Workflow{}, revision, fmt.Errorf("read local workflow overlay: %w", err)
		}
		localConfigRaw, hasLocalConfig, err = readOptionalWorkflowSourceFile(ctx, localConfigPath, s.readFile)
		if err != nil {
			return workflowconfig.Workflow{}, revision, fmt.Errorf("read local project config: %w", err)
		}
	}
	workflow, err := workflowconfig.ParseProjectDefinition(workflowconfig.ProjectDefinitionSources{
		WorkflowPath:      revision + ":" + s.path,
		Workflow:          raw,
		ConfigPath:        revision + ":" + configPath,
		Config:            configRaw,
		HasConfig:         hasConfig,
		LocalWorkflowPath: localWorkflowPath,
		LocalWorkflow:     localRaw,
		HasLocalWorkflow:  hasLocalWorkflow,
		LocalConfigPath:   localConfigPath,
		LocalConfig:       localConfigRaw,
		HasLocalConfig:    hasLocalConfig,
		AgentsPath:        revision + ":" + agentsPath,
		Agents:            agentsRaw,
		HasAgents:         hasAgents,
	})
	if err != nil {
		return workflowconfig.Workflow{}, revision, err
	}
	if s.ref == "origin/HEAD" && workflow.Config.Workspace.Kind == workspace.KindLocalGit && workflow.Config.Workspace.Root == filepath.Join(os.TempDir(), "detent_workspaces") {
		workflow.Config.Workspace.Root, err = workspace.ResolveRetainedRoot(ctx, s.sourceRoot, workflow.Config.Workspace.Root)
		if err != nil {
			return workflowconfig.Workflow{}, revision, err
		}
	}
	workflow.Definition.Revision = revision
	return workflow, revision, nil
}

func (s workflowGitRefSource) loadOptionalRefFile(ctx context.Context, revision string, refPath string) ([]byte, bool, error) {
	raw, err := runWorkflowGit(ctx, s.sourceRoot, "show", revision+":"+refPath)
	if err == nil {
		return raw, true, nil
	}
	files, existsErr := runWorkflowGit(ctx, s.sourceRoot, "ls-tree", "--name-only", "-z", revision, "--", refPath)
	if existsErr != nil {
		return nil, false, fmt.Errorf("inspect project definition at %s:%s: %w", revision, refPath, existsErr)
	}
	if len(files) == 0 {
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("load project config from %s:%s: %w", revision, refPath, err)
}

func readOptionalWorkflowSourceFile(ctx context.Context, path string, readFile func(string) ([]byte, error)) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	raw, err := readFile(path)
	if errors.Is(err, os.ErrPermission) {
		deadline := time.NewTimer(150 * time.Millisecond)
		defer deadline.Stop()
		retry := time.NewTicker(20 * time.Millisecond)
		defer retry.Stop()
		for errors.Is(err, os.ErrPermission) {
			finalAttempt := false
			select {
			case <-ctx.Done():
				return nil, false, ctx.Err()
			case <-deadline.C:
				finalAttempt = true
			case <-retry.C:
			}
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			raw, err = readFile(path)
			if finalAttempt {
				break
			}
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

func (s workflowGitRefSource) localPath() string {
	return filepath.Join(s.sourceRoot, filepath.FromSlash(workflowconfig.LocalWorkflowPath(s.path)))
}

func (s workflowGitRefSource) localConfigPath() string {
	return filepath.Join(s.sourceRoot, filepath.FromSlash(workflowconfig.LocalDefinitionPath(s.path)))
}

func (s workflowGitRefSource) readLocalFile(filename string) ([]byte, error) {
	checkout, err := filepath.Abs(s.sourceRoot)
	if err != nil {
		return nil, fmt.Errorf("locate source root: %w", err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		return nil, fmt.Errorf("resolve source root: %w", err)
	}
	absolute, err := filepath.Abs(filename)
	if err != nil {
		return nil, fmt.Errorf("locate local overlay: %w", err)
	}
	resolvedFile, err := resolveWorkflowFilesystemPath(absolute)
	if err != nil {
		return nil, fmt.Errorf("resolve local overlay: %w", err)
	}
	relative, err := filepath.Rel(resolvedRoot, resolvedFile)
	if err != nil || relative == "." || !filepath.IsLocal(relative) {
		return nil, errUnsafeWorkflowPath
	}
	root, err := os.OpenRoot(resolvedRoot)
	if err != nil {
		return nil, fmt.Errorf("open source root: %w", err)
	}
	raw, readErr := regularfile.ReadRootFile(root, relative)
	return raw, errors.Join(readErr, root.Close())
}

var workflowGitLSRemoteTimeout = 30 * time.Second

func (s workflowGitRefSource) revision(ctx context.Context) (string, error) {
	if s.ref == "origin/HEAD" {
		lsCtx, cancel := context.WithTimeout(ctx, workflowGitLSRemoteTimeout)
		defer cancel()
		remote, err := runWorkflowGit(lsCtx, s.sourceRoot, "ls-remote", "--exit-code", "origin", "HEAD")
		if err != nil {
			return "", fmt.Errorf("resolve remote default workflow: %w", err)
		}
		fields := strings.Fields(string(remote))
		if len(fields) != 2 || fields[1] != "HEAD" || (len(fields[0]) != 40 && len(fields[0]) != 64) || strings.Trim(fields[0], "0123456789abcdef") != "" {
			return "", errors.New("remote returned an invalid default branch revision")
		}
		revision := fields[0]
		if _, err := runWorkflowGit(ctx, s.sourceRoot, "cat-file", "-e", revision+"^{commit}"); err != nil {
			if _, err := runWorkflowGit(ctx, s.sourceRoot, "fetch", "--no-write-fetch-head", "--no-tags", "origin", revision); err != nil {
				return "", fmt.Errorf("fetch remote default workflow: %w", err)
			}
		}
		return revision, nil
	}
	output, err := runWorkflowGit(ctx, s.sourceRoot, "rev-parse", "--verify", s.ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve workflow ref: %w", err)
	}
	revision := strings.TrimSpace(string(output))
	if revision == "" {
		return "", errors.New("resolve workflow ref: empty revision")
	}
	return revision, nil
}

func (s workflowGitRefSource) displayPath() string {
	return s.ref + ":" + s.path
}

func runWorkflowGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- workflow refs and paths are operator config and are passed as git arguments, not shell.
	cmd.WaitDelay = workflowGitWaitDelay
	env := runnerSetupGitEnv()
	cmd.Env = env
	var stdout bytes.Buffer
	stderr := newRunnerSetupOutput(env)
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		stderrText := stderr.String()
		combined := newRunnerSetupOutput(env)
		if stdout.Len() > 0 {
			combined.append(stdout.Bytes())
			if stderrText != "" && !bytes.HasSuffix(stdout.Bytes(), []byte{'\n'}) {
				combined.append([]byte{'\n'})
			}
		}
		if stderrText != "" {
			combined.append([]byte(stderrText))
		}
		return nil, formatRunnerSetupGitError(ctx, args, err, combined.String())
	}
	return stdout.Bytes(), nil
}

func newGitRefWorkflowWatcher(cfg globalconfig.Project, interval time.Duration, logger *slog.Logger) (*gitRefWorkflowWatcher, error) {
	source, err := newWorkflowGitRefSource(cfg)
	if err != nil {
		return nil, err
	}
	if interval <= 0 {
		interval = time.Duration(workflowconfig.DefaultPollingIntervalMS) * time.Millisecond
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &gitRefWorkflowWatcher{
		agents:   cfg.GlobalAgents,
		budget:   cfg.GlobalBudget,
		worker:   cfg.GlobalWorker,
		source:   source,
		interval: interval,
		logger:   logger,
	}, nil
}

func (w *gitRefWorkflowWatcher) Watch(ctx context.Context) (<-chan configwatcher.Update, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	localWatcher, err := configwatcher.NewFile(w.source.localPath(), func(string) (workflowconfig.Workflow, error) {
		workflow, _, err := w.load(ctx)
		if err == nil {
			agents, budget, worker := w.agents, w.budget, w.worker
			if w.currentProject != nil {
				project := w.currentProject()
				agents, budget, worker = project.GlobalAgents, project.GlobalBudget, project.GlobalWorker
			}
			workflow.Config = workflow.Config.WithAgentDefaults(agents, budget).WithWorkerDefaults(worker)
			err = workflow.Config.Validate()
		}
		return workflow, err
	}, configwatcher.WithFileLogger(w.logger), configwatcher.WithFileWatchPaths(w.source.localConfigPath()),
		configwatcher.WithFileStampReader(w.source.readLocalFile))
	if err != nil {
		return nil, fmt.Errorf("create local workflow overlay watcher: %w", err)
	}
	localUpdates, err := localWatcher.Watch(ctx)
	if err != nil {
		return nil, fmt.Errorf("watch local workflow overlay: %w", err)
	}

	updates := make(chan configwatcher.Update, 1)
	go w.run(ctx, updates, localUpdates)
	return updates, nil
}

func (w *gitRefWorkflowWatcher) run(
	ctx context.Context,
	updates chan<- configwatcher.Update,
	localUpdates <-chan configwatcher.FileUpdate[workflowconfig.Workflow],
) {
	defer close(updates)

	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()

	lastRevision, lastErr := w.seed(ctx, updates)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			lastRevision, lastErr = w.reload(ctx, updates, lastRevision, lastErr)
		case update, ok := <-localUpdates:
			if !ok {
				w.send(ctx, updates, configwatcher.Update{
					Path:       w.source.localPath(),
					Err:        errors.New("local workflow overlay watcher stopped"),
					WatcherErr: true,
					At:         time.Now(),
				})
				return
			}
			w.send(ctx, updates, configwatcher.Update{
				Path:       update.Path,
				Workflow:   update.Value,
				Err:        update.Err,
				WatcherErr: update.WatcherErr,
				At:         update.At,
			})
			if update.WatcherErr {
				return
			}
		}
	}
}

func (w *gitRefWorkflowWatcher) seed(ctx context.Context, updates chan<- configwatcher.Update) (string, string) {
	_, revision, err := w.load(ctx)
	if err != nil {
		message := err.Error()
		w.send(ctx, updates, configwatcher.Update{Path: w.source.displayPath(), Err: err, At: time.Now()})
		return "", message
	}
	return revision, ""
}

func (w *gitRefWorkflowWatcher) reload(
	ctx context.Context,
	updates chan<- configwatcher.Update,
	lastRevision string,
	lastErr string,
) (string, string) {
	workflow, revision, err := w.load(ctx)
	if err != nil {
		message := err.Error()
		if message != lastErr {
			w.send(ctx, updates, configwatcher.Update{Path: w.source.displayPath(), Err: err, At: time.Now()})
		}
		return lastRevision, message
	}
	if revision == lastRevision {
		return lastRevision, ""
	}
	w.send(ctx, updates, configwatcher.Update{
		Path:     w.source.displayPath(),
		Workflow: workflow,
		At:       time.Now(),
	})
	return revision, ""
}

func (w *gitRefWorkflowWatcher) load(ctx context.Context) (workflowconfig.Workflow, string, error) {
	workflow, revision, err := w.source.load(ctx)
	if errors.Is(err, workflowconfig.ErrNoProjectDefinition) && w.fallback != nil {
		workflow, err = w.fallback(ctx)
		revision = workflow.SourceHash
	}
	return workflow, revision, err
}

func (w *gitRefWorkflowWatcher) send(ctx context.Context, updates chan<- configwatcher.Update, update configwatcher.Update) {
	select {
	case updates <- update:
	case <-ctx.Done():
	}
}
