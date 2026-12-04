package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/runner/remotecheck"
	"github.com/digitaldrywood/detent/internal/runner/runworkspace"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	runRemoteCheckToolName    = "run_remote_check"
	runRemoteCheckDefaultTime = 20 * time.Minute
)

var scratchRefUnsafe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

type runRemoteCheckArgs struct {
	Command            string `json:"command"`
	RequiredCapability string `json:"required_capability,omitempty"`
	RequiredOS         string `json:"required_os,omitempty"`
	RequiredArch       string `json:"required_arch,omitempty"`
	RequiredGoVersion  string `json:"required_go_version,omitempty"`
}

type runRemoteCheckResponse struct {
	JobID              string `json:"job_id"`
	Status             string `json:"status"`
	ExitCode           *int   `json:"exit_code,omitempty"`
	HeadSHA            string `json:"head_sha"`
	DirtySnapshot      bool   `json:"dirty_snapshot"`
	ReusedReceipt      bool   `json:"reused_receipt"`
	RunnerOS           string `json:"runner_os,omitempty"`
	RunnerArch         string `json:"runner_arch,omitempty"`
	GoVersion          string `json:"go_version,omitempty"`
	FailureAttribution string `json:"failure_attribution,omitempty"`
	OutputSummary      string `json:"output_summary"`
	OutputTruncated    bool   `json:"output_truncated,omitempty"`
}

func (r *Runner) inSessionRemoteCheckTools(req *RunRequest) ([]AgentTool, AgentToolHandler) {
	if req == nil || runworkspace.NormalizeRunMode(req.Mode) != RunModeImplement || r.remoteCheckClient == nil {
		return nil, nil
	}
	tool := AgentTool{
		Name:        runRemoteCheckToolName,
		Description: "Offload a heavy test, lint, or gate command to a warm remote compute/Sprite runner via the Hub. Creates a non-mutating ephemeral commit snapshot if the working tree is dirty, pushes only the Git delta to a SHA-keyed scratch ref, waits for the remote runner to execute the command, and returns the bounded summary and platform receipt metadata.",
		InputSchema: json.RawMessage(`{"type":"object","required":["command"],"properties":{"command":{"type":"string","description":"Shell command to execute on the remote check runner (for example: go test ./internal/hubserver/...)."},"required_capability":{"type":"string","description":"Optional runner capability tag such as gate or sprite."},"required_os":{"type":"string","description":"Optional target GOOS (for example: linux)."},"required_arch":{"type":"string","description":"Optional target GOARCH (for example: amd64)."},"required_go_version":{"type":"string","description":"Optional required Go toolchain version for receipt reuse."}}}`),
	}
	handler := func(ctx context.Context, call AgentToolCall) (AgentToolResult, error) {
		return r.handleRunRemoteCheck(ctx, req, call)
	}
	return []AgentTool{tool}, handler
}

func (r *Runner) handleRunRemoteCheck(ctx context.Context, req *RunRequest, call AgentToolCall) (AgentToolResult, error) {
	var args runRemoteCheckArgs
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return AgentToolResult{Content: fmt.Sprintf("invalid run_remote_check arguments: %v", err), Success: false}, nil
	}
	args.Command = strings.TrimSpace(args.Command)
	args.RequiredCapability = strings.TrimSpace(args.RequiredCapability)
	args.RequiredOS = strings.TrimSpace(args.RequiredOS)
	args.RequiredArch = strings.TrimSpace(args.RequiredArch)
	args.RequiredGoVersion = strings.TrimSpace(args.RequiredGoVersion)
	if args.Command == "" {
		return AgentToolResult{Content: "run_remote_check requires a non-empty command", Success: false}, nil
	}
	workspacePath := ""
	if req.activeWorkspacePath != nil {
		if ptr := req.activeWorkspacePath.Load(); ptr != nil {
			workspacePath = strings.TrimSpace(*ptr)
		}
	}
	if workspacePath == "" {
		return AgentToolResult{Content: "run_remote_check unavailable: active workspace path is not initialized", Success: false}, nil
	}

	checkCtx, cancel := context.WithTimeout(ctx, runRemoteCheckDefaultTime)
	defer cancel()

	snap, err := remotecheck.CreateEphemeralCommit(checkCtx, workspacePath)
	if err != nil {
		return AgentToolResult{Content: fmt.Sprintf("create remote check snapshot: %v", err), Success: false}, nil
	}
	refID := scratchRefUnsafe.ReplaceAllString(strings.TrimSpace(req.Issue.Identifier), "-")
	if refID == "" {
		refID = "work"
	}
	shortSHA := snap.HeadSHA
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}
	scratchRef := "refs/detent/checks/" + refID + "-" + shortSHA
	if err := remotecheck.PushScratchRef(checkCtx, workspacePath, "origin", snap.HeadSHA, scratchRef); err != nil {
		return AgentToolResult{Content: fmt.Sprintf("push remote check snapshot: %v", err), Success: false}, nil
	}

	var nonce [12]byte
	_, _ = rand.Read(nonce[:])
	job, err := remotecheck.SubmitAndWait(checkCtx, r.remoteCheckClient, tracker.RemoteCheckJobSubmitRequest{
		IdempotencyKey:     "rchk-" + shortSHA + "-" + hex.EncodeToString(nonce[:]),
		WorkItemID:         req.Issue.ID,
		HeadSHA:            snap.HeadSHA,
		BaseSHA:            snap.BaseSHA,
		GitRef:             scratchRef,
		Command:            args.Command,
		RequiredCapability: args.RequiredCapability,
		RequiredOS:         args.RequiredOS,
		RequiredArch:       args.RequiredArch,
		RequiredGoVersion:  args.RequiredGoVersion,
		AllowReceiptReuse:  !snap.Dirty && args.RequiredOS != "" && args.RequiredArch != "",
	}, remotecheck.SubmitOptions{})
	if err != nil {
		return AgentToolResult{Content: fmt.Sprintf("remote check job failed: %v", err), Success: false}, nil
	}

	encoded, err := json.Marshal(runRemoteCheckResponse{
		JobID:              job.JobID,
		Status:             job.Status,
		ExitCode:           job.ExitCode,
		HeadSHA:            job.HeadSHA,
		DirtySnapshot:      snap.Dirty,
		ReusedReceipt:      job.ReusedReceipt,
		RunnerOS:           job.RunnerOS,
		RunnerArch:         job.RunnerArch,
		GoVersion:          job.GoVersion,
		FailureAttribution: job.FailureAttribution,
		OutputSummary:      job.OutputSummary,
		OutputTruncated:    job.OutputTruncated,
	})
	if err != nil {
		return AgentToolResult{Content: fmt.Sprintf("encode remote check response: %v", err), Success: false}, nil
	}
	return AgentToolResult{Content: string(encoded), Success: true}, nil
}
