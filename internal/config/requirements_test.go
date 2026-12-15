package config

import (
	"strings"
	"testing"
)

func TestRequirementsParsingAndValidation(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		wantErr     string
		wantOS      []string
		wantArch    []string
		wantTool    string
		wantInstall map[string]string
	}{
		{
			name: "valid matrix with per-OS and single-string installs",
			yaml: `schema: 1
tracker:
  kind: hub_native
requirements:
  os: [darwin, linux]
  arch: [amd64, arm64]
  tools:
    - name: go
      min_version: "1.26"
      os: [darwin, linux, windows]
      install:
        darwin: "brew install go"
        linux: "https://go.dev/dl/"
        windows: "winget install GoLang.Go"
    - name: initdb
      os: [darwin, linux]
      install:
        darwin: "brew install postgresql@18"
        linux: "sudo apt-get install -y postgresql"
    - name: golangci-lint
      install: "go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest"
    - name: wine64
      os: [linux]
      arch: [amd64]
      install:
        linux: "sudo apt-get install -y wine64"
`,
			wantOS:   []string{"darwin", "linux"},
			wantArch: []string{"amd64", "arm64"},
			wantTool: "go",
			wantInstall: map[string]string{
				"darwin":  "brew install go",
				"linux":   "https://go.dev/dl/",
				"windows": "winget install GoLang.Go",
			},
		},
		{
			name: "omitted requirements remains valid",
			yaml: `schema: 1
tracker:
  kind: hub_native
`,
		},
		{
			name: "invalid project OS",
			yaml: `schema: 1
tracker:
  kind: hub_native
requirements:
  os: [freebsd]
`,
			wantErr: "requirements.os contains unsupported OS",
		},
		{
			name: "invalid project arch",
			yaml: `schema: 1
tracker:
  kind: hub_native
requirements:
  arch: [ppc64le]
`,
			wantErr: "requirements.arch contains unsupported arch",
		},
		{
			name: "empty tool name",
			yaml: `schema: 1
tracker:
  kind: hub_native
requirements:
  tools:
    - name: ""
`,
			wantErr: "requirements.tools[0].name is required",
		},
		{
			name: "tool name with path traversal rejected",
			yaml: `schema: 1
tracker:
  kind: hub_native
requirements:
  tools:
    - name: "../bin/sh"
`,
			wantErr: "requirements.tools[0].name must be a valid executable name",
		},
		{
			name: "tool name with leading dash rejected",
			yaml: `schema: 1
tracker:
  kind: hub_native
requirements:
  tools:
    - name: "--version"
`,
			wantErr: "requirements.tools[0].name must be a valid executable name",
		},
		{
			name: "invalid tool OS",
			yaml: `schema: 1
tracker:
  kind: hub_native
requirements:
  tools:
    - name: node
      os: [solaris]
`,
			wantErr: "requirements.tools[0].os contains unsupported OS",
		},
		{
			name: "invalid tool arch",
			yaml: `schema: 1
tracker:
  kind: hub_native
requirements:
  tools:
    - name: node
      arch: [386]
`,
			wantErr: "requirements.tools[0].arch contains unsupported arch",
		},
		{
			name: "invalid install OS key",
			yaml: `schema: 1
tracker:
  kind: hub_native
requirements:
  tools:
    - name: node
      install:
        macos: "brew install node"
`,
			wantErr: "requirements.tools[0].install contains unsupported OS key",
		},
		{
			name: "empty install map value",
			yaml: `schema: 1
tracker:
  kind: hub_native
requirements:
  tools:
    - name: node
      install:
        darwin: "   "
`,
			wantErr: "requirements.tools[0].install.darwin must be a non-empty bounded install command",
		},
		{
			name: "invalid min_version",
			yaml: `schema: 1
tracker:
  kind: hub_native
requirements:
  tools:
    - name: go
      min_version: "1.26-rc1"
`,
			wantErr: "requirements.tools[0].min_version must be a dotted numeric version",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workflow, err := ParseProjectDefinition(ProjectDefinitionSources{
				Workflow:     []byte("Run the task.\n"),
				WorkflowPath: "WORKFLOW.md",
				Config:       []byte(tt.yaml),
				ConfigPath:   "detent.yaml",
				HasConfig:    true,
			})
			if err == nil {
				err = workflow.Config.Validate()
			}
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error = %v", err)
			}
			got := workflow.Config.Requirements.Normalized()
			if len(tt.wantOS) > 0 && strings.Join(got.OS, ",") != strings.Join(tt.wantOS, ",") {
				t.Fatalf("OS = %v, want %v", got.OS, tt.wantOS)
			}
			if len(tt.wantArch) > 0 && strings.Join(got.Arch, ",") != strings.Join(tt.wantArch, ",") {
				t.Fatalf("Arch = %v, want %v", got.Arch, tt.wantArch)
			}
			if tt.wantTool != "" {
				if len(got.Tools) == 0 || got.Tools[0].Name != tt.wantTool {
					t.Fatalf("Tools = %+v, want first tool %q", got.Tools, tt.wantTool)
				}
				for goos, wantCmd := range tt.wantInstall {
					if cmd := got.Tools[0].Install.ForOS(goos); cmd != wantCmd {
						t.Fatalf("ForOS(%q) = %q, want %q", goos, cmd, wantCmd)
					}
				}
				if got.Tools[2].Install.ForOS("linux") != "go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest" {
					t.Fatalf("single-string install ForOS(linux) = %q", got.Tools[2].Install.ForOS("linux"))
				}
			}
		})
	}
}
