package global

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestHooksConfigRoundTrip(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		afterRun string
	}{
		{name: "single command", afterRun: "docker system prune -f"},
		{name: "empty omitted", afterRun: ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "global.yaml")
			cfg, err := DefaultAt(path)
			if err != nil {
				t.Fatalf("DefaultAt() error = %v", err)
			}
			cfg.Hooks.AfterRun = test.afterRun
			if err := Write(path, cfg); err != nil {
				t.Fatalf("Write() error = %v", err)
			}

			got, err := Read(path)
			if err != nil {
				t.Fatalf("Read() error = %v", err)
			}
			if got.Hooks.AfterRun != test.afterRun {
				t.Fatalf("Hooks.AfterRun = %q, want %q", got.Hooks.AfterRun, test.afterRun)
			}
		})
	}
}

func TestHooksConfigValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		config string
		want   string
	}{
		{name: "mapping", config: "hooks: cleanup.sh", want: "hooks: must be a mapping"},
		{name: "string", config: "hooks:\n  after_run: 42", want: "hooks.after_run: must be a string"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse([]byte(`apiVersion: detent/v1
kind: GlobalConfig
`+test.config+`
global:
  max_concurrent_agents: 8
  scheduling: weighted
`), test.name+".yaml")
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Parse() error = %v, want containing %q", err, test.want)
			}
		})
	}
}
