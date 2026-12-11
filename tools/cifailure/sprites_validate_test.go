package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseValidateSpritesPublishesPlatformStatus(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(root, "scripts", "release-validate-sprites.sh")
	sha := strings.Repeat("a", 40)

	for _, tt := range []struct {
		name             string
		branch           string
		failMode         string
		wantContext      string
		wantState        string
		wantDispatch     bool
		wantScriptFailed bool
	}{
		{
			name:         "release branch success publishes scheduled and platform statuses and dispatches finalizer",
			branch:       "release/v1.2",
			wantContext:  "scheduled-full-ci",
			wantState:    "success",
			wantDispatch: true,
		},
		{
			name:         "develop branch success publishes develop and platform statuses without dispatching finalizer",
			branch:       "develop",
			wantContext:  "develop-full-ci",
			wantState:    "success",
			wantDispatch: false,
		},
		{
			name:             "lane failure publishes failure for both statuses without dispatching finalizer",
			branch:           "release/v1.2",
			failMode:         "lint-build",
			wantContext:      "scheduled-full-ci",
			wantState:        "failure",
			wantDispatch:     false,
			wantScriptFailed: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			binDir := t.TempDir()
			tmpDir := t.TempDir()
			ghLog := filepath.Join(tmpDir, "gh.log")

			gitStub := "#!/usr/bin/env bash\nset -euo pipefail\ncase \"${1:-}\" in\n  rev-parse)\n    if [ \"${2:-}\" = \"--show-toplevel\" ]; then printf '%s\\n' \"$FIXTURE_ROOT\"; else printf '%s\\n' \"$FIXTURE_SHA\"; fi\n    ;;\n  fetch)\n    exit 0\n    ;;\n  *)\n    exit 0\n    ;;\nesac\n"
			ghStub := "#!/usr/bin/env bash\nset -euo pipefail\nif [ \"${1:-}\" = \"repo\" ] && [ \"${2:-}\" = \"view\" ]; then\n  printf 'example-org/example-project\\n'\n  exit 0\nfi\nif [ \"${1:-}\" = \"api\" ] && [ \"${2:-}\" != \"-X\" ]; then\n  exit 0\nfi\nprintf '%s\\n' \"$*\" >> \"$FIXTURE_GH_LOG\"\n"
			flyStub := "#!/usr/bin/env bash\nset -euo pipefail\nfor arg in \"$@\"; do\n  if [ -n \"$FIXTURE_FAIL_MODE\" ] && [ \"$arg\" = \"DETENT_MODE=$FIXTURE_FAIL_MODE\" ]; then\n    exit 1\n  fi\ndone\n"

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
				"FIXTURE_FAIL_MODE="+tt.failMode,
			)
			output, err := cmd.CombinedOutput()
			if (err != nil) != tt.wantScriptFailed {
				t.Fatalf("script err=%v, wantFailed=%v\noutput:\n%s", err, tt.wantScriptFailed, output)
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
			if !strings.Contains(logText, wantPlatformStatus) {
				t.Fatalf("missing platform status %q in gh calls:\n%s", wantPlatformStatus, logText)
			}

			wantDispatchCall := "workflow run release-finalize.yml --repo example-org/example-project --ref " + tt.branch
			hasDispatch := strings.Contains(logText, wantDispatchCall)
			if hasDispatch != tt.wantDispatch {
				t.Fatalf("dispatch=%v, want=%v in gh calls:\n%s", hasDispatch, tt.wantDispatch, logText)
			}
		})
	}
}
