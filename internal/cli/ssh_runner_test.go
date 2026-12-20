package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/connector"
	gatepkg "github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/gobudget"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/procgroup"
	runnerpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/serviceapi"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestSSHServiceProxyKeepsCentralAuthority(t *testing.T) {
	central := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/workpad?issue=3239" || r.Header.Get("Authorization") != "Bearer project-scoped" {
			t.Errorf("unexpected service request: %s %v", r.URL, r.Header)
		}
		w.Header().Set("X-Owner", "central")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("recorded"))
	}))
	defer central.Close()
	r := &sshRunner{connection: serviceapi.Connection{Address: central.URL}}
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	owner := runnerpkg.NewSSHPeer(t.Context(), left, left, func(ctx context.Context, _ string, args []json.RawMessage) (any, error) {
		return r.forwardService(ctx, args)
	})
	defer owner.Close()
	worker := runnerpkg.NewSSHPeer(t.Context(), right, right, nil)
	defer worker.Close()
	address, closeProxy, err := serveSSHService(t.Context(), worker)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProxy()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+address+"/workpad?issue=3239", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer project-scoped")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusAccepted || response.Header.Get("X-Owner") != "central" || string(body) != "recorded" {
		t.Fatalf("service response: %+v %q %v", response, body, err)
	}
}

