package runner

import (
	"errors"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/forgeavailability"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestClassifyForgeDeliverableError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		operationClass string
		operation      string
		message        string
		approvalDenied bool
		wantClass      string
		wantTyped      bool
	}{
		{name: "git 503", operation: "git push", message: "HTTP 503: unavailable", wantClass: forgeavailability.ClassServer, wantTyped: true},
		{name: "git timeout", operation: "git push", message: "operation timed out", wantClass: forgeavailability.ClassTimeout, wantTyped: true},
		{name: "git DNS", operation: "git push", message: "Could not resolve host: github.com", wantClass: forgeavailability.ClassTransport, wantTyped: true},
		{name: "pull request 502", operation: "codex_apps/github.create_pull_request", message: "HTTP 502: bad gateway", wantClass: forgeavailability.ClassServer, wantTyped: true},
		{name: "pull request approval denied", operationClass: "pull_request", operation: "codex_apps/github.create_pull_request", message: "tool approval declined", approvalDenied: true, wantClass: forgeavailability.ClassTransport, wantTyped: true},
		{name: "non fast forward", operation: "git push", message: "[rejected] feature -> feature (non-fast-forward)"},
		{name: "forbidden", operation: "git push", message: "HTTP 403: forbidden"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			operationClass := tt.operationClass
			if operationClass == "" {
				operationClass = "push"
			}
			deliverableErr := &DeliverableCommandError{
				OperationClass: operationClass,
				Operation:      tt.operation,
				Status:         "failed",
				Message:        tt.message,
				ApprovalDenied: tt.approvalDenied,
			}
			got := classifyForgeDeliverableError(deliverableErr, "github.com", false)
			availabilityErr, typed := forgeavailability.As(got)
			if typed != tt.wantTyped {
				t.Fatalf("typed = %v, want %v; error = %v", typed, tt.wantTyped, got)
			}
			if !tt.wantTyped {
				if !errors.Is(got, deliverableErr) {
					t.Fatalf("error = %v, want original deliverable failure", got)
				}
				return
			}
			if availabilityErr.Class != tt.wantClass || availabilityErr.Scope.Host != "github.com" {
				t.Fatalf("forge error = %#v, want class %q on github.com", availabilityErr, tt.wantClass)
			}
		})
	}
}

func TestCompoundPushCLIAuth(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"git push", "post-push command", "gh pr view"} {
		t.Run(operation, func(t *testing.T) {
			failure := &DeliverableCommandError{Operation: operation, Message: "32bbf98..9773c9e HEAD -> detent/example\nlist pull request labels: exit status 4: To get started with GitHub CLI, please run: gh auth login"}
			got := classifyForgeDeliverableError(failure, "github.com", true)
			if _, ok := forgeavailability.As(got); ok {
				t.Fatalf("opened outage: %v", got)
			}
			if _, ok := AsWorkerGitHubTokenResolutionError(got); !ok {
				t.Fatalf("not instance token resolution: %v", got)
			}
			if !errors.Is(got, failure) {
				t.Fatal("lost command evidence")
			}
		})
	}
}

func TestForgeDeliverableHostProvenance(t *testing.T) {
	t.Parallel()
	for _, detail := range []string{"Authentication failed", "HTTP 503: unavailable"} {
		t.Run(detail, func(t *testing.T) {
			failure := &DeliverableCommandError{OperationClass: "push", Operation: "git push", Arguments: "git push && curl https://detent.dev/status", Message: detail}
			got := classifyForgeDeliverableError(failure, "github.com", false)
			outage, ok := forgeavailability.As(got)
			if !ok || outage.Scope.Host != "github.com" {
				t.Fatalf("outage = %#v", outage)
			}
		})
	}
}

