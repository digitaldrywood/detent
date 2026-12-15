package requirements

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

const (
	defaultVersionTimeout = 2 * time.Second
	maxVersionOutputBytes = 64 * 1024
)

var versionTokenPattern = regexp.MustCompile(`\b(?:v|go)?([0-9]+(?:\.[0-9]+){1,3})\b`)

type Evaluator struct {
	GOOS           string
	GOARCH         string
	LookPath       func(file string) (string, error)
	RunVersion     func(ctx context.Context, binaryPath string, args ...string) (string, error)
	VersionTimeout time.Duration
	Now            func() time.Time
}

func (e Evaluator) Evaluate(ctx context.Context, projectID string, reqs config.Requirements) []runnerauth.Problem {
	normalized := reqs.Normalized()
	if normalized.IsZero() {
		return nil
	}

	goos := strings.ToLower(strings.TrimSpace(e.GOOS))
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.ToLower(strings.TrimSpace(e.GOARCH))
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	nowFn := e.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	osOK := len(normalized.OS) == 0 || slices.Contains(normalized.OS, goos)
	archOK := len(normalized.Arch) == 0 || slices.Contains(normalized.Arch, goarch)
	if !osOK || !archOK {
		required := formatPlatformRequirement(normalized.OS, normalized.Arch)
		problem := runnerauth.NewProblem("platform_incompatible")
		problem.ProjectID = projectID
		problem.Subject = "platform"
		problem.Check = "os/arch"
		problem.Message = fmt.Sprintf("unsupported platform %s/%s: requires %s", goos, goarch, required)
		problem.FixHint = fmt.Sprintf("Remove this project from this %s/%s runner or enroll a runner matching %s.", goos, goarch, required)
		problem.ReportedAt = now
		return runnerauth.MergeProblems(nil, []runnerauth.Problem{problem}, now)
	}

	lookPath := e.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	runVersion := e.RunVersion
	if runVersion == nil {
		runVersion = RunVersionCommand
	}
	timeout := e.VersionTimeout
	if timeout <= 0 {
		timeout = defaultVersionTimeout
	}

	var problems []runnerauth.Problem
	for _, tool := range normalized.Tools {
		if !toolApplies(tool, goos, goarch) {
			continue
		}
		installCmd := tool.Install.ForOS(goos)
		if !config.IsValidRequirementToolName(tool.Name) {
			problem := runnerauth.NewProblem("tool_missing")
			problem.ProjectID = projectID
			problem.Subject = tool.Name
			problem.Check = "requirements"
			problem.Message = "invalid required tool name"
			problem.FixHint = "Fix the tool name in detent.yaml requirements."
			problem.ReportedAt = now
			problems = append(problems, problem)
			continue
		}

		binaryPath, err := lookPath(tool.Name)
		if err != nil || strings.TrimSpace(binaryPath) == "" {
			problem := runnerauth.NewProblem("tool_missing")
			problem.ProjectID = projectID
			problem.Subject = tool.Name
			problem.Check = "requirements"
			problem.Message = "missing required tool " + tool.Name
			problem.FixCommand = installCmd
			if installCmd != "" {
				problem.FixHint = fmt.Sprintf("Install %s on this %s runner and let the next heartbeat refresh readiness.", tool.Name, goos)
			} else {
				problem.FixHint = fmt.Sprintf("Install %s on this %s runner host.", tool.Name, goos)
			}
			problem.ReportedAt = now
			problems = append(problems, problem)
			continue
		}

		if tool.MinVersion == "" {
			continue
		}
		actualVersion, ok := probeToolVersion(ctx, binaryPath, timeout, runVersion)
		if !ok {
			problem := runnerauth.NewProblem("tool_missing")
			problem.ProjectID = projectID
			problem.Subject = tool.Name
			problem.Check = "requirements"
			problem.Message = fmt.Sprintf("could not verify %s version >= %s", tool.Name, tool.MinVersion)
			problem.FixCommand = installCmd
			problem.FixHint = fmt.Sprintf("Install or upgrade %s to at least %s on this %s runner.", tool.Name, tool.MinVersion, goos)
			problem.ReportedAt = now
			problems = append(problems, problem)
			continue
		}
		if CompareVersions(actualVersion, tool.MinVersion) < 0 {
			problem := runnerauth.NewProblem("tool_missing")
			problem.ProjectID = projectID
			problem.Subject = tool.Name
			problem.Check = "requirements"
			problem.Message = fmt.Sprintf("version %s is below required %s", actualVersion, tool.MinVersion)
			problem.FixCommand = installCmd
			problem.FixHint = fmt.Sprintf("Upgrade %s to at least %s on this %s runner.", tool.Name, tool.MinVersion, goos)
			problem.ReportedAt = now
			problems = append(problems, problem)
		}
	}

	if len(problems) == 0 {
		return nil
	}
	return runnerauth.MergeProblems(nil, problems, now)
}

func toolApplies(tool config.ToolRequirement, goos, goarch string) bool {
	if len(tool.OS) > 0 && !slices.Contains(tool.OS, goos) {
		return false
	}
	if len(tool.Arch) > 0 && !slices.Contains(tool.Arch, goarch) {
		return false
	}
	return true
}

func formatPlatformRequirement(oses, arches []string) string {
	switch {
	case len(oses) > 0 && len(arches) > 0:
		return strings.Join(oses, "|") + "/" + strings.Join(arches, "|")
	case len(oses) > 0:
		return strings.Join(oses, ", ")
	default:
		return strings.Join(arches, ", ")
	}
}

func probeToolVersion(ctx context.Context, binaryPath string, timeout time.Duration, runVersion func(context.Context, string, ...string) (string, error)) (string, bool) {
	probes := [][]string{
		{"--version"},
		{"version"},
		{"-version"},
	}
	for _, args := range probes {
		if ctx.Err() != nil {
			return "", false
		}
		probeCtx, cancel := context.WithTimeout(ctx, timeout)
		output, err := runVersion(probeCtx, binaryPath, args...)
		cancel()
		if err != nil {
			continue
		}
		if version, ok := ExtractVersion(output); ok {
			return version, true
		}
	}
	return "", false
}

func RunVersionCommand(ctx context.Context, binaryPath string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, binaryPath, args...)
	var out limitedBuffer
	out.limit = maxVersionOutputBytes
	cmd.Stdout = &out
	cmd.Stderr = &out
	runErr, cleanupErr := procgroup.RunOwned(ctx, cmd)
	if runErr != nil {
		return out.String(), runErr
	}
	return out.String(), cleanupErr
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = b.buf.Write(p[:remaining])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}

func ExtractVersion(output string) (string, bool) {
	match := versionTokenPattern.FindStringSubmatch(output)
	if len(match) < 2 {
		return "", false
	}
	return match[1], true
}

func CompareVersions(actual, required string) int {
	a := parseVersionParts(actual)
	b := parseVersionParts(required)
	n := max(len(a), len(b))
	for i := range n {
		var av, bv int
		if i < len(a) {
			av = a[i]
		}
		if i < len(b) {
			bv = b[i]
		}
		if av < bv {
			return -1
		}
		if av > bv {
			return 1
		}
	}
	return 0
}

func parseVersionParts(raw string) []int {
	trimmed := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if trimmed == "" {
		return nil
	}
	segments := strings.Split(trimmed, ".")
	parts := make([]int, 0, len(segments))
	for _, seg := range segments {
		v, err := strconv.Atoi(seg)
		if err != nil {
			return parts
		}
		parts = append(parts, v)
	}
	return parts
}