func TestFencedSSHBootstrapReportsTurnStartRefusal(t *testing.T) {
	scratch := filepath.Join(t.TempDir(), "unusable")
	if err := os.WriteFile(scratch, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", scratch)
	left, right := net.Pipe()
	finished := make(chan error, 1)
	go func() {
		finished <- RunSSHWorker(t.Context(), right, right, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	t.Cleanup(func() {
		_ = left.Close()
		_ = right.Close()
		if err := <-finished; err != nil {
			t.Error(err)
		}
	})
	peer := runnerpkg.NewSSHPeer(t.Context(), left, left, nil)
	defer peer.Close()
	var response runnerpkg.SSHRunResponse
	err := peer.Call(t.Context(), "run", &response, sshBootstrap{
		Local: true, Version: runnerpkg.SSHProtocolVersion,
		Run: runnerpkg.SSHRunRequest{
			Native: true, AttemptWorker: true, Recovery: &tracker.NativeRecovery{},
			Request: runnerpkg.RunRequest{AttemptWorkspace: workspace.AttemptWorkspace{
				Organization: "org_example", Project: "prj_example", Attempt: "attempt_00000000000000000000000000000001",
			}},
		},
	})
	if err != nil || !errors.Is(response.Err(), runnerpkg.ErrWorkspacePreparation) {
		t.Fatalf("bootstrap failure = %v, response = %v", err, response.Err())
	}
	if !response.Result.TurnStartRefused || response.Result.TurnStarted {
		t.Fatal("bootstrap failure did not report that no provider turn started")
	}
}

func TestLocalWorkerOwnedCommandSessionProtocol(t *testing.T) {
	for _, test := range []struct {
		name      string
		extension string
		want      []string
	}{
		{"develop controller", "", []string{"store.StartSession", "local.register", "local.reaped", "store.FinishSession"}},
		{"combined controller", fmt.Sprintf(", \"CombinedSessionProtocol\": %d", runnerpkg.SSHProtocolVersion), []string{"local.start", "local.finish"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var boot sshBootstrap
			raw := fmt.Sprintf(`{"Local": true, "Version": %d%s}`, runnerpkg.SSHProtocolVersion, test.extension)
			if err := json.Unmarshal([]byte(raw), &boot); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			effect := filepath.Join(root, ".git")
			left, right := net.Pipe()
			t.Cleanup(func() {
				_ = left.Close()
				_ = right.Close()
			})
			var methods []string
			var methodsMu sync.Mutex
			controller := runnerpkg.NewSSHPeer(t.Context(), left, left, func(_ context.Context, method string, args []json.RawMessage) (any, error) {
				methodsMu.Lock()
				defer methodsMu.Unlock()
				methods = append(methods, method)
				if len(methods) > len(test.want) || !slices.Equal(methods, test.want[:len(methods)]) {
					return nil, fmt.Errorf("controller does not support %s at this point", method)
				}
				switch method {
				case "store.StartSession":
					var start store.SessionStart
					if err := json.Unmarshal(args[0], &start); err != nil || start.Worker != nil {
						return nil, errors.New("legacy start carried a process")
					}
					return int64(77), nil
				case "local.start", "local.register":
					var worker *store.WorkerProcessRegistration
					if method == "local.start" {
						var start store.SessionStart
						if err := json.Unmarshal(args[0], &start); err != nil {
							return nil, err
						}
						worker = start.Worker
					} else {
						worker = new(store.WorkerProcessRegistration)
						if err := json.Unmarshal(args[1], worker); err != nil {
							return nil, err
						}
					}
					if _, err := os.Stat(effect); !errors.Is(err, os.ErrNotExist) || worker == nil || worker.PID <= 0 || worker.StartKey == "" {
						return nil, errors.New("command release did not wait for process registration")
					}
					if method == "local.start" {
						return struct{ ID int64 }{77}, nil
					}
					return nil, nil
				}
				return nil, nil
			})
			defer controller.Close()
			worker := runnerpkg.NewSSHPeer(t.Context(), right, right, nil)
			defer worker.Close()
			request := runnerpkg.RunRequest{
				Issue:            connector.Issue{ID: "example"},
				AttemptWorkspace: workspace.AttemptWorkspace{Organization: "org_example", Project: "prj_example", Attempt: "attempt_00000000000000000000000000000001"},
			}
			sources := &runnerpkg.SSHExecutionSources{}
			ctx := sources.BindWorkerProcesses(t.Context(), "prj_example", boot.sessionStore(worker), request)
			ctx, finish := (runnerpkg.AgentProcessRequest{Workspace: root}).OwnProviderLaunch(ctx)
			cmd := exec.CommandContext(ctx, "git", "init")
			cmd.Dir = root
			procgroup.Configure(ctx, cmd)
			t.Cleanup(func() {
				if cmd.Process != nil && cmd.ProcessState == nil {
					_ = procgroup.TerminateTree(cmd, procgroup.GroupID(cmd))
					_ = procgroup.Wait(cmd)
				}
			})
			err := procgroup.StartAuthorized(ctx, cmd)
			if err == nil {
				err = procgroup.Wait(cmd)
			}
			if err := finish(err); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(effect); err != nil {
				t.Fatalf("owned command did not run: %v", err)
			}
			methodsMu.Lock()
			defer methodsMu.Unlock()
			if !slices.Equal(methods, test.want) {
				t.Fatalf("session lifecycle = %v, want %v", methods, test.want)
			}
		})
	}
}

func TestSSHProbeRequiresProvidedScratch(t *testing.T) {
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, "")
	}
	if SSHWorkerReady() {
		t.Fatal("host without scratch was available")
	}
}

func TestSSHHelperProcess(t *testing.T) {
	mode := os.Getenv("DETENT_SSH_TEST_HELPER")
	if mode == "" {
		return
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	switch mode {
	case "worker":
		err := RunSSHWorker(context.Background(), os.Stdin, os.Stdout, logger)
		_ = os.WriteFile(filepath.Join(os.Getenv("HOME"), "worker-finished"), []byte("finished"), 0o600)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "transport":
		executable, err := os.Executable()
		if err != nil {
			os.Exit(1)
		}
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestSSHHelperProcess$")
		cmd.Env = append(os.Environ(), "DETENT_SSH_TEST_HELPER=worker")
		childInput, err := cmd.StdinPipe()
		if err != nil {
			os.Exit(1)
		}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		go func() { _, _ = io.Copy(childInput, os.Stdin); _ = childInput.Close() }()
		if err := cmd.Run(); err != nil {
			os.Exit(1)
		}
	case "probe-v2":
		fmt.Fprintln(os.Stdout, 2)
	case "probe":
		if !SSHWorkerReady() {
			os.Exit(1)
		}
		fmt.Fprintln(os.Stdout, runnerpkg.SSHProtocolVersion)
	case "provider":
		if err := sshTestProvider(t.Context()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	os.Exit(0)
}

func sshGitHubCLIHelper() {
	if len(os.Args) >= 3 && os.Args[1] == "auth" && os.Args[2] == "token" {
		if _, err := os.Stat(filepath.Join(os.Getenv("GH_CONFIG_DIR"), "hosts.yml")); err != nil {
			os.Exit(1)
		}
		fmt.Fprint(os.Stdout, "fixture-token")
	}
	os.Exit(0)
}

func sshTestProvider(ctx context.Context) error {
	decoder, encoder := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var message struct {
			ID     json.RawMessage
			Method string
			Params struct {
				Cwd         string `json:"cwd"`
				Sandbox     string `json:"sandbox"`
				Permissions string `json:"permissions"`
			}
		}
		if err := decoder.Decode(&message); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		var result any
		switch message.Method {
		case "initialized":
			continue
		case "initialize":
			result = map[string]any{"userAgent": "isolated-ssh-fixture"}
		case "model/list":
			result = map[string]any{"data": []any{map[string]any{"id": "fixture", "model": "fixture", "isDefault": true, "supportedReasoningEfforts": []any{map[string]any{"reasoningEffort": "high"}}}}, "nextCursor": nil}
		case "config/read":
			result = map[string]any{"config": map[string]any{"model_provider": "openai"}}
		case "account/read":
			result = map[string]any{"account": map[string]any{"type": "chatgpt", "planType": "plus"}, "requiresOpenaiAuth": false}
		case "thread/read":
			if os.Getenv("DETENT_SSH_TEST_REVIEW_FAILURE") == "1" {
				if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": message.ID, "error": map[string]any{"code": -32602, "message": "thread not resumable"}}); err != nil {
					return err
				}
				continue
			}
			result = map[string]any{"thread": map[string]any{"id": "remote-thread", "turns": []any{map[string]any{"id": "remote-turn", "status": "completed"}}}}
		case "thread/start", "thread/resume":
			if expected := os.Getenv("DETENT_SSH_TEST_SANDBOX"); expected != "" {
				if expected == "sandbox" {
					if message.Params.Permissions != "detent-runner" || message.Params.Sandbox != "" {
						return fmt.Errorf("claim sandbox lost: sandbox=%q permissions=%q", message.Params.Sandbox, message.Params.Permissions)
					}
				} else if message.Params.Sandbox != expected && message.Params.Sandbox != "read-only" {
					return fmt.Errorf("claim sandbox = %q, want %q", message.Params.Sandbox, expected)
				}
			}
			result = map[string]any{"thread": map[string]any{"id": "remote-thread"}}
		case "turn/start":
			if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": map[string]any{"turn": map[string]any{"id": "remote-turn"}}}); err != nil {
				return err
			}
			if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": "turn/started", "params": map[string]any{"threadId": "remote-thread", "turn": map[string]any{"id": "remote-turn", "status": "inProgress"}}}); err != nil {
				return err
			}
			if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), "hold-worker")); err == nil {
				_, err = io.Copy(io.Discard, os.Stdin)
				return err
			}
			_, featureErr := os.Stat(filepath.Join(message.Params.Cwd, "feature.txt"))
			reviewFailure := os.Getenv("DETENT_SSH_TEST_REVIEW_FAILURE") == "1" && featureErr == nil
			if !reviewFailure {
				if err := os.WriteFile(filepath.Join(message.Params.Cwd, "feature.txt"), []byte("remote worker\n"), 0o644); err != nil {
					return err
				}
				for _, args := range [][]string{{"add", "feature.txt"}, {"-c", "user.name=SSH fixture", "-c", "user.email=ssh@example.test", "commit", "-m", "remote fixture"}, {"push", "origin", "HEAD"}} {
					cmd := exec.CommandContext(ctx, "git", args...)
					cmd.Dir = message.Params.Cwd
					if data, err := cmd.CombinedOutput(); err != nil {
						return fmt.Errorf("git fixture: %w: %s", err, data)
					}
				}
				gate := exec.CommandContext(ctx, "sh", "-c", os.Getenv("DETENT_SSH_TEST_GATE"))
				gate.Dir = message.Params.Cwd
				if err := gate.Run(); err != nil {
					return fmt.Errorf("remote gate: %w", err)
				}
			}
			finalMessage := "Finished remote work."
			if os.Getenv("DETENT_SSH_TEST_REVIEW_FAILURE") == "1" {
				finalMessage += "\n```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```"
			}
			if reviewFailure {
				finalMessage = "malformed source-review output"
			}
			for _, notification := range []map[string]any{
				{"jsonrpc": "2.0", "method": "item/agentMessage/delta", "params": map[string]any{"threadId": "remote-thread", "turnId": "remote-turn", "itemId": "final", "delta": finalMessage}},
				{"jsonrpc": "2.0", "method": "thread/tokenUsage/updated", "params": map[string]any{"threadId": "remote-thread", "turnId": "remote-turn", "tokenUsage": map[string]any{"total": map[string]any{"inputTokens": 10, "outputTokens": 5, "totalTokens": 15}}}},
				{"jsonrpc": "2.0", "method": "turn/completed", "params": map[string]any{"threadId": "remote-thread", "turn": map[string]any{"id": "remote-turn", "status": "completed"}}},
			} {
				if err := encoder.Encode(notification); err != nil {
					return err
				}
			}
			continue
		case "turn/interrupt":
			result = map[string]any{}
		default:
			return fmt.Errorf("unexpected fixture method: %s", message.Method)
		}
		if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": result}); err != nil {
			return err
		}
	}
}

func TestSSHWorkerLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping SSH worker subprocess integration test in -short mode")
	}
	t.Run("reject protocol v2", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		run := &sshRunner{command: func(ctx context.Context, _, command string) *exec.Cmd {
			if command != "detent "+SSHProbeArgument {
				t.Fatalf("incompatible worker dispatched: %s", command)
			}
			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestSSHHelperProcess$")
			cmd.Env = append(os.Environ(), "DETENT_SSH_TEST_HELPER=probe-v2")
			return cmd
		}}
		if run.WorkerHostAvailable(ctx, "fixture-v2") {
			t.Fatal("worker without the security audit contract remained eligible")
		}
		left, right := net.Pipe()
		defer left.Close()
		defer right.Close()
		finished := make(chan error, 1)
		go func() {
			finished <- RunSSHWorker(ctx, right, right, slog.New(slog.NewTextHandler(io.Discard, nil)))
		}()
		peer := runnerpkg.NewSSHPeer(ctx, left, left, nil)
		defer peer.Close()
		var response runnerpkg.SSHRunResponse
		if err := peer.Call(ctx, "run", &response, sshBootstrap{Version: 2}); err == nil || !strings.Contains(err.Error(), "incompatible SSH worker protocol") {
			t.Fatalf("old bootstrap reached execution: %v", err)
		}
		if err := left.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-finished:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("incompatible worker did not stop")
		}
	})
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%t", native), func(t *testing.T) { testSSHWorkerLifecycle(t, false, native, isolation.NativeTrusted) })
	}
	if isolation.SandboxAvailable() {
		t.Run("sandbox claim", func(t *testing.T) { testSSHWorkerLifecycle(t, false, false, isolation.Sandbox) })
	}
	t.Run("native source producer parse failure", func(t *testing.T) { testSSHWorkerLifecycle(t, false, true, isolation.NativeTrusted, true) })
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		t.Run("local ephemeral execution", func(t *testing.T) { testSSHWorkerLifecycle(t, false, true, isolation.NativeTrusted, false, true) })
	}
}

