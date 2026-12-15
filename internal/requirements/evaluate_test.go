package requirements

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestEvaluatorEvaluate(t *testing.T) {
	fixedNow := time.Date(2026, 12, 15, 5, 0, 0, 0, time.UTC)

	matrixReqs := config.Requirements{
		OS:   []string{"darwin", "linux"},
		Arch: []string{"amd64", "arm64"},
		Tools: []config.ToolRequirement{
			{
				Name:       "go",
				MinVersion: "1.26",
				OS:         []string{"darwin", "linux", "windows"},
				Install: config.ToolInstall{ByOS: map[string]string{
					"darwin":  "brew install go",
					"linux":   "https://go.dev/dl/",
					"windows": "winget install GoLang.Go",
				}},
			},
			{
				Name: "initdb",
				OS:   []string{"darwin", "linux"},
				Install: config.ToolInstall{ByOS: map[string]string{
					"darwin": "brew install postgresql@18",
					"linux":  "sudo apt-get install -y postgresql",
				}},
			},
			{
				Name:    "golangci-lint",
				Install: config.ToolInstall{Command: "go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest"},
			},
			{
				Name: "wine64",
				OS:   []string{"linux"},
				Arch: []string{"amd64"},
				Install: config.ToolInstall{ByOS: map[string]string{
					"linux": "sudo apt-get install -y wine64",
				}},
			},
		},
	}

	tests := []struct {
		name         string
		goos         string
		goarch       string
		reqs         config.Requirements
		present      map[string]string
		versions     map[string]string
		wantCodes    []string
		wantSubjects []string
		wantFixCmds  []string
		wantMsgSub   string
	}{
		{
			name:   "empty requirements returns no problems",
			goos:   "darwin",
			goarch: "arm64",
			reqs:   config.Requirements{},
		},
		{
			name:         "project OS incompatibility short-circuits tool checks",
			goos:         "windows",
			goarch:       "amd64",
			reqs:         matrixReqs,
			wantCodes:    []string{"platform_incompatible"},
			wantSubjects: []string{"platform"},
			wantFixCmds:  []string{""},
			wantMsgSub:   "unsupported platform windows/amd64: requires darwin|linux/amd64|arm64",
		},
		{
			name:   "project arch incompatibility short-circuits tool checks",
			goos:   "linux",
			goarch: "arm64",
			reqs: config.Requirements{
				OS:   []string{"linux"},
				Arch: []string{"amd64"},
			},
			wantCodes:    []string{"platform_incompatible"},
			wantSubjects: []string{"platform"},
			wantFixCmds:  []string{""},
			wantMsgSub:   "unsupported platform linux/arm64: requires linux/amd64",
		},
		{
			name:   "darwin arm64 ignores linux amd64 wine64 and reports missing darwin tools with brew commands",
			goos:   "darwin",
			goarch: "arm64",
			reqs:   matrixReqs,
			present: map[string]string{
				"go": "/usr/local/bin/go",
			},
			versions: map[string]string{
				"/usr/local/bin/go": "go version go1.26.1 darwin/arm64",
			},
			wantCodes:    []string{"tool_missing", "tool_missing"},
			wantSubjects: []string{"golangci-lint", "initdb"},
			wantFixCmds: []string{
				"go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest",
				"brew install postgresql@18",
			},
		},
		{
			name:   "linux amd64 checks wine64 and uses linux install commands",
			goos:   "linux",
			goarch: "amd64",
			reqs:   matrixReqs,
			present: map[string]string{
				"go":            "/usr/bin/go",
				"initdb":        "/usr/lib/postgresql/18/bin/initdb",
				"golangci-lint": "/usr/local/bin/golangci-lint",
			},
			versions: map[string]string{
				"/usr/bin/go": "go version go1.25.4 linux/amd64",
			},
			wantCodes:    []string{"tool_missing", "tool_missing"},
			wantSubjects: []string{"go", "wine64"},
			wantFixCmds:  []string{"https://go.dev/dl/", "sudo apt-get install -y wine64"},
			wantMsgSub:   "version 1.25.4 is below required 1.26",
		},
		{
			name:   "failed version probe with version text in stderr does not satisfy min_version",
			goos:   "darwin",
			goarch: "arm64",
			reqs: config.Requirements{
				Tools: []config.ToolRequirement{
					{
						Name:       "broken-tool",
						MinVersion: "1.0",
						Install:    config.ToolInstall{Command: "brew install broken-tool"},
					},
				},
			},
			present: map[string]string{
				"broken-tool": "/usr/local/bin/broken-tool",
			},
			wantCodes:    []string{"tool_missing"},
			wantSubjects: []string{"broken-tool"},
			wantFixCmds:  []string{"brew install broken-tool"},
			wantMsgSub:   "could not verify broken-tool version >= 1.0",
		},
		{
			name:   "all applicable tools present and meeting min_version clears problems",
			goos:   "darwin",
			goarch: "arm64",
			reqs:   matrixReqs,
			present: map[string]string{
				"go":            "/opt/homebrew/bin/go",
				"initdb":        "/opt/homebrew/opt/postgresql@18/bin/initdb",
				"golangci-lint": "/opt/homebrew/bin/golangci-lint",
			},
			versions: map[string]string{
				"/opt/homebrew/bin/go": "go version go1.27.0 darwin/arm64",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			eval := Evaluator{
				GOOS:   tt.goos,
				GOARCH: tt.goarch,
				LookPath: func(file string) (string, error) {
					if path, ok := tt.present[file]; ok {
						return path, nil
					}
					return "", errors.New("not found")
				},
				RunVersion: func(_ context.Context, binaryPath string, args ...string) (string, error) {
					if strings.HasSuffix(binaryPath, "/broken-tool") {
						return "error: incompatible with version 2.5.0", errors.New("exit status 1")
					}
					if args[0] == "--version" && strings.HasSuffix(binaryPath, "/go") {
						return "flag provided but not defined: -version", errors.New("exit status 2")
					}
					if out, ok := tt.versions[binaryPath]; ok {
						return out, nil
					}
					return "", errors.New("no version")
				},
				Now: func() time.Time { return fixedNow },
			}
			got := eval.Evaluate(t.Context(), "prj_example", tt.reqs)
			if err := runnerauth.ValidateReportedProblems(got); err != nil {
				t.Fatalf("ValidateReportedProblems() = %v", err)
			}
			if len(got) != len(tt.wantCodes) {
				t.Fatalf("len(problems) = %d (%+v), want %d", len(got), got, len(tt.wantCodes))
			}
			for i := range got {
				if got[i].Code != tt.wantCodes[i] {
					t.Errorf("problem[%d].Code = %q, want %q", i, got[i].Code, tt.wantCodes[i])
				}
				if got[i].Subject != tt.wantSubjects[i] {
					t.Errorf("problem[%d].Subject = %q, want %q", i, got[i].Subject, tt.wantSubjects[i])
				}
				if got[i].FixCommand != tt.wantFixCmds[i] {
					t.Errorf("problem[%d].FixCommand = %q, want %q", i, got[i].FixCommand, tt.wantFixCmds[i])
				}
				if got[i].ProjectID != "prj_example" {
					t.Errorf("problem[%d].ProjectID = %q, want prj_example", i, got[i].ProjectID)
				}
			}
			if tt.wantMsgSub != "" && (len(got) == 0 || !strings.Contains(got[0].Message, tt.wantMsgSub)) {
				t.Errorf("problem[0].Message = %q, want containing %q", got[0].Message, tt.wantMsgSub)
			}
		})
	}
}

func TestCompareVersions(t *testing.T) {
	tests := []struct {
		actual   string
		required string
		want     int
	}{
		{"1.26", "1.26", 0},
		{"1.26.0", "1.26", 0},
		{"1.26.1", "1.26", 1},
		{"1.25.9", "1.26", -1},
		{"20.11.0", "18.0", 1},
		{"v2.1.0", "2.1.1", -1},
	}
	for _, tt := range tests {
		if got := CompareVersions(tt.actual, tt.required); got != tt.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tt.actual, tt.required, got, tt.want)
		}
	}
}
