package cli

import (
	"strings"
	"testing"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
)

func TestExtractCommandBinary(t *testing.T) {
	tests := []struct {
		name           string
		command        string
		wantBinary     string
		wantCustomPath string
	}{
		{
			name:       "plain command",
			command:    "agy",
			wantBinary: "agy",
		},
		{
			name:       "leading env assignment",
			command:    "CODEX_HOME=/srv/codex /opt/bin/codex --config model_reasoning_effort=high",
			wantBinary: "/opt/bin/codex",
		},
		{
			name:           "env wrapper with path override and unset",
			command:        "env -u CLAUDE_CONFIG_DIR PATH=/custom/bin CLAUDE_CONFIG_DIR=/srv/claude claude",
			wantBinary:     "claude",
			wantCustomPath: "/custom/bin",
		},
		{
			name:       "env double dash terminator",
			command:    "/usr/bin/env -- /usr/local/bin/agy",
			wantBinary: "/usr/local/bin/agy",
		},
		{
			name:       "empty command",
			command:    "   ",
			wantBinary: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotBinary, gotPath := extractCommandBinary(tt.command)
			if gotBinary != tt.wantBinary || gotPath != tt.wantCustomPath {
				t.Fatalf("extractCommandBinary(%q) = (%q, %q), want (%q, %q)", tt.command, gotBinary, gotPath, tt.wantBinary, tt.wantCustomPath)
			}
		})
	}
}

func TestProviderLoginArgs(t *testing.T) {
	tests := []struct {
		name      string
		kind      string
		noBrowser bool
		wantArgs  []string
		wantErr   string
	}{
		{
			name:     "codex default",
			kind:     workflowconfig.AgentBackendCodex,
			wantArgs: []string{"login"},
		},
		{
			name:      "codex no-browser",
			kind:      workflowconfig.AgentBackendCodex,
			noBrowser: true,
			wantArgs:  []string{"login", "--device-auth"},
		},
		{
			name:     "claude default",
			kind:     workflowconfig.AgentBackendClaudeCode,
			wantArgs: []string{"auth", "login"},
		},
		{
			name:      "claude no-browser unsupported",
			kind:      workflowconfig.AgentBackendClaudeCode,
			noBrowser: true,
			wantErr:   "does not support --no-browser",
		},
		{
			name:     "antigravity default",
			kind:     workflowconfig.AgentBackendAntigravity,
			wantArgs: []string{"login"},
		},
		{
			name:      "antigravity no-browser",
			kind:      workflowconfig.AgentBackendAntigravity,
			noBrowser: true,
			wantArgs:  []string{"login", "--no-browser"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := providerLoginArgs(tt.kind, tt.noBrowser)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("providerLoginArgs(%q, %v) error = %v, want substring %q", tt.kind, tt.noBrowser, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("providerLoginArgs(%q, %v) error = %v", tt.kind, tt.noBrowser, err)
			}
			if strings.Join(got, " ") != strings.Join(tt.wantArgs, " ") {
				t.Fatalf("providerLoginArgs(%q, %v) = %v, want %v", tt.kind, tt.noBrowser, got, tt.wantArgs)
			}
		})
	}
}

func TestExtractAccountEmailFromOutput(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   string
	}{
		{
			name:   "signed in message",
			output: "Signed in as operator@example.com\n",
			want:   "operator@example.com",
		},
		{
			name:   "parenthesized email",
			output: "Logged in using ChatGPT (runner@example.com)\n",
			want:   "runner@example.com",
		},
		{
			name:   "key value email",
			output: "status=ok email=service@example.com",
			want:   "service@example.com",
		},
		{
			name:   "no email",
			output: "Logged in using ChatGPT",
			want:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractAccountEmailFromOutput(tt.output); got != tt.want {
				t.Fatalf("extractAccountEmailFromOutput(%q) = %q, want %q", tt.output, got, tt.want)
			}
		})
	}
}

func TestHubRunnerLoginFlagValidation(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "missing backend without status",
			args:    []string{"login"},
			wantErr: "backend argument is required",
		},
		{
			name:    "status combined with switch",
			args:    []string{"login", "--status", "--switch"},
			wantErr: "--status cannot be combined with --switch or --no-browser",
		},
		{
			name:    "status combined with no-browser",
			args:    []string{"login", "--status", "--no-browser"},
			wantErr: "--status cannot be combined with --switch or --no-browser",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newHubRunnerCommand("test", func(string) string { return "" })
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Execute(%v) error = %v, want substring %q", tt.args, err, tt.wantErr)
			}
		})
	}
}
