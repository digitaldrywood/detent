package validationcmd

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/mod/sumdb/dirhash"
)

func TestStageModuleDownloadProxyFiltersByVerifiedGoSum(t *testing.T) {
	hostModules := t.TempDir()
	allowedDir := filepath.Join(hostModules, "cache", "download", "example.test", "allowed", "@v")
	privateDir := filepath.Join(hostModules, "cache", "download", "example.test", "private", "@v")
	for _, dir := range []string{allowedDir, privateDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	const allowedMod = "module example.test/allowed\n\ngo 1.26\n"
	allowedModHash, err := dirhash.Hash1([]string{"go.mod"}, func(string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte(allowedMod))), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	const allowedZipHash = "h1:allowedziphash0000000000000000000000000000="
	for path, body := range map[string]string{
		filepath.Join(allowedDir, "v1.0.0.mod"):     allowedMod,
		filepath.Join(allowedDir, "v1.0.0.info"):    `{"Version":"v1.0.0"}`,
		filepath.Join(allowedDir, "v1.0.0.zip"):     "allowed-zip-bytes",
		filepath.Join(allowedDir, "v1.0.0.ziphash"): allowedZipHash + "\n",
		filepath.Join(privateDir, "v1.0.0.mod"):     "module example.test/private\n\ngo 1.26\n",
		filepath.Join(privateDir, "v1.0.0.info"):    `{"Version":"v1.0.0"}`,
		filepath.Join(privateDir, "v1.0.0.zip"):     "private-zip-bytes",
		filepath.Join(privateDir, "v1.0.0.ziphash"): "h1:realprivatehash00000000000000000000000000=\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	checkout := t.TempDir()
	goSum := strings.Join([]string{
		"example.test/allowed v1.0.0 " + allowedZipHash,
		"example.test/allowed v1.0.0/go.mod " + allowedModHash,
		"example.test/private v1.0.0 h1:wrongguessedhash0000000000000000000000000=",
		"example.test/private v1.0.0/go.mod h1:wrongguessedmodhash0000000000000000000000=",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(checkout, "go.sum"), []byte(goSum), 0o600); err != nil {
		t.Fatal(err)
	}

	scratch := t.TempDir()
	cmd := exec.Command("/bin/true")
	cmd.Dir = checkout
	cmd.Env = []string{"PATH=/usr/bin:/bin"}

	stageModuleDownloadProxy(checkout, hostModules, scratch, cmd)

	var gotProxy string
	for _, entry := range cmd.Env {
		if v, ok := strings.CutPrefix(entry, "GOPROXY=file://"); ok {
			gotProxy = v
		}
	}
	if gotProxy == "" {
		t.Fatal("GOPROXY was not set for verified go.sum module")
	}
	if data, err := os.ReadFile(filepath.Join(gotProxy, "example.test", "allowed", "@v", "v1.0.0.zip")); err != nil || string(data) != "allowed-zip-bytes" {
		t.Fatalf("staged allowed zip = %q, %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(gotProxy, "example.test", "allowed", "@v", "v1.0.0.mod")); err != nil || string(data) != allowedMod {
		t.Fatalf("staged allowed mod = %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(gotProxy, "example.test", "private", "@v", "v1.0.0.zip")); !os.IsNotExist(err) {
		t.Fatalf("unverified private zip should not be staged, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(gotProxy, "example.test", "private", "@v", "v1.0.0.mod")); !os.IsNotExist(err) {
		t.Fatalf("unverified private mod should not be staged, stat err = %v", err)
	}
}

func TestStageModuleDownloadProxyStagesDeclaredGoToolchain(t *testing.T) {
	hostModules := t.TempDir()
	tcDir := filepath.Join(hostModules, "cache", "download", "golang.org", "toolchain", "@v")
	if err := os.MkdirAll(tcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ver := "v0.0.1-go1.26.11." + runtime.GOOS + "-" + runtime.GOARCH
	for path, body := range map[string]string{
		filepath.Join(tcDir, ver+".mod"):  "module golang.org/toolchain\n",
		filepath.Join(tcDir, ver+".info"): `{"Version":"` + ver + `"}`,
		filepath.Join(tcDir, ver+".zip"):  "toolchain-zip-bytes",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	checkout := t.TempDir()
	if err := os.WriteFile(filepath.Join(checkout, "go.mod"), []byte("module example.test/app\n\ngo 1.26.0\n\ntoolchain go1.26.11\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	scratch := t.TempDir()
	cmd := exec.Command("/bin/true")
	cmd.Dir = checkout
	cmd.Env = []string{"PATH=/usr/bin:/bin"}

	stageModuleDownloadProxy(checkout, hostModules, scratch, cmd)

	var gotProxy string
	for _, entry := range cmd.Env {
		if v, ok := strings.CutPrefix(entry, "GOPROXY=file://"); ok {
			gotProxy = v
		}
	}
	if gotProxy == "" {
		t.Fatal("GOPROXY was not set for declared go.mod toolchain")
	}
	if data, err := os.ReadFile(filepath.Join(gotProxy, "golang.org", "toolchain", "@v", ver+".zip")); err != nil || string(data) != "toolchain-zip-bytes" {
		t.Fatalf("staged toolchain zip = %q, %v", data, err)
	}
}