func testSSHWorkerLifecycle(t *testing.T, useSSH, native bool, tier string, producerFailure ...bool) {
	t.Helper()
	goRoot, err := exec.CommandContext(t.Context(), "go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatalf("resolve fixture Go toolchain: %v", err)
	}
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("PATH", filepath.Join(strings.TrimSpace(string(goRoot)), "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	root := t.TempDir()
	localHome, remoteHome := filepath.Join(root, "local"), filepath.Join(root, "remote")
	for _, path := range []string{localHome, remoteHome, filepath.Join(root, "bin")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", localHome)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", localHome)
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_CONFIG_COUNT"} {
		t.Setenv(name, "")
		if strings.HasPrefix(name, "GIT_") {
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	git := func(path string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = path
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	bare := filepath.Join(root, "origin.git")
	git(root, "init", "--bare", bare)
	source := filepath.Join(localHome, "projects", "repo")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	git(source, "init", "-b", "develop")
	if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("fixture\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(source, "add", "README.md")
	git(source, "-c", "user.name=fixture", "-c", "user.email=fixture@example.test", "commit", "-m", "initial")
	git(source, "remote", "add", "origin", bare)
	git(source, "push", "origin", "develop")
	git(root, "--git-dir", bare, "symbolic-ref", "HEAD", "refs/heads/develop")
	remoteSource := filepath.Join(remoteHome, "projects", "repo")
	if err := os.MkdirAll(filepath.Dir(remoteSource), 0o700); err != nil {
		t.Fatal(err)
	}
	git(root, "clone", "-b", "develop", bare, remoteSource)
	// Fake gh reads the same private hosts.yml as the production GitHub CLI.
	// Use a native executable: Go launches gh directly, without a shell to
	// interpret a script or batch file on Windows.
	ghName := "gh"
	if runtime.GOOS == "windows" {
		ghName += ".exe"
	}
	gh, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", ghName), gh, 0o700); err != nil {
		t.Fatal(err)
	}
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/graphql" {
			io.WriteString(w, `{"data":{"viewer":{"databaseId":123,"id":"fixture","login":"fixture"}}}`)
			return
		}
		fmt.Fprintf(w, `{"resources":{"core":{"limit":5000,"used":10,"remaining":4990,"reset":%d}}}`, time.Now().Add(time.Hour).Unix())
	}))
	t.Cleanup(github.Close)
	cfg := config.Default()
	cfg.Workspace.Root = filepath.Join(localHome, "workspaces")
	cfg.Workspace.SourceRoot = source
	cfg.Workspace.AutoBranch = true
	cfg.Worker.SSHHosts = []string{"fixture-remote", "local"}
	cfg.Worker.GitHubToken = "fixture-token"
	cfg.Tracker.Kind = config.TrackerGitHub
	cfg.Tracker.APIKey = "fixture-token"
	cfg.Tracker.Endpoint = github.URL + "/graphql"
	cfg.Agent.MaxTurns = 1
	cfg.Agent.MaxSessionDurationMS = 30000
	// The fixture commands use POSIX syntax on every host, including Git's
	// sh on Windows. Native default-shell behavior is covered by shell tests.
	cfg.Codex.Shell = "sh"
	cfg.Hooks.Shell = "sh"
	gate := "test -f \"$HOME/before-run\" && test -f \"$GH_CONFIG_DIR/hosts.yml\" && printf passed > \"$HOME/gate\""
	expectedSandbox := "danger-full-access"
	if tier == isolation.Sandbox {
		expectedSandbox = "sandbox"
	}
	cfg.Codex.Command = "env DETENT_SSH_TEST_SANDBOX=" + expectedSandbox + " DETENT_SSH_TEST_HELPER=provider DETENT_SSH_TEST_GATE=" + sshQuote(gate) + " " + sshQuote(filepath.ToSlash(executable)) + " -test.run=^TestSSHHelperProcess$"
	failingReview := len(producerFailure) != 0 && producerFailure[0]
	if failingReview {
		repository := "https://github.com/example-org/example-project"
		for _, sourceRoot := range []string{source, remoteSource} {
			git(sourceRoot, "config", "url."+bare+".insteadOf", repository)
			git(sourceRoot, "remote", "set-url", "origin", repository)
		}
		cfg.Codex.Command = "env DETENT_SSH_TEST_REVIEW_FAILURE=1 " + cfg.Codex.Command
		cfg.Gate.AutomatedReview = gatepkg.AutomatedReviewRequired
		cfg.Plan.Enabled = false
		cfg.Agent.MaxTurns = 2
	}
	cfg.Gate.Run = gate
	cfg.Budget.Enabled = false
	cfg.Hooks.AfterCreate = "printf created > \"$HOME/after-create\""
	cfg.Hooks.BeforeRun = "printf before > \"$HOME/before-run\""
	cfg.Hooks.AfterRun = "printf after > \"$HOME/after-run\""
	sessions := &memorySessions{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	built, err := buildRunner(config.Workflow{Config: cfg, Prompt: "Complete the fixture."}, "ssh-fixture", source, globalconfig.Memory{}, gobudget.Budget{}, sessions, logger, serviceapi.Connection{})
	if err != nil {
		t.Fatal(err)
	}
	run := built.(*sshRunner)
	environment := []string{"HOME=" + filepath.ToSlash(remoteHome), "USERPROFILE=" + remoteHome, "TMPDIR=" + root, "PATH=" + filepath.Join(root, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "DETENT_SSH_TEST_HELPER=worker"}
	var lastCommand *exec.Cmd
	var commandMu sync.Mutex
	var commandFactory func(context.Context, string, string) *exec.Cmd
	if useSSH {
		commandFactory = localSSHFixture(t, root, executable, environment)
	} else {
		commandFactory = func(ctx context.Context, host, command string) *exec.Cmd {
			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestSSHHelperProcess$")
			cmd.Env = append(append(os.Environ(), environment...), "DETENT_SSH_TEST_HELPER=transport")
			if command == "detent "+SSHProbeArgument {
				cmd.Env = append(cmd.Env, "DETENT_SSH_TEST_HELPER=probe")
			}
			return cmd
		}
	}
	run.command = func(ctx context.Context, host, command string) *exec.Cmd {
		cmd := commandFactory(ctx, host, command)
		if command != "detent "+SSHProbeArgument {
			commandMu.Lock()
			lastCommand = cmd
			commandMu.Unlock()
		}
		return cmd
	}
	if !run.WorkerHostAvailable(ctx, "fixture-remote") {
		t.Fatal("isolated host was not reachable")
	}
	var updatesMu sync.Mutex
	var updates []runnerpkg.UsageUpdate
	request := runnerpkg.RunRequest{ProjectID: "ssh-fixture", Issue: connector.Issue{ID: "first", Identifier: "fixture#1", Title: "SSH fixture", State: "In Progress", IsolationPolicy: &isolation.Policy{Tier: tier}}, WorkerHost: "fixture-remote", Mode: runnerpkg.RunModeRoutine, Routine: &runnerpkg.RoutineRequest{Name: "ssh", Prompt: "Create and push feature.txt; run the gate."}, OnUsageUpdate: func(update runnerpkg.UsageUpdate) error {
		updatesMu.Lock()
		updates = append(updates, update)
		updatesMu.Unlock()
		return nil
	}}
	local := len(producerFailure) > 1 && producerFailure[1]
	if local {
		artifacts, publish, _ := localWorkerArtifacts(t, true)
		publish("1.0.0")
		run.artifacts = artifacts
		prepared, err := artifacts.Acquire(ctx, workerProtocolPreflight)
		if err != nil {
			t.Fatal(err)
		}
		if err := prepared.Release(); err != nil {
			t.Fatal(err)
		}
		request.WorkerHost = "local"
		t.Setenv("PATH", filepath.Join(root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("DETENT_SSH_TEST_HELPER", "worker")
	}
	if failingReview {
		request.Mode, request.Routine = runnerpkg.RunModeImplement, nil
	}
	var probe *sshNativeProbe
	if native {
		probe = &sshNativeProbe{producerFailure: failingReview}
		request.Execution = probe
	}
	if failingReview {
		request.Mode = runnerpkg.RunModeImplement
		request.Routine = nil
	}
	result, err := run.Run(ctx, request)
	if failingReview {
		if probe == nil {
			t.Fatal("source review failure fixture requires a native publisher")
		}
		if err != nil || probe.outcome != "succeeded" || probe.finished != 1 || result.NativeChange == nil || result.NativeChange.VersionID != "central-version" || result.NativeChange.HeadSHA != probe.lastDiff.HeadSHA || result.NativeChange.Reviewed || result.NativeChange.ImplementationReview != nil || result.NativeChange.Validator != nil || result.NativeChange.ImplementationReviewError != "" || !strings.Contains(result.FinalMessage, "status: complete") || probe.lastDiff.HeadSHA == probe.base {
			t.Fatalf("remote malformed review lost preserved source or recorded invalid review: error=%v outcome=%s finishes=%d change=%+v", err, probe.outcome, probe.finished, result.NativeChange)
		}
		if receipt := probe.sourceValidation; receipt.Command != "" {
			t.Fatalf("source validation ran before failing review settled: %+v", receipt)
		}
		return
	}
	if err != nil {
		t.Fatalf("remote lifecycle: %v", err)
	}
	if result.FinalState != runnerpkg.FinalStateCompleted || result.Tokens.TotalTokens != 15 {
		t.Fatalf("remote result = %+v", result)
	}
	if probe != nil {
		probe.mu.Lock()
		if probe.observations == 0 || probe.guarded != 1 || probe.finished != 1 || probe.journalRoot != cfg.Workspace.Root || probe.bundle.Capture.Head == probe.base || len(probe.bundle.Parts) < 2 || !strings.Contains(string(probe.bundle.Parts[0].Data), "remote worker") || len(probe.lastDiff.Files) != 1 || probe.lastDiff.Files[0].Path != "feature.txt" || !strings.Contains(probe.log, "Finished remote work.") || result.NativeChange == nil || result.NativeChange.ChangeID != "central-change" {
			t.Errorf("lost central native lifecycle: guards=%d finishes=%d diff=%+v bundle=%+v log=%q result=%+v", probe.guarded, probe.finished, probe.lastDiff, probe.bundle, probe.log, result.NativeChange)
		}
		probe.mu.Unlock()
		request.Execution = nil
	}
	if local {
		for _, marker := range []string{"after-create", "before-run", "after-run", "gate"} {
			if _, err := os.Stat(filepath.Join(localHome, marker)); err != nil {
				t.Fatalf("local worker did not finish %s: %v", marker, err)
			}
		}
		if got := git(root, "--git-dir", bare, "show", result.WorkspaceBranch+":feature.txt"); got != "remote worker" {
			t.Fatalf("local worker publication = %q", got)
		}
		active, err := sessions.ListActiveWorkerProcesses(ctx)
		if err != nil || len(active) != 0 {
			t.Fatalf("local provider process journal was not cleaned: %+v %v", active, err)
		}
		return
	}
	for _, marker := range []string{"after-create", "before-run", "after-run", "gate"} {
		if _, err := os.Stat(filepath.Join(remoteHome, marker)); err != nil {
			t.Fatalf("remote %s: %v", marker, err)
		}
		if _, err := os.Stat(filepath.Join(localHome, marker)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("local host affected: %s", marker)
		}
	}
	if got := git(root, "--git-dir", bare, "show", result.WorkspaceBranch+":feature.txt"); got != "remote worker" {
		t.Fatalf("remote push = %q", got)
	}
	updatesMu.Lock()
	for _, update := range updates {
		if update.WorkerProcess.PID != 0 {
			t.Fatal("remote PID reached central process registry")
		}
	}
	updatesMu.Unlock()
	if len(updates) == 0 {
		t.Fatal("no remote usage streamed")
	}
	waitSSHFixtureFile(t, ctx, filepath.Join(remoteHome, "worker-finished"))
	reaped, err := run.ReapWorkspace(ctx, request.Issue)
	if err != nil || reaped.Worktrees != 1 {
		t.Fatalf("remote terminal cleanup: %+v %v", reaped, err)
	}
	if err := os.Remove(filepath.Join(remoteHome, "worker-finished")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteHome, "hold-worker"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	var startOnce sync.Once
	request.Issue.ID, request.Issue.Identifier = "lost", "fixture#2"
	request.OnUsageUpdate = func(update runnerpkg.UsageUpdate) error {
		if update.LastEvent == string(runnerpkg.AgentUpdateTurnStarted) {
			startOnce.Do(func() { close(started) })
		}
		return nil
	}
	supervisor, err := runnerpkg.NewSupervisor(run, runnerpkg.SupervisorConfig{OverloadRetryDelay: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	completed := make(chan runnerpkg.Completion, 1)
	go func() { completed <- supervisor.Run(ctx, request) }()
	select {
	case <-started:
	case completion := <-completed:
		t.Fatalf("worker ended before host-loss fixture: %v", completion.Err)
	case <-ctx.Done():
		t.Fatal("worker never started")
	}
	commandMu.Lock()
	command := lastCommand
	commandMu.Unlock()
	if command == nil || command.Process == nil {
		t.Fatal("host-loss fixture did not capture a running worker command")
	}
	err = command.Process.Kill()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case completion := <-completed:
		if !completion.Retryable || completion.RetryAttempt != request.Attempt && request.Attempt > 0 || !runnerpkg.IsTransientOverload(completion.Err) {
			t.Fatalf("host loss did not use instance retry: %+v", completion)
		}
	case <-ctx.Done():
		t.Fatal("host loss hung the supervisor")
	}
	if run.WorkerHostAvailable(ctx, "fixture-remote") {
		t.Fatal("lost host stayed eligible")
	}
	if !run.WorkerHostAvailable(ctx, "local") {
		t.Fatal("host loss suppressed local execution")
	}
	waitSSHFixtureFile(t, ctx, filepath.Join(remoteHome, "worker-finished"))
	if open := sessions.open(); open != 0 {
		t.Fatalf("host loss left %d open central sessions", open)
	}
	credentials, err := filepath.Glob(filepath.Join(root, "worker-*", "github-cli", "hosts.yml"))
	if err != nil || len(credentials) != 0 {
		t.Fatalf("bootstrap credentials persisted: %v %v", credentials, err)
	}
}

func sshQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }

func waitSSHFixtureFile(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	timer := time.NewTicker(10 * time.Millisecond)
	defer timer.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-timer.C:
		case <-ctx.Done():
			t.Fatalf("remote teardown did not finish: %s", path)
		}
	}
}

func localSSHFixture(t *testing.T, root, executable string, environment []string) func(context.Context, string, string) *exec.Cmd {
	t.Helper()
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		if _, err = os.Stat("/usr/sbin/sshd"); err == nil {
			sshd = "/usr/sbin/sshd"
		} else {
			t.Fatal("local SSH integration requires sshd")
		}
	}
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"host-key", "client-key"} {
		cmd := exec.CommandContext(t.Context(), "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", filepath.Join(root, name))
		if data, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v %s", err, data)
		}
	}
	public, err := os.ReadFile(filepath.Join(root, "client-key.pub"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "authorized_keys"), public, 0o600); err != nil {
		t.Fatal(err)
	}
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	hostKey, err := os.ReadFile(filepath.Join(root, "host-key.pub"))
	if err != nil {
		t.Fatal(err)
	}
	knownHosts := filepath.Join(root, "known_hosts")
	if err := os.WriteFile(knownHosts, []byte(fmt.Sprintf("[127.0.0.1]:%d %s", port, hostKey)), 0o600); err != nil {
		t.Fatal(err)
	}
	configuration := fmt.Sprintf("Port %d\nListenAddress 127.0.0.1\nHostKey %s\nPidFile %s\nAuthorizedKeysFile %s\nUsePAM no\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nStrictModes no\n", port, filepath.Join(root, "host-key"), filepath.Join(root, "sshd.pid"), filepath.Join(root, "authorized_keys"))
	configPath := filepath.Join(root, "sshd.conf")
	if err := os.WriteFile(configPath, []byte(configuration), 0o600); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.Create(filepath.Join(root, "sshd.log"))
	if err != nil {
		t.Fatal(err)
	}
	daemon := exec.CommandContext(t.Context(), sshd, "-D", "-e", "-f", configPath)
	daemon.Stderr = logFile
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = daemon.Process.Kill()
		waitDone := make(chan struct{})
		go func() {
			defer close(waitDone)
			_ = daemon.Wait()
		}()
		select {
		case <-waitDone:
		case <-time.After(5 * time.Second):
			t.Errorf("isolated SSH daemon did not exit after kill")
		}
		_ = logFile.Close()
	})
	factory := func(ctx context.Context, host, command string) *exec.Cmd {
		vars := append([]string(nil), environment...)
		if command == "detent "+SSHProbeArgument {
			vars = append(vars, "DETENT_SSH_TEST_HELPER=probe")
		}
		var remote strings.Builder
		remote.WriteString("env")
		for _, variable := range vars {
			remote.WriteByte(' ')
			remote.WriteString(sshQuote(variable))
		}
		remote.WriteByte(' ')
		remote.WriteString(sshQuote(executable))
		remote.WriteString(" -test.run=^TestSSHHelperProcess$")
		return exec.CommandContext(ctx, "ssh", "-T", "-p", strconv.Itoa(port), "-i", filepath.Join(root, "client-key"), "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile="+knownHosts, "-o", "ConnectTimeout=2", account.Username+"@127.0.0.1", remote.String())
	}
	waitCtx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	testenv.WaitUntil(t, waitCtx, func() error {
		cmd := factory(waitCtx, "fixture", "detent "+SSHProbeArgument)
		output, err := cmd.Output()
		if err == nil && strings.TrimSpace(string(output)) == strconv.Itoa(runnerpkg.SSHProtocolVersion) {
			return nil
		}
		data, _ := os.ReadFile(filepath.Join(root, "sshd.log"))
		return fmt.Errorf("isolated SSH daemon unreachable: %v (%s)", err, strings.TrimSpace(string(data)))
	})
	return factory
}
