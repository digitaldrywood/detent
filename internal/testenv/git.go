package testenv

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func ClearGitEnvironment() error {
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			if err := os.Unsetenv(key); err != nil {
				return fmt.Errorf("clear %s: %w", key, err)
			}
		}
	}
	return nil
}

func ClearManagedGoCacheEnvironment() error {
	for _, key := range []string{
		"DETENT_GO_BUILD_CACHE_NAMESPACE",
		"DETENT_GO_PIN_SCRATCH_ROOT",
		"DETENT_GO_PIN_SCRATCH",
		"GOCACHEPROG",
	} {
		if err := os.Unsetenv(key); err != nil {
			return fmt.Errorf("clear %s: %w", key, err)
		}
	}
	return nil
}

func UseGitHubFixtureRemote(t testing.TB, checkout, fixture, repository string) {
	t.Helper()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git")
		cmd.Args = append([]string{"git", "-C", checkout}, args...)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("configure fixture transport: %v: %s", err, output)
		}
	}
	git("config", "url."+fixture+".insteadOf", repository)
	git("remote", "set-url", "origin", repository)
}
