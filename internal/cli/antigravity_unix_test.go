//go:build unix

package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/isolation"
)

func TestProbeRunnerProviderAuthAntigravity(t *testing.T) {
	script := filepath.Join(t.TempDir(), "agy-fixture")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n[ \"$1\" = models ] && [ -f \"$HOME/signed-in\" ] && exit 0\necho 'Error: Please sign in to view available models.' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name     string
		signedIn bool
		home     bool
		want     bool
	}{
		{name: "signed in", signedIn: true, home: true, want: true},
		{name: "signed out", home: true},
		{name: "inherited home signed in", signedIn: true, want: true},
		{name: "inherited home signed out"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var options workflowconfig.BackendOptions
			home := t.TempDir()
			if test.signedIn {
				if err := os.WriteFile(filepath.Join(home, "signed-in"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if test.home {
				if err := yaml.Unmarshal([]byte("home: "+home), &options); err != nil {
					t.Fatal(err)
				}
			} else {
				t.Setenv("HOME", home)
			}
			backend := workflowconfig.AgentBackend{ID: "agy", Kind: workflowconfig.AgentBackendAntigravity, Command: script, Options: options}
			if got := probeRunnerProviderAuth(t.Context(), backend); got != test.want {
				t.Fatalf("probeRunnerProviderAuth = %v, want %v", got, test.want)
			}
			err := probeBackendSignIn(t.Context(), backend)
			if test.want != (err == nil) {
				t.Fatalf("probeBackendSignIn = %v", err)
			}
			if err != nil {
				if problem := backendReadinessProblem("example-project/agy", backend.Kind, isolation.NativeTrusted, runtime.GOOS, err); problem.Message != "not signed in" || problem.FixCommand != "detent hub runner login agy" || !strings.Contains(problem.FixHint, "Sign in on this runner") {
					t.Fatalf("problem = %+v", problem)
				}
			}
		})
	}
}
