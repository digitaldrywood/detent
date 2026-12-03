package validationcmd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeHostCacacheBlob(t *testing.T, contentRoot string, payload []byte) (string, string) {
	t.Helper()
	sum := sha512.Sum512(payload)
	integrity := "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
	hexDigest := hex.EncodeToString(sum[:])
	blobPath := filepath.Join(contentRoot, "sha512", hexDigest[0:2], hexDigest[2:4], hexDigest[4:])
	if err := os.MkdirAll(filepath.Dir(blobPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blobPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	return integrity, hexDigest
}

func makeFixtureTarball(t *testing.T, name, version string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := map[string]string{
		"package/package.json": `{"name":"` + name + `","version":"` + version + `","main":"index.js"}`,
		"package/index.js":     `module.exports = "ok";` + "\n",
	}
	for path, body := range files {
		hdr := &tar.Header{
			Name: path,
			Mode: 0o644,
			Size: int64(len(body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestStageNPMCacheVerifiesIntegrityAndIsolatesUndeclared(t *testing.T) {
	hostCache := t.TempDir()
	contentRoot := filepath.Join(hostCache, "_cacache", "content-v2")

	goodPayload := makeFixtureTarball(t, "example-good", "1.0.0")
	goodIntegrity, goodHex := writeHostCacacheBlob(t, contentRoot, goodPayload)

	tamperedPayload := makeFixtureTarball(t, "example-tampered", "1.0.0")
	tamperedIntegrity, tamperedHex := writeHostCacacheBlob(t, contentRoot, tamperedPayload)
	tamperedPath := filepath.Join(contentRoot, "sha512", tamperedHex[0:2], tamperedHex[2:4], tamperedHex[4:])
	if err := os.WriteFile(tamperedPath, append(tamperedPayload, []byte("corrupt")...), 0o600); err != nil {
		t.Fatal(err)
	}

	secretPayload := makeFixtureTarball(t, "other-tenant-secret", "1.0.0")
	_, secretHex := writeHostCacacheBlob(t, contentRoot, secretPayload)

	checkout := t.TempDir()
	lockfile := map[string]any{
		"name":            "example-app",
		"version":         "1.0.0",
		"lockfileVersion": 3,
		"packages": map[string]any{
			"": map[string]any{"name": "example-app", "version": "1.0.0"},
			"node_modules/example-good": map[string]any{
				"version":   "1.0.0",
				"resolved":  "https://registry.npmjs.org/example-good/-/example-good-1.0.0.tgz",
				"integrity": goodIntegrity,
			},
			"node_modules/example-tampered": map[string]any{
				"version":   "1.0.0",
				"resolved":  "https://registry.npmjs.org/example-tampered/-/example-tampered-1.0.0.tgz",
				"integrity": tamperedIntegrity,
			},
		},
	}
	lockBytes, err := json.Marshal(lockfile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "package-lock.json"), lockBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	dstCache := filepath.Join(t.TempDir(), "npm-cache")
	if !stageNPMCacheFromContentRoot(checkout, contentRoot, dstCache) {
		t.Fatal("expected verified npm artifact to be staged")
	}

	dstGood := filepath.Join(dstCache, "_cacache", "content-v2", "sha512", goodHex[0:2], goodHex[2:4], goodHex[4:])
	gotGood, err := os.ReadFile(dstGood)
	if err != nil {
		t.Fatalf("staged good blob missing: %v", err)
	}
	if !bytes.Equal(gotGood, goodPayload) {
		t.Fatal("staged good blob bytes mismatch")
	}

	dstTampered := filepath.Join(dstCache, "_cacache", "content-v2", "sha512", tamperedHex[0:2], tamperedHex[2:4], tamperedHex[4:])
	if _, err := os.Stat(dstTampered); !os.IsNotExist(err) {
		t.Fatalf("tampered blob should not be staged, stat err=%v", err)
	}

	dstSecret := filepath.Join(dstCache, "_cacache", "content-v2", "sha512", secretHex[0:2], secretHex[2:4], secretHex[4:])
	if _, err := os.Stat(dstSecret); !os.IsNotExist(err) {
		t.Fatalf("undeclared host blob should not be staged, stat err=%v", err)
	}
}

func TestStageNPMCacheInstallsOfflineInsideSandbox(t *testing.T) {
	npmPath, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("npm unavailable")
	}
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}

	hostCache := t.TempDir()
	contentRoot := filepath.Join(hostCache, "_cacache", "content-v2")
	payload := makeFixtureTarball(t, "example-offline-pkg", "1.2.3")
	integrity, _ := writeHostCacacheBlob(t, contentRoot, payload)

	checkout := t.TempDir()
	pkgJSON := `{"name":"example-app","version":"1.0.0","dependencies":{"example-offline-pkg":"1.2.3"}}`
	if err := os.WriteFile(filepath.Join(checkout, "package.json"), []byte(pkgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	lockfile := map[string]any{
		"name":            "example-app",
		"version":         "1.0.0",
		"lockfileVersion": 3,
		"requires":        true,
		"packages": map[string]any{
			"": map[string]any{
				"name":         "example-app",
				"version":      "1.0.0",
				"dependencies": map[string]string{"example-offline-pkg": "1.2.3"},
			},
			"node_modules/example-offline-pkg": map[string]any{
				"version":   "1.2.3",
				"resolved":  "https://registry.npmjs.org/example-offline-pkg/-/example-offline-pkg-1.2.3.tgz",
				"integrity": integrity,
			},
		},
	}
	lockBytes, err := json.Marshal(lockfile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "package-lock.json"), lockBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("NPM_CONFIG_CACHE", hostCache)
	scratch := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", npmPath+` ci --offline --ignore-scripts --no-audit --no-fund && `+nodePath+` -e 'console.log(require("example-offline-pkg"))'`)
	cmd.Dir = checkout
	cmd.Env = RestrictedEnvironment(os.Environ(), scratch)
	PrepareBuildCacheEnvironment(cmd, scratch, false)
	closeSandbox, err := IsolateBuildCache(t.Context(), cmd, "", "", "", "", scratch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeSandbox() })

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("offline sandboxed npm ci failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("expected installed package output 'ok', got:\n%s", out)
	}
}