func TestWorkerCredentialBlockerError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		message            string
		want               bool
		wantApprovalDenied bool
	}{
		{name: "reported missing authentication", message: "Blocked by missing GitHub authentication.\n\n`gh issue view` and `gh pr view` fail.", want: true},
		{name: "credential detail after generic blocker heading", message: "Blocked.\n\nGitHub authentication is unavailable, so `gh issue view` fails.", want: true},
		{name: "reported disabled credential policy", message: "Work is blocked: GitHub credential injection is disabled for this worker.", want: true},
		{name: "reported git credential failure", message: "Blocked because git push failed: could not read username for HTTPS remote.", want: true},
		{name: "budget scheduler question", message: "Should we replace project timers with a credential-scoped scheduler using GitHub's rate-budget reset window?"},
		{name: "would enable", message: "Would you enable GitHub connector write access?", want: true, wantApprovalDenied: true},
		{name: "manually open", message: "Could you manually open the PR?", want: true, wantApprovalDenied: true},
		{name: "can I open manually", message: "Can I open the PR manually?", want: true, wantApprovalDenied: true},
		{name: "manual design", message: "Should workers manually open the PR?"},
		{name: "enable design", message: "Should we enable GitHub connector write access?"},
		{name: "credential design question", message: "Should GitHub authentication use one credential per project?"},
		{name: "authentication support question", message: "GitHub authentication failed; can you repair it?", want: true, wantApprovalDenied: true},
		{name: "missing credential support question", message: "GitHub credentials are unavailable; can you restore worker access?", want: true, wantApprovalDenied: true},
		{name: "connector write question", message: "Could you enable GitHub connector write access or open the PR manually?", want: true, wantApprovalDenied: true},
		{name: "successful fix mentioning incident", message: "Fixed the path that previously reported Blocked by missing GitHub authentication."},
		{name: "unrelated blocker", message: "Blocked by an ambiguous product decision."},
		{name: "unrelated authentication blocker", message: "Blocked because authentication is required for the private package registry."},
		{name: "credential diagnosis without blocker", message: "GitHub authentication was missing, so I configured the worker and completed the change."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := workerCredentialBlockerError(tt.message)
			if (err != nil) != tt.want {
				t.Fatalf("workerCredentialBlockerError() = %v, want error %t", err, tt.want)
			}
			if err != nil && !IsDeliverableConfigurationError(err) {
				t.Fatalf("IsDeliverableConfigurationError(%v) = false, want true", err)
			}
			if err != nil {
				var deliverableErr *DeliverableCommandError
				if !errors.As(err, &deliverableErr) || !forgeavailability.WriteOperation(deliverableErr.Operation) {
					t.Fatalf("workerCredentialBlockerError() = %#v, want classified write operation", err)
				}
				if deliverableErr.ApprovalDenied != tt.wantApprovalDenied {
					t.Fatalf("ApprovalDenied = %t, want %t", deliverableErr.ApprovalDenied, tt.wantApprovalDenied)
				}
			}
		})
	}
}

func TestBuildRunPromptSkipsForgeRetryOnNativeTracker(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		trackerKind   string
		wantRetryText bool
		wantBranch    string
	}{
		{
			name:          "github tracker uses forge retry prompt",
			trackerKind:   config.TrackerGitHub,
			wantRetryText: true,
			wantBranch:    "detent/example_1998",
		},
		{
			name:          "native tracker ignores pull request forge retry",
			trackerKind:   config.TrackerHubNative,
			wantRetryText: false,
			wantBranch:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Default()
			cfg.Tracker.Kind = tt.trackerKind
			req := &RunRequest{
				Issue: connector.Issue{
					ID:         "wi_1998",
					Identifier: "example-org/example-project#1998",
					Title:      "Example issue",
					State:      "Rework",
				},
				ForgeRetry: &ForgeRetry{
					Host:      "github.com",
					Operation: "create_pull_request",
					Branch:    "detent/example_1998",
				},
			}
			prompt, err := buildRunPrompt(config.Workflow{Config: cfg, Prompt: "Implement {{ .Issue.Title }}."}, req, RunModeImplement, PromptOptions{}, workspace.MergePrepareResult{})
			if err != nil {
				t.Fatalf("buildRunPrompt() error = %v", err)
			}
			gotRetry := strings.Contains(prompt, "Retry only the deliverable write")
			if gotRetry != tt.wantRetryText {
				t.Fatalf("prompt contains forge retry = %t, want %t (prompt=%q)", gotRetry, tt.wantRetryText, prompt)
			}
			if req.deliverableRecoveryBranch != tt.wantBranch {
				t.Fatalf("deliverableRecoveryBranch = %q, want %q", req.deliverableRecoveryBranch, tt.wantBranch)
			}
		})
	}
}
