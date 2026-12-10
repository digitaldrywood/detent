package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

const (
	runnerCheckoutStagingPrefix  = ".runner-checkout-"
	runnerCheckoutRetirePrefix   = ".runner-checkout-retire-"
	runnerCheckoutIdentitySchema = 1
	runnerCheckoutIdentityFile   = "detent-runner-checkout.json"
)

type runnerCheckoutIdentity struct {
	Schema     int       `json:"schema"`
	ProjectID  string    `json:"project_id,omitempty"`
	Workdir    string    `json:"workdir"`
	Repository string    `json:"repository,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

var activeRunnerCheckoutPaths = struct {
	mu     sync.Mutex
	counts map[string]int
}{counts: make(map[string]int)}

func trackRunnerCheckoutPath(paths ...string) func() {
	tracked := make([]string, 0, len(paths))
	activeRunnerCheckoutPaths.mu.Lock()
	for _, path := range paths {
		if path == "" {
			continue
		}
		key := canonicalCheckoutPath(path)
		activeRunnerCheckoutPaths.counts[key]++
		tracked = append(tracked, key)
	}
	activeRunnerCheckoutPaths.mu.Unlock()
	return func() {
		activeRunnerCheckoutPaths.mu.Lock()
		for _, key := range tracked {
			if activeRunnerCheckoutPaths.counts[key] <= 1 {
				delete(activeRunnerCheckoutPaths.counts, key)
			} else {
				activeRunnerCheckoutPaths.counts[key]--
			}
		}
		activeRunnerCheckoutPaths.mu.Unlock()
	}
}

func isRunnerCheckoutPathActive(path string) bool {
	key := canonicalCheckoutPath(path)
	activeRunnerCheckoutPaths.mu.Lock()
	defer activeRunnerCheckoutPaths.mu.Unlock()
	return activeRunnerCheckoutPaths.counts[key] > 0
}

type runnerCheckoutError struct {
	message string
	summary string
	fix     string
	cause   error
}

func (e *runnerCheckoutError) Error() string { return e.message }

func (e *runnerCheckoutError) Unwrap() error { return e.cause }

func (e *runnerCheckoutError) guidance() string {
	value := firstNonBlankString(e.summary, e.message)
	value = runnerauth.SanitizeProblem(runnerauth.Problem{Message: value}).Message
	value = strings.Join(strings.Fields(value), " ")
	if len(value) > 1000 {
		value = strings.ToValidUTF8(value[:997], "") + "..."
	}
	return value
}

type runnerCheckoutOutput struct {
	data      [8192]byte
	size      int
	truncated bool
}

func (b *runnerCheckoutOutput) Write(p []byte) (int, error) {
	n := copy(b.data[b.size:], p)
	b.size += n
	b.truncated = b.truncated || n < len(p)
	return len(p), nil
}

func (b *runnerCheckoutOutput) String() string {
	output := string(b.data[:b.size])
	if b.truncated {
		return "[stderr truncated]\n" + output
	}
	return output
}

func prepareRunnerCheckout(ctx context.Context, selected globalconfig.Project, cloneURL string) error {
	return prepareRunnerCheckoutWithClone(ctx, selected, cloneURL, cloneRunnerRepository)
}

func prepareRunnerCheckoutWithClone(ctx context.Context, selected globalconfig.Project, cloneURL string, clone func(context.Context, string, string) error) (resultErr error) {
	if _, err := os.Stat(filepath.Join(selected.Workdir, ".git")); err == nil {
		return nil
	}
	empty := false
	if _, err := os.Lstat(selected.Workdir); err == nil {
		entries, readErr := os.ReadDir(selected.Workdir)
		if readErr != nil || len(entries) != 0 {
			return &runnerCheckoutError{message: "Checkout path is already occupied: " + selected.Workdir, fix: "Choose an unused workdir for this project in global.yaml"}
		}
		empty = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect project checkout: %w", err)
	}
	parsed, err := url.Parse(cloneURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host != "github.com" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || len(strings.Split(strings.Trim(parsed.Path, "/"), "/")) != 2 {
		return &runnerCheckoutError{message: "Project has no bound repository", fix: "Bind this project's repository in the Hub"}
	}
	parent := filepath.Dir(selected.Workdir)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return fmt.Errorf("create checkout parent: %w", err)
	}
	staging, err := os.MkdirTemp(parent, runnerCheckoutStagingPrefix)
	if err != nil {
		return err
	}
	releaseActive := trackRunnerCheckoutPath(staging, selected.Workdir)
	defer releaseActive()
	defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(staging)) }()
	if err := clone(ctx, cloneURL, staging); err != nil {
		return err
	}
	if err := writeRunnerCheckoutIdentity(staging, selected, cloneURL); err != nil {
		return err
	}
	if empty {
		if err := os.Remove(selected.Workdir); err != nil {
			return fmt.Errorf("checkout path is no longer empty: %w", err)
		}
	}
	if err := os.Rename(staging, selected.Workdir); err != nil {
		return fmt.Errorf("install project checkout without overwriting existing files: %w", err)
	}
	return nil
}

func writeRunnerCheckoutIdentity(staging string, selected globalconfig.Project, cloneURL string) error {
	gitDir := filepath.Join(staging, ".git")
	info, err := os.Lstat(gitDir)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.Mkdir(gitDir, 0o700); mkErr != nil {
			return fmt.Errorf("create checkout metadata directory: %w", mkErr)
		}
	} else if err != nil {
		return fmt.Errorf("inspect checkout git directory: %w", err)
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("checkout git metadata is not a directory: %s", gitDir)
	}
	parent := canonicalCheckoutPath(filepath.Dir(selected.Workdir))
	repository, _ := doctorGitHubRepositoryFromRemoteURL(cloneURL)
	record := runnerCheckoutIdentity{
		Schema:     runnerCheckoutIdentitySchema,
		ProjectID:  selected.ID,
		Workdir:    filepath.Join(parent, filepath.Base(selected.Workdir)),
		Repository: strings.ToLower(strings.TrimSpace(repository)),
		CreatedAt:  time.Now().UTC(),
	}
	payload, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode checkout identity: %w", err)
	}
	file, err := os.OpenFile(filepath.Join(gitDir, runnerCheckoutIdentityFile), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("write checkout identity: %w", err)
	}
	_, writeErr := file.Write(payload)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("persist checkout identity: %w", err)
	}
	return nil
}

func cloneRunnerRepository(ctx context.Context, cloneURL, staging string) error {
	return cloneRunnerRepositoryWithCommandContext(ctx, cloneURL, staging, context.WithTimeout)
}

func cloneRunnerRepositoryWithCommandContext(ctx context.Context, cloneURL, staging string, commandContext runtimeCommandContextFactory) error {
	cloneCtx, cancel := commandContext(ctx, 2*time.Minute)
	defer cancel()
	var diagnostics []string
	run := func(remote string, args []string, ssh bool) error {
		args = append(args, "clone", "--filter=blob:none", "--", remote, staging)
		cmd := exec.CommandContext(cloneCtx, "git")
		cmd.Args = append(cmd.Args, args...)
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never")
		if ssh {
			cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND="+firstNonBlankString(os.Getenv("GIT_SSH_COMMAND"), "ssh")+" -o BatchMode=yes")
		}
		procgroup.Configure(cloneCtx, cmd)
		cmd.WaitDelay = time.Second
		var stderr runnerCheckoutOutput
		cmd.Stderr = &stderr
		err := cmd.Run()
		if stderr.size > 0 {
			diagnostics = append(diagnostics, stderr.String())
		}
		return err
	}
	args := []string{}
	if _, err := exec.LookPath("gh"); err == nil {
		args = append(args, "-c", "credential.https://github.com.helper=!gh auth git-credential")
	}
	cloneErr := run(cloneURL, args, false)
	if cloneErr == nil {
		return nil
	}
	parsed, err := url.Parse(cloneURL)
	if err == nil && cloneCtx.Err() == nil {
		entries, err := os.ReadDir(staging)
		if err == nil && len(entries) == 0 {
			sshErr := run("git@github.com:"+strings.TrimPrefix(parsed.Path, "/"), nil, true)
			if sshErr == nil {
				return nil
			}
			cloneErr = errors.Join(cloneErr, sshErr)
		}
	}
	return newRunnerCheckoutError(cloneURL, cloneErr, cloneCtx.Err(), strings.Join(diagnostics, "\n"))
}

var runnerCheckoutURLCredentials = regexp.MustCompile(`https?://[^\s/@]+@`)

func newRunnerCheckoutError(cloneURL string, cause, contextErr error, stderr string) *runnerCheckoutError {
	cause = errors.Join(cause, contextErr)
	output := runnerauth.SanitizeProblem(runnerauth.Problem{ErrorOutput: runnerCheckoutURLCredentials.ReplaceAllString(stderr, "https://[redacted]@")}).ErrorOutput
	message := "Cannot clone " + cloneURL + ": " + cause.Error()
	summary := message
	if output != "" {
		message += ": " + output
	}
	fix := "Check repository connectivity and the reported git error, then let the runner retry"
	reason := "git checkout failed"
	diagnostic := strings.ToLower(stderr)
	switch {
	case errors.Is(cause, context.DeadlineExceeded):
		reason = "checkout timed out"
		fix = "Repository checkout timed out; check repository size, network throughput and git server availability"
	case errors.Is(cause, context.Canceled):
		reason = "checkout canceled"
		fix = "Repository checkout was canceled; let the runner retry if the project is still assigned"
	case strings.Contains(diagnostic, "repository not found"), strings.Contains(diagnostic, "not found"):
		reason = "repository not found"
		fix = "Verify the repository binding exists and the runner has access to it"
	case strings.Contains(diagnostic, "authentication failed"), strings.Contains(diagnostic, "could not read username"), strings.Contains(diagnostic, "permission denied (publickey)"), strings.Contains(diagnostic, "invalid username or token"), strings.Contains(diagnostic, "http 401"), strings.Contains(diagnostic, "error: 401"):
		reason = "authentication failed"
		fix = "gh auth login --hostname github.com --git-protocol https"
	}
	return &runnerCheckoutError{message: message, summary: reason + ": " + summary, fix: fix, cause: cause}
}
