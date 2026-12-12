package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestReleaseValidateSpritesPublishesPlatformStatus(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(root, "scripts", "release-validate-sprites.sh")
	sha := strings.Repeat("a", 40)
	allModes := []string{"app-browser", "full-1", "full-2", "lint-build", "race-1", "race-2"}
	now := time.Now().UTC()
	freshAt := now.Add(-1 * time.Hour).Format(time.RFC3339)
	nearCutoffAt := now.Add(-23 * time.Hour).Format(time.RFC3339)
	expiredAt := now.Add(-25 * time.Hour).Format(time.RFC3339)

	statusesFor := func(modeTimes map[string]string) []map[string]any {
		statuses := make([]map[string]any, 0, len(modeTimes))
		for mode, createdAt := range modeTimes {
			statuses = append(statuses, map[string]any{
				"context":    "sprite-ci/" + mode,
				"state":      "success",
				"created_at": createdAt,
			})
		}
		return statuses
	}

	allExpired := map[string]string{}
	allNearCutoff := map[string]string{}
	mixedFreshAndExpired := map[string]string{}
	cachedLintBuildExpiredNonWindows := map[string]string{}
	for _, mode := range allModes {
		allExpired[mode] = expiredAt
		allNearCutoff[mode] = nearCutoffAt
		if mode == "lint-build" {
			mixedFreshAndExpired[mode] = expiredAt
		} else {
			mixedFreshAndExpired[mode] = freshAt
		}
		if mode == "full-1" {
			cachedLintBuildExpiredNonWindows[mode] = expiredAt
		} else {
			cachedLintBuildExpiredNonWindows[mode] = nearCutoffAt
		}
	}
	mixedFreshAndExpiredWithPlatform := append(statusesFor(mixedFreshAndExpired), map[string]any{
		"context":    "platform-full-ci",
		"state":      "success",
		"created_at": freshAt,
	})
	allNearCutoffWithPlatform := append(statusesFor(allNearCutoff), map[string]any{
		"context":    "platform-full-ci",
		"state":      "success",
		"created_at": nearCutoffAt,
	})

	for _, tt := range []struct {
		name             string
		branch           string
		failMode         string
		existingStatuses []map[string]any
		wantRunModes     []string
		wantContext      string
		wantState        string
		wantPostPlatform bool
		wantDispatch     bool
		wantScriptFailed bool
	}{
		{
			name:             "release branch success publishes scheduled and platform statuses and dispatches finalizer",
			branch:           "release/v1.2",
			wantRunModes:     allModes,
			wantContext:      "scheduled-full-ci",
			wantState:        "success",
			wantPostPlatform: true,
			wantDispatch:     true,
		},
		{
			name:             "develop branch success publishes develop and platform statuses without dispatching finalizer",
			branch:           "develop",
			wantRunModes:     allModes,
			wantContext:      "develop-full-ci",
			wantState:        "success",
			wantPostPlatform: true,
			wantDispatch:     false,
		},
		{
			name:             "lane failure publishes failure for both statuses without dispatching finalizer",
			branch:           "release/v1.2",
			failMode:         "lint-build",
			wantRunModes:     allModes,
			wantContext:      "scheduled-full-ci",
			wantState:        "failure",
			wantPostPlatform: true,
			wantDispatch:     false,
			wantScriptFailed: true,
		},
		{
			name:             "expired green lane statuses are rerun instead of renewing platform status",
			branch:           "release/v1.2",
			failMode:         "lint-build",
			existingStatuses: statusesFor(allExpired),
			wantRunModes:     allModes,
			wantContext:      "scheduled-full-ci",
			wantState:        "failure",
			wantPostPlatform: true,
			wantDispatch:     false,
			wantScriptFailed: true,
		},
		{
			name:             "fresh green lane statuses with fresh platform status are skipped while expired lanes rerun without renewing platform status",
			branch:           "release/v1.2",
			existingStatuses: mixedFreshAndExpiredWithPlatform,
			wantRunModes:     []string{"lint-build"},
			wantContext:      "scheduled-full-ci",
			wantState:        "success",
			wantPostPlatform: false,
			wantDispatch:     true,
		},
		{
			name:             "cached lint-build with expired non-Windows lane and no fresh platform status reruns all lanes before publishing",
			branch:           "release/v1.2",
			existingStatuses: statusesFor(cachedLintBuildExpiredNonWindows),
			wantRunModes:     allModes,
			wantContext:      "scheduled-full-ci",
			wantState:        "success",
			wantPostPlatform: true,
			wantDispatch:     true,
		},
		{
			name:             "all lanes and platform status green 23 hours ago skip lanes without renewing platform status",
			branch:           "release/v1.2",
			existingStatuses: allNearCutoffWithPlatform,
			wantRunModes:     nil,
			wantContext:      "scheduled-full-ci",
			wantState:        "success",
			wantPostPlatform: false,
			wantDispatch:     true,
		},
		{
			name:             "all lanes green 23 hours ago without fresh platform status rerun all lanes before publishing",
			branch:           "release/v1.2",
			existingStatuses: statusesFor(allNearCutoff),
			wantRunModes:     allModes,
			wantContext:      "scheduled-full-ci",
			wantState:        "success",
			wantPostPlatform: true,
			wantDispatch:     true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			binDir := t.TempDir()
			tmpDir := t.TempDir()
			ghLog := filepath.Join(tmpDir, "gh.log")
			flyLog := filepath.Join(tmpDir, "fly.log")
			statusFile := filepath.Join(tmpDir, "status.json")

			statusPayload, err := json.Marshal(map[string]any{
				"statuses": tt.existingStatuses,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(statusFile, statusPayload, 0o600); err != nil {
				t.Fatal(err)
			}

			gitStub := "#!/usr/bin/env bash\nset -euo pipefail\ncase \"${1:-}\" in\n  rev-parse)\n    if [ \"${2:-}\" = \"--show-toplevel\" ]; then printf '%s\\n' \"$FIXTURE_ROOT\"; else printf '%s\\n' \"$FIXTURE_SHA\"; fi\n    ;;\n  fetch)\n    exit 0\n    ;;\n  *)\n    exit 0\n    ;;\nesac\n"
			ghStub := "#!/usr/bin/env bash\nset -euo pipefail\nif [ \"${1:-}\" = \"repo\" ] && [ \"${2:-}\" = \"view\" ]; then\n  printf 'example-org/example-project\\n'\n  exit 0\nfi\nif [ \"${1:-}\" = \"api\" ] && [ \"${2:-}\" != \"-X\" ]; then\n  if [ \"${3:-}\" = \"--jq\" ]; then\n    jq -r \"$4\" \"$FIXTURE_STATUS_FILE\"\n  else\n    cat \"$FIXTURE_STATUS_FILE\"\n  fi\n  exit 0\nfi\nprintf '%s\\n' \"$*\" >> \"$FIXTURE_GH_LOG\"\n"
			flyStub := "#!/usr/bin/env bash\nset -euo pipefail\nfor arg in \"$@\"; do\n  case \"$arg\" in\n    DETENT_MODE=*)\n      mode=\"${arg#DETENT_MODE=}\"\n      printf '%s\\n' \"$mode\" >> \"$FIXTURE_FLY_LOG\"\n      if [ -n \"$FIXTURE_FAIL_MODE\" ] && [ \"$mode\" = \"$FIXTURE_FAIL_MODE\" ]; then\n        exit 1\n      fi\n      ;;\n  esac\ndone\n"

			for name, body := range map[string]string{
				"git": gitStub,
				"gh":  ghStub,
				"fly": flyStub,
			} {
				if err := os.WriteFile(filepath.Join(binDir, name), []byte(body), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			cmd := exec.CommandContext(t.Context(), "bash", scriptPath, tt.branch)
			cmd.Dir = root
			cmd.Env = append(os.Environ(),
				"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"TMPDIR="+tmpDir,
				"FIXTURE_ROOT="+root,
				"FIXTURE_SHA="+sha,
				"FIXTURE_GH_LOG="+ghLog,
				"FIXTURE_FLY_LOG="+flyLog,
				"FIXTURE_STATUS_FILE="+statusFile,
				"FIXTURE_FAIL_MODE="+tt.failMode,
			)
			output, err := cmd.CombinedOutput()
			if (err != nil) != tt.wantScriptFailed {
				t.Fatalf("script err=%v, wantFailed=%v\noutput:\n%s", err, tt.wantScriptFailed, output)
			}

			var gotRunModes []string
			if rawFly, err := os.ReadFile(flyLog); err == nil {
				for line := range strings.SplitSeq(strings.TrimSpace(string(rawFly)), "\n") {
					if line != "" {
						gotRunModes = append(gotRunModes, line)
					}
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("read fly log: %v", err)
			}
			slices.Sort(gotRunModes)
			if !slices.Equal(gotRunModes, tt.wantRunModes) {
				t.Fatalf("ran modes=%v, want=%v\noutput:\n%s", gotRunModes, tt.wantRunModes, output)
			}

			rawLog, err := os.ReadFile(ghLog)
			if err != nil {
				t.Fatalf("read gh log: %v", err)
			}
			logText := string(rawLog)

			wantMainStatus := "api -X POST repos/example-org/example-project/statuses/" + sha + " -f context=" + tt.wantContext + " -f state=" + tt.wantState
			if !strings.Contains(logText, wantMainStatus) {
				t.Fatalf("missing main status %q in gh calls:\n%s", wantMainStatus, logText)
			}

			wantPlatformStatus := "api -X POST repos/example-org/example-project/statuses/" + sha + " -f context=platform-full-ci -f state=" + tt.wantState
			hasPlatformStatus := strings.Contains(logText, wantPlatformStatus)
			if hasPlatformStatus != tt.wantPostPlatform {
				t.Fatalf("posted platform status=%v, want=%v (%q) in gh calls:\n%s", hasPlatformStatus, tt.wantPostPlatform, wantPlatformStatus, logText)
			}
			if !tt.wantPostPlatform && strings.Contains(logText, "context=platform-full-ci") {
				t.Fatalf("unexpected platform-full-ci status post in gh calls:\n%s", logText)
			}

			wantDispatchCall := "workflow run release-finalize.yml --repo example-org/example-project --ref " + tt.branch
			hasDispatch := strings.Contains(logText, wantDispatchCall)
			if hasDispatch != tt.wantDispatch {
				t.Fatalf("dispatch=%v, want=%v in gh calls:\n%s", hasDispatch, tt.wantDispatch, logText)
			}
		})
	}
}
