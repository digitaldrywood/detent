package validationcmd

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/isolation"
)

const (
	maxPackageLockBytes    = 32 << 20
	maxNPMTarballBytes     = 128 << 20
	maxNPMTotalStagedBytes = 512 << 20
	maxNPMLockfiles        = 16
	maxNPMLockEntries      = 8192
	maxNPMLockSearchDepth  = 2
)

type npmLockArtifact struct {
	resolved  string
	integrity string
}

type npmCacheIndexEntry struct {
	Key       string                `json:"key"`
	Integrity string                `json:"integrity"`
	Time      int64                 `json:"time"`
	Size      int64                 `json:"size"`
	Metadata  npmCacheIndexMetadata `json:"metadata"`
}

type npmCacheIndexMetadata struct {
	Time       int64             `json:"time"`
	URL        string            `json:"url"`
	ReqHeaders map[string]string `json:"reqHeaders"`
	ResHeaders map[string]string `json:"resHeaders"`
}

func stageNPMCache(checkout, scratch string) {
	if checkout == "" || scratch == "" {
		return
	}
	contentRoot := hostNPMContentRoot()
	if contentRoot == "" {
		return
	}
	stageNPMCacheFromContentRoot(checkout, contentRoot, filepath.Join(scratch, "npm-cache"))
}

func hostNPMContentRoot() string {
	var candidates []string
	for _, key := range []string{"NPM_CONFIG_CACHE", "npm_config_cache"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			candidates = append(candidates, value)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".npm"))
	}
	for _, root := range candidates {
		contentCandidate := filepath.Join(root, "_cacache", "content-v2")
		info, err := os.Lstat(contentCandidate)
		if err != nil || !info.IsDir() {
			continue
		}
		resolved, err := filepath.EvalSymlinks(contentCandidate)
		if err != nil || !filepath.IsAbs(resolved) {
			continue
		}
		if filepath.Base(resolved) != "content-v2" || filepath.Base(filepath.Dir(resolved)) != "_cacache" {
			continue
		}
		return resolved
	}
	return ""
}

func stageNPMCacheFromContentRoot(checkout, contentRoot, dstCacheDir string) bool {
	lockfiles := findPackageLockfiles(checkout)
	if len(lockfiles) == 0 {
		return false
	}
	seen := make(map[npmLockArtifact]struct{})
	artifacts := make([]npmLockArtifact, 0)
	for _, lockfile := range lockfiles {
		for _, artifact := range readPackageLockArtifacts(lockfile) {
			if _, ok := seen[artifact]; ok {
				continue
			}
			seen[artifact] = struct{}{}
			artifacts = append(artifacts, artifact)
			if len(artifacts) >= maxNPMLockEntries {
				break
			}
		}
		if len(artifacts) >= maxNPMLockEntries {
			break
		}
	}
	if len(artifacts) == 0 {
		return false
	}
	dstCacache := filepath.Join(dstCacheDir, "_cacache")
	nowMs := time.Now().UnixMilli()
	var totalBytes int64
	staged := false
	for _, artifact := range artifacts {
		if totalBytes >= maxNPMTotalStagedBytes {
			break
		}
		if n, ok := stageNPMArtifact(contentRoot, dstCacache, artifact, nowMs); ok {
			totalBytes += n
			staged = true
		}
	}
	return staged
}

func findPackageLockfiles(checkout string) []string {
	var found []string
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if len(found) >= maxNPMLockfiles {
			return
		}
		candidate := filepath.Join(dir, "package-lock.json")
		if info, err := os.Lstat(candidate); err == nil && info.Mode().IsRegular() {
			found = append(found, candidate)
		}
		if depth >= maxNPMLockSearchDepth {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if len(found) >= maxNPMLockfiles {
				return
			}
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			name := entry.Name()
			if strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" {
				continue
			}
			walk(filepath.Join(dir, name), depth+1)
		}
	}
	walk(checkout, 0)
	return found
}

