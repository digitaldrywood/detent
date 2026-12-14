package validationcmd

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/mod/module"
	"golang.org/x/mod/sumdb/dirhash"

	"github.com/digitaldrywood/detent/internal/isolation"
)

const (
	maxGoSumBytes   = 4 << 20
	maxGoModBytes   = 2 << 20
	maxModInfoBytes = 64 << 10
	maxZipHashBytes = 256
)

type moduleSumKey struct {
	path    string
	version string
}

func stageModuleDownloadProxy(checkout, moduleCache, scratch string, cmd *exec.Cmd) {
	if checkout == "" || moduleCache == "" || moduleCache == "off" || scratch == "" {
		return
	}
	downloadCandidate := filepath.Join(moduleCache, "cache", "download")
	downloadInfo, err := os.Lstat(downloadCandidate)
	if err != nil || !downloadInfo.IsDir() {
		return
	}
	downloadRoot, err := filepath.EvalSymlinks(downloadCandidate)
	if err != nil || !filepath.IsAbs(downloadRoot) {
		return
	}
	if filepath.Base(downloadRoot) != "download" || filepath.Base(filepath.Dir(downloadRoot)) != "cache" {
		return
	}
	modHashes, zipHashes := readGoSumHashes(filepath.Join(checkout, "go.sum"))
	toolchainName := readGoModToolchain(filepath.Join(checkout, "go.mod"))
	if len(modHashes) == 0 && len(zipHashes) == 0 && toolchainName == "" {
		return
	}
	keys := make(map[moduleSumKey]struct{}, len(modHashes)+len(zipHashes))
	for k := range modHashes {
		keys[k] = struct{}{}
	}
	for k := range zipHashes {
		keys[k] = struct{}{}
	}
	proxyDir := filepath.Join(scratch, "go-proxy")
	staged := false
	for key := range keys {
		escapedPath, err := module.EscapePath(key.path)
		if err != nil || escapedPath == "" || !filepath.IsLocal(filepath.FromSlash(escapedPath)) {
			continue
		}
		escapedVer, err := module.EscapeVersion(key.version)
		if err != nil || escapedVer == "" || strings.ContainsAny(escapedVer, `/\`) {
			continue
		}
		srcDir := filepath.Join(downloadRoot, filepath.FromSlash(escapedPath), "@v")
		if !isolation.Within(downloadRoot, srcDir) {
			continue
		}
		dstDir := filepath.Join(proxyDir, filepath.FromSlash(escapedPath), "@v")
		if !isolation.Within(proxyDir, dstDir) {
			continue
		}
		copiedAny := false
		if wantModHash := modHashes[key]; wantModHash != "" {
			if modBytes, ok := readRegularFileBounded(filepath.Join(srcDir, escapedVer+".mod"), maxGoModBytes); ok {
				gotHash, hashErr := dirhash.Hash1([]string{"go.mod"}, func(string) (io.ReadCloser, error) {
					return io.NopCloser(bytes.NewReader(modBytes)), nil
				})
				if hashErr == nil && gotHash == wantModHash {
					if os.MkdirAll(dstDir, 0o700) == nil && os.WriteFile(filepath.Join(dstDir, escapedVer+".mod"), modBytes, 0o400) == nil {
						copiedAny = true
					}
				}
			}
		}
		if wantZipHash := zipHashes[key]; wantZipHash != "" {
			if zhBytes, ok := readRegularFileBounded(filepath.Join(srcDir, escapedVer+".ziphash"), maxZipHashBytes); ok && strings.TrimSpace(string(zhBytes)) == wantZipHash {
				if copyRegularFile(filepath.Join(srcDir, escapedVer+".zip"), filepath.Join(dstDir, escapedVer+".zip")) == nil {
					copiedAny = true
				}
			}
		}
		if copiedAny {
			if infoBytes, ok := readRegularFileBounded(filepath.Join(srcDir, escapedVer+".info"), maxModInfoBytes); ok {
				if err := os.WriteFile(filepath.Join(dstDir, escapedVer+".info"), infoBytes, 0o400); err != nil {
					slog.Warn("write staged module proxy info", "error", err)
				}
			}
			staged = true
		}
	}
	if toolchainName != "" && stageGoToolchain(downloadRoot, proxyDir, toolchainName) {
		staged = true
	}
	if !staged {
		return
	}
	resolvedProxy := proxyDir
	if resolved, err := filepath.EvalSymlinks(proxyDir); err == nil {
		resolvedProxy = resolved
	}
	setDefaultEnv(cmd, "GOPROXY", "file://"+resolvedProxy)
}

func readGoSumHashes(path string) (map[moduleSumKey]string, map[moduleSumKey]string) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil
	}
	modHashes := make(map[moduleSumKey]string)
	zipHashes := make(map[moduleSumKey]string)
	scanner := bufio.NewScanner(io.LimitReader(file, maxGoSumBytes))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 3 {
			continue
		}
		modPath, ver, hash := fields[0], fields[1], fields[2]
		if !strings.HasPrefix(hash, "h1:") {
			continue
		}
		if baseVer, isMod := strings.CutSuffix(ver, "/go.mod"); isMod {
			modHashes[moduleSumKey{path: modPath, version: baseVer}] = hash
		} else {
			zipHashes[moduleSumKey{path: modPath, version: ver}] = hash
		}
	}
	scanErr := scanner.Err()
	closeErr := file.Close()
	if scanErr != nil || closeErr != nil {
		return nil, nil
	}
	return modHashes, zipHashes
}

func readRegularFileBounded(path string, maxBytes int64) ([]byte, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil, false
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	closeErr := file.Close()
	if err != nil || closeErr != nil || int64(len(data)) > maxBytes {
		return nil, false
	}
	return data, true
}

func copyRegularFile(src, dst string) (retErr error) {
	info, err := os.Lstat(src)
	if err != nil || !info.Mode().IsRegular() {
		return os.ErrNotExist
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() {
		retErr = errors.Join(retErr, in.Close())
	}()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o400)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		return errors.Join(err, out.Close())
	}
	return out.Close()
}

func readGoModToolchain(path string) string {
	data, ok := readRegularFileBounded(path, maxGoModBytes)
	if !ok {
		return ""
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "toolchain" && validGoToolchainName(fields[1]) {
			return fields[1]
		}
	}
	return ""
}

func validGoToolchainName(name string) bool {
	ver, ok := strings.CutPrefix(name, "go")
	if !ok || ver == "" {
		return false
	}
	parts := strings.Split(ver, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for i := range len(part) {
			if part[i] < '0' || part[i] > '9' {
				return false
			}
		}
	}
	return true
}

func stageGoToolchain(downloadRoot, proxyDir, toolchainName string) bool {
	ver := "v0.0.1-" + toolchainName + "." + runtime.GOOS + "-" + runtime.GOARCH
	srcDir := filepath.Join(downloadRoot, "golang.org", "toolchain", "@v")
	if !isolation.Within(downloadRoot, srcDir) {
		return false
	}
	dstDir := filepath.Join(proxyDir, "golang.org", "toolchain", "@v")
	if !isolation.Within(proxyDir, dstDir) {
		return false
	}
	if copyRegularFile(filepath.Join(srcDir, ver+".zip"), filepath.Join(dstDir, ver+".zip")) != nil {
		return false
	}
	if modBytes, ok := readRegularFileBounded(filepath.Join(srcDir, ver+".mod"), maxGoModBytes); ok {
		if err := os.WriteFile(filepath.Join(dstDir, ver+".mod"), modBytes, 0o400); err != nil {
			slog.Warn("write staged go toolchain mod", "error", err)
		}
	}
	if infoBytes, ok := readRegularFileBounded(filepath.Join(srcDir, ver+".info"), maxModInfoBytes); ok {
		if err := os.WriteFile(filepath.Join(dstDir, ver+".info"), infoBytes, 0o400); err != nil {
			slog.Warn("write staged go toolchain info", "error", err)
		}
	}
	return true
}
