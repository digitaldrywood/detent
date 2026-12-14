package nativesigning_test

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/digitaldrywood/detent/internal/workspace/internal/gitfixture"
)

var (
	packageGNUPGHome string
	packageSeedRoot  string
)

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		os.Exit(0)
	}
	stubReapProcessScanner()
	os.Exit(runPackageTests(m))
}

func runPackageTests(m *testing.M) int {
	envRoot, err := os.MkdirTemp("", "nativesigning-env-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() {
		if err := os.RemoveAll(envRoot); err != nil {
			fmt.Fprintf(os.Stderr, "remove package env: %v\n", err)
		}
	}()
	packageHome := filepath.Join(envRoot, "home")
	packageXDG := filepath.Join(envRoot, "xdg")
	packageGNUPGHome = filepath.Join(envRoot, "gnupg")
	packageSeedRoot = filepath.Join(envRoot, "seeds")
	for _, dir := range []string{packageHome, packageXDG, packageGNUPGHome, packageSeedRoot} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	for key, value := range map[string]string{
		"HOME":            packageHome,
		"XDG_CONFIG_HOME": packageXDG,
		"GNUPGHOME":       packageGNUPGHome,
	} {
		if err := os.Setenv(key, value); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	return gitfixture.RunTests(m)
}