func readPackageLockArtifacts(path string) []npmLockArtifact {
	data, ok := readRegularFileBounded(path, maxPackageLockBytes)
	if !ok {
		return nil
	}
	var doc struct {
		Packages     map[string]npmLockPackage `json:"packages"`
		Dependencies map[string]npmLockDep     `json:"dependencies"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil
	}
	var artifacts []npmLockArtifact
	add := func(resolved, integrity string) {
		if !validNPMResolvedURL(resolved) || integrity == "" {
			return
		}
		artifacts = append(artifacts, npmLockArtifact{resolved: resolved, integrity: integrity})
	}
	for _, pkg := range doc.Packages {
		add(pkg.Resolved, pkg.Integrity)
	}
	var collectDeps func(deps map[string]npmLockDep)
	collectDeps = func(deps map[string]npmLockDep) {
		for _, dep := range deps {
			add(dep.Resolved, dep.Integrity)
			if len(dep.Dependencies) > 0 {
				collectDeps(dep.Dependencies)
			}
		}
	}
	collectDeps(doc.Dependencies)
	return artifacts
}

type npmLockPackage struct {
	Resolved  string `json:"resolved"`
	Integrity string `json:"integrity"`
}

type npmLockDep struct {
	Resolved     string                `json:"resolved"`
	Integrity    string                `json:"integrity"`
	Dependencies map[string]npmLockDep `json:"dependencies"`
}

func validNPMResolvedURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, "\r\n\t") {
		return false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return false
	}
	return parsed.Scheme == "https" || parsed.Scheme == "http"
}

func parseSubresourceIntegrity(integrity string) (string, []byte, string, bool) {
	algo, encoded, ok := strings.Cut(strings.TrimSpace(integrity), "-")
	if !ok || encoded == "" {
		return "", nil, "", false
	}
	var wantLen int
	switch algo {
	case "sha512":
		wantLen = sha512.Size
	case "sha256":
		wantLen = sha256.Size
	default:
		return "", nil, "", false
	}
	digest, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(digest) != wantLen {
		return "", nil, "", false
	}
	hexDigest := hex.EncodeToString(digest)
	if len(hexDigest) < 6 {
		return "", nil, "", false
	}
	return algo, digest, hexDigest, true
}

func stageNPMArtifact(contentRoot, dstCacache string, artifact npmLockArtifact, nowMs int64) (int64, bool) {
	algo, wantDigest, hexDigest, ok := parseSubresourceIntegrity(artifact.integrity)
	if !ok {
		return 0, false
	}
	srcPath := filepath.Join(contentRoot, algo, hexDigest[0:2], hexDigest[2:4], hexDigest[4:])
	if !isolation.Within(contentRoot, srcPath) {
		return 0, false
	}
	dstContentPath := filepath.Join(dstCacache, "content-v2", algo, hexDigest[0:2], hexDigest[2:4], hexDigest[4:])
	if !isolation.Within(dstCacache, dstContentPath) {
		return 0, false
	}
	size, ok := copyVerifiedNPMBlob(srcPath, dstContentPath, algo, wantDigest)
	if !ok {
		return 0, false
	}
	key := "make-fetch-happen:request-cache:" + artifact.resolved
	keySum := sha256.Sum256([]byte(key))
	keyHex := hex.EncodeToString(keySum[:])
	dstIndexPath := filepath.Join(dstCacache, "index-v5", keyHex[0:2], keyHex[2:4], keyHex[4:])
	if !isolation.Within(dstCacache, dstIndexPath) {
		return 0, false
	}
	entry := npmCacheIndexEntry{
		Key:       key,
		Integrity: artifact.integrity,
		Time:      nowMs,
		Size:      size,
		Metadata: npmCacheIndexMetadata{
			Time:       nowMs,
			URL:        artifact.resolved,
			ReqHeaders: map[string]string{},
			ResHeaders: map[string]string{
				"cache-control": "public, immutable, max-age=31557600",
				"content-type":  "application/octet-stream",
			},
		},
	}
	payload, err := json.Marshal(entry)
	if err != nil {
		return 0, false
	}
	entrySum := sha1.Sum(payload)
	line := fmt.Sprintf("\n%x\t%s", entrySum, payload)
	if err := os.MkdirAll(filepath.Dir(dstIndexPath), 0o700); err != nil {
		return 0, false
	}
	if err := os.WriteFile(dstIndexPath, []byte(line), 0o600); err != nil {
		return 0, false
	}
	return size, true
}

func copyVerifiedNPMBlob(srcPath, dstPath, algo string, wantDigest []byte) (int64, bool) {
	if existing, err := os.Lstat(dstPath); err == nil && existing.Mode().IsRegular() {
		return existing.Size(), true
	}
	info, err := os.Lstat(srcPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxNPMTarballBytes {
		return 0, false
	}
	var hasher hash.Hash
	switch algo {
	case "sha512":
		hasher = sha512.New()
	case "sha256":
		hasher = sha256.New()
	default:
		return 0, false
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return 0, false
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		if closeErr := in.Close(); closeErr != nil {
			slog.Warn("close npm cache source blob", "error", closeErr)
		}
		return 0, false
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".blob-*")
	if err != nil {
		if closeErr := in.Close(); closeErr != nil {
			slog.Warn("close npm cache source blob", "error", closeErr)
		}
		return 0, false
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			if removeErr := os.Remove(tmpPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				slog.Warn("remove temporary npm cache blob", "error", removeErr)
			}
		}
	}()
	written, copyErr := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(in, maxNPMTarballBytes+1))
	inCloseErr := in.Close()
	tmpCloseErr := tmp.Close()
	if copyErr != nil || inCloseErr != nil || tmpCloseErr != nil || written > maxNPMTarballBytes {
		return 0, false
	}
	if !bytes.Equal(hasher.Sum(nil), wantDigest) {
		return 0, false
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return 0, false
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return 0, false
	}
	cleanup = false
	return written, true
}
