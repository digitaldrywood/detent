package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/instancelock"
)

var ErrWorkerProtocolIncompatible = errors.New("execution worker protocol is incompatible with the controller")
var ErrWorkerCriticalUpdate = errors.New("critical security release requires the existing exceptional update drain")

type WorkerArtifacts struct {
	service                            *Service
	root                               string
	installationRoot                   string
	installationID                     string
	mu                                 sync.Mutex
	prepareMu                          sync.Mutex
	reclaimMu                          sync.Mutex
	live                               map[string]int
	latest                             string
	latestArchive                      string
	prepared                           Status
	refusal                            error
	stageScan                          *os.File
	stageSubdirScan                    *os.File
	stageSubdirPath                    string
	stageChildRoot                     *os.Root
	stageChildScan                     *os.File
	stageChildInfo                     os.FileInfo
	stageChildLockInfo                 os.FileInfo
	stageChildDir                      string
	stageChildPath                     string
	stageChildBindingName              string
	stageChildGenID                    string
	stageChildKind                     stagingKind
	stageChildUnexpected               bool
	stageChildBindingUnlinked          bool
	stageChildBindingIncomplete        bool
	stageChildBindingPreIdentity       bool
	stageScanBudget                    int
	stageReclaimBudget                 int
	rootLockState                      stageLockPassState
	subdirLockState                    stageLockPassState
	subdirVerifyState                  map[string]stageLockVerifyState
	subdirSeenInScan                   map[string]struct{}
	beforeArchiveBinding               func(string) error
	beforeArchiveWrite                 func(string, []byte) ([]byte, error)
	beforeArchiveRename                func(string) error
	beforeInstallBinding               func(string) error
	beforeInstallRename                func(string) error
	beforeStaleLockRemove              func(string)
	beforeStageLockAcquire             func(string)
	beforeFinalStageDirRemove          func(string)
	afterFinalStageDirIdentityCheck    func(string)
	afterFinalStageDirQuarantineRename func(string, string) error
	afterFinalStageDirBindingUnlink    func(string, string) error
	beforeDeletingStageDirRemove       func(string) error
	removeBindingBeforeStageDirRemove  bool
}

type WorkerArtifact struct {
	binary  string
	Status  Status
	release func() error
	retain  func() (*WorkerArtifact, error)
}

func (a *WorkerArtifact) Command(ctx context.Context, args ...string) (*exec.Cmd, error) {
	if a == nil || a.binary == "" {
		return nil, errors.New("execution command requires a verified artifact")
	}
	return ReleaseCommand(ctx, a.binary, args...), nil
}

func (a *WorkerArtifact) Retain() (*WorkerArtifact, error) {
	if a == nil || a.retain == nil {
		return nil, errors.New("execution artifact is no longer owned")
	}
	return a.retain()
}

func NewWorkerArtifacts(service *Service, root string) (*WorkerArtifacts, error) {
	return NewControllerWorkerArtifacts(service, root, root)
}

func NewControllerWorkerArtifacts(service *Service, installationRoot, root string) (*WorkerArtifacts, error) {
	if service == nil || !filepath.IsAbs(installationRoot) || !filepath.IsAbs(root) {
		return nil, errors.New("worker artifacts require a release service and an absolute cache root")
	}
	cleanInstall := filepath.Clean(installationRoot)
	cleanRoot := filepath.Clean(root)
	if cleanRoot != cleanInstall && filepath.Dir(cleanRoot) != cleanInstall {
		return nil, errors.New("worker artifact controller cache root must be inside the installation root")
	}
	return &WorkerArtifacts{
		service:          service,
		root:             cleanRoot,
		installationRoot: cleanInstall,
		installationID:   canonicalInstallationID(cleanInstall),
		live:             make(map[string]int),
	}, nil
}

func (a *WorkerArtifact) Release() error {
	if a == nil || a.release == nil {
		return nil
	}
	return a.release()
}

func (a *WorkerArtifacts) HasPrepared() bool {
	if a == nil {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.prepared.VerifiedRelease
}

func (a *WorkerArtifacts) Acquire(ctx context.Context, preflight BinaryPreflight) (*WorkerArtifact, error) {
	return a.PrepareLaunch(ctx, preflight, nil)
}

func (a *WorkerArtifacts) AcquireLaunch(ctx context.Context, preflight BinaryPreflight, capture func(Status) error) (*WorkerArtifact, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.refusal != nil {
		return nil, a.refusal
	}
	if !a.prepared.VerifiedRelease {
		return nil, errors.New("no verified execution artifact has been prepared")
	}
	if capture != nil {
		if err := capture(a.prepared); err != nil {
			return nil, fmt.Errorf("capture worker launch: %w", err)
		}
	}
	data, err := os.ReadFile(a.prepared.Binary)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != a.prepared.BinarySHA256 {
		return nil, errors.New("prepared execution artifact failed integrity verification")
	}
	if preflight != nil {
		if err := preflight(ctx, a.prepared.Binary); err != nil {
			return nil, err
		}
	}
	return a.retainLocked(ctx, a.prepared, a.latest, a.latestArchive), nil
}

func (a *WorkerArtifacts) PrepareLaunch(ctx context.Context, preflight BinaryPreflight, capture func(Status) error) (*WorkerArtifact, error) {
	return a.prepareVersion(ctx, "", preflight, capture, true)
}

func (a *WorkerArtifacts) PrepareVersion(ctx context.Context, version string, preflight BinaryPreflight, capture func(Status) error) (*WorkerArtifact, error) {
	return a.prepareVersion(ctx, version, preflight, capture, true)
}

func (a *WorkerArtifacts) prepareVersion(ctx context.Context, version string, preflight BinaryPreflight, capture func(Status) error, reclaimStaging bool) (*WorkerArtifact, error) {
	a.prepareMu.Lock()
	defer a.prepareMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if reclaimStaging {
		if _, reclaimErr := a.ReclaimStaging(ctx); reclaimErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			discardUpdateError(reclaimErr)
		}
	}

	var release Release
	if version != "" {
		selected, _, err := a.service.publishedRelease(ctx, "v"+strings.TrimPrefix(version, "v"))
		if err != nil {
			return nil, fmt.Errorf("resolve worker release: %w", err)
		}
		release = selected
	} else {
		releases, err := a.service.cfg.Client.ListReleases(ctx)
		if err != nil {
			return nil, fmt.Errorf("resolve worker release: %w", err)
		}
		selected, found := selectLatestRelease(releases, false)
		if !found {
			return nil, errors.New("resolve worker release: no eligible worker release")
		}
		release = selected
	}
	status := Status{CurrentVersion: a.service.cfg.CurrentVersion, LatestVersion: displayVersion(release.TagName), LatestTag: release.TagName, Critical: releaseCritical(release)}
	if capture != nil {
		if err := capture(status); err != nil {
			if errors.Is(err, ErrWorkerCriticalUpdate) {
				a.mu.Lock()
				a.refusal = err
				a.mu.Unlock()
			}
			return nil, fmt.Errorf("capture worker launch: %w", err)
		}
	}
	if err := os.MkdirAll(a.root, 0o700); err != nil {
		return nil, fmt.Errorf("create worker artifact cache: %w", err)
	}
	var stageLock *instancelock.Lock
	var stageGenID string
	var stageLockPath string
	keepStageLockFile := false
	ensureStageLock := func() (string, *instancelock.Lock, error) {
		if stageLock != nil {
			return stageGenID, stageLock, nil
		}
		genID, lock, lockPath, lockErr := acquireStageLock(a.root, a.installationID)
		if lockErr != nil {
			return "", nil, lockErr
		}
		stageGenID = genID
		stageLock = lock
		stageLockPath = lockPath
		return stageGenID, stageLock, nil
	}
	defer func() {
		if stageLock == nil {
			return
		}
		if keepStageLockFile {
			discardUpdateError(stageLock.ClosePreservingOwner())
			return
		}
		discardUpdateError(retireStageLock(stageLock, stageLockPath))
	}()
	service := *a.service
	assets, err := SelectReleaseAssets(release, service.cfg.GOOS, service.cfg.GOARCH)
	if err != nil {
		return nil, fmt.Errorf("select worker platform: %w", err)
	}
	cache := &workerArchiveCache{
		ReleaseClient:     service.cfg.Client,
		root:              a.root,
		installationID:    a.installationID,
		assets:            assets,
		ensureStageLock:   ensureStageLock,
		beforeBinding:     a.beforeArchiveBinding,
		beforeWrite:       a.beforeArchiveWrite,
		beforeRename:      a.beforeArchiveRename,
		markKeepStageLock: func() { keepStageLockFile = true },
	}
	service.cfg.Client = cache
	status, prepared, err := service.prepareReleaseBinary(ctx, status, release)
	if err != nil {
		return nil, fmt.Errorf("verify worker release: %w", err)
	}
	binary, mode := prepared.binary, prepared.mode
	genID, lock, err := ensureStageLock()
	if err != nil {
		return nil, err
	}
	staging, stageInfo, interruptedBinding, err := createBoundStageDir(a.root, stagingInstallNamePrefix(a.installationID, genID), a.installationID, genID, lock, a.beforeInstallBinding)
	if err != nil {
		if interruptedBinding {
			keepStageLockFile = true
			return nil, err
		}
		if staging != "" && stageInfo != nil {
			if removeErr := removeOwnedCreatorStageDir(stagingKindInstall, staging, stageInfo, a.installationID, genID, false, lock); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				keepStageLockFile = true
				discardUpdateError(removeErr)
			}
		} else if staging != "" {
			keepStageLockFile = true
		}
		return nil, fmt.Errorf("stage worker artifact: %w", err)
	}
	keepStaging := false
	defer func() {
		if keepStaging {
			return
		}
		if removeErr := removeOwnedCreatorStageDir(stagingKindInstall, staging, stageInfo, a.installationID, genID, true, lock); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			keepStageLockFile = true
			discardUpdateError(removeErr)
		}
	}()
	name := projectName
	if service.cfg.GOOS == "windows" {
		name = windowsExecutableName
	}
	identity := binaryIdentityVerifier(service.cfg.BinaryVerifier, status.LatestVersion, status.LatestCommit)
	target := filepath.Join(staging, name)
	if err := replaceBinaryNow(ctx, Replacement{Context: ctx, Target: target, Binary: binary, Mode: mode, GOOS: service.cfg.GOOS, Verify: identity, Preflight: candidateIdentityPreflight(identity, preflight), Sign: service.cfg.BinarySigner}); err != nil {
		if errors.Is(err, ErrWorkerProtocolIncompatible) {
			a.mu.Lock()
			a.refusal = err
			a.mu.Unlock()
		}
		return nil, fmt.Errorf("prepare worker executable: %w", err)
	}
	installed, err := os.ReadFile(target)
	if err != nil {
		return nil, fmt.Errorf("read worker executable: %w", err)
	}
	digest := sha256.Sum256(installed)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.beforeInstallRename != nil {
		if err := a.beforeInstallRename(staging); err != nil {
			keepStaging = true
			keepStageLockFile = true
			return nil, err
		}
	}
	status.BinarySHA256 = hex.EncodeToString(digest[:])
	a.mu.Lock()
	defer a.mu.Unlock()
	directory := filepath.Join(a.root, "worker-"+status.BinarySHA256)
	path := filepath.Join(directory, name)
	if existing, err := os.ReadFile(path); err == nil {
		if sha256.Sum256(existing) != digest {
			return nil, errors.New("cached worker executable failed integrity verification")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read cached worker executable: %w", err)
	} else if err := verifyStageDirIdentity(staging, stageInfo); err != nil {
		return nil, fmt.Errorf("verify worker artifact staging: %w", err)
	} else if err := os.Rename(staging, directory); err != nil {
		return nil, fmt.Errorf("install immutable worker artifact: %w", err)
	} else {
		discardUpdateError(removeInstallStageBinding(directory))
	}
	status.Binary = path
	status.FailureReason = ""
	status.VerifiedRelease = true
	status.Action = ActionUpdated
	a.latest, a.latestArchive = directory, cache.path
	a.prepared, a.refusal = status, nil
	return a.retainLocked(ctx, status, directory, cache.path), nil
}

const releaseStagingReclaimTimeout = 5 * time.Second

func (a *WorkerArtifacts) retainLocked(ctx context.Context, status Status, directory, archive string) *WorkerArtifact {
	a.live[directory]++
	a.live[archive]++
	released := false
	return &WorkerArtifact{Status: status, binary: status.Binary, retain: func() (*WorkerArtifact, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if released || a.live[directory] == 0 {
			return nil, errors.New("execution artifact is no longer owned")
		}
		data, err := os.ReadFile(status.Binary)
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(data)
		if hex.EncodeToString(digest[:]) != status.BinarySHA256 {
			return nil, errors.New("retained execution artifact failed integrity verification")
		}
		return a.retainLocked(ctx, status, directory, archive), nil
	}, release: func() error {
		a.mu.Lock()
		if !released {
			released = true
			for _, path := range []string{directory, archive} {
				if a.live[path] > 1 {
					a.live[path]--
				} else {
					delete(a.live, path)
				}
			}
		}
		pruneErr := a.pruneLocked()
		a.mu.Unlock()
		reclaimCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseStagingReclaimTimeout)
		defer cancel()
		_, reclaimErr := a.ReclaimStaging(reclaimCtx)
		discardUpdateError(reclaimErr)
		return pruneErr
	}}
}

func (a *WorkerArtifacts) pruneLocked() error {
	if !a.prepareMu.TryLock() {
		return nil
	}
	defer a.prepareMu.Unlock()
	entries, err := os.ReadDir(a.root)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		prefix := "archive-"
		if entry.IsDir() {
			prefix = "worker-"
		}
		key := strings.TrimPrefix(entry.Name(), prefix)
		digest, err := hex.DecodeString(key)
		if !strings.HasPrefix(entry.Name(), prefix) || err != nil || len(digest) != sha256.Size {
			continue
		}
		path := filepath.Join(a.root, entry.Name())
		if path != a.latest && path != a.latestArchive && a.live[path] == 0 {
			errs = append(errs, os.RemoveAll(path))
		}
	}
	return errors.Join(errs...)
}

func removeWorkerStaging(path string) {
	removeErr := os.RemoveAll(path)
	discardUpdateError(removeErr)
}

type workerArchiveCache struct {
	ReleaseClient
	root              string
	installationID    string
	assets            ReleaseAssets
	checksums         []byte
	path              string
	ensureStageLock   func() (string, *instancelock.Lock, error)
	beforeBinding     func(string) error
	beforeWrite       func(string, []byte) ([]byte, error)
	beforeRename      func(string) error
	markKeepStageLock func()
}

func (c *workerArchiveCache) Download(ctx context.Context, url string) ([]byte, error) {
	if url != c.assets.Archive.BrowserDownloadURL {
		data, err := c.ReleaseClient.Download(ctx, url)
		if url == c.assets.Checksum.BrowserDownloadURL && err == nil {
			c.checksums = data
		}
		return data, err
	}
	expected, found := expectedChecksum(c.checksums, c.assets.Archive.Name)
	if !found {
		return nil, errors.New("worker archive checksum is unavailable")
	}
	key := sha256.Sum256([]byte(expected))
	path := filepath.Join(c.root, "archive-"+hex.EncodeToString(key[:]))
	c.path = path
	if data, err := os.ReadFile(path); err == nil {
		if VerifyChecksum(c.checksums, c.assets.Archive.Name, data) == nil {
			return data, nil
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove corrupt worker archive: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	data, err := c.ReleaseClient.Download(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := VerifyChecksum(c.checksums, c.assets.Archive.Name, data); err != nil {
		return nil, err
	}
	genID := ""
	var stageLock *instancelock.Lock
	if c.ensureStageLock != nil {
		var err error
		genID, stageLock, err = c.ensureStageLock()
		if err != nil {
			return nil, err
		}
	}
	stagingDir, stageInfo, interruptedBinding, err := createBoundStageDir(c.root, stagingArchiveNamePrefix(c.installationID, genID), c.installationID, genID, stageLock, c.beforeBinding)
	if err != nil {
		if interruptedBinding {
			if c.markKeepStageLock != nil {
				c.markKeepStageLock()
			}
			return nil, err
		}
		if stagingDir != "" && stageInfo != nil {
			if removeErr := removeOwnedCreatorStageDir(stagingKindArchive, stagingDir, stageInfo, c.installationID, genID, false, stageLock); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				if c.markKeepStageLock != nil {
					c.markKeepStageLock()
				}
				discardUpdateError(removeErr)
			}
		} else if stagingDir != "" && c.markKeepStageLock != nil {
			c.markKeepStageLock()
		}
		return nil, err
	}
	keepStaging := false
	defer func() {
		if keepStaging {
			return
		}
		if removeErr := removeOwnedCreatorStageDir(stagingKindArchive, stagingDir, stageInfo, c.installationID, genID, true, stageLock); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			if c.markKeepStageLock != nil {
				c.markKeepStageLock()
			}
			discardUpdateError(removeErr)
		}
	}()
	stagingPath := filepath.Join(stagingDir, archiveStageFileName)
	file, err := os.OpenFile(stagingPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if c.beforeWrite != nil {
		if prefix, interruptErr := c.beforeWrite(stagingDir, data); interruptErr != nil {
			if len(prefix) > 0 {
				if writeErr := writeBinaryTemp(file, prefix, 0o600); writeErr != nil {
					return nil, errors.Join(interruptErr, writeErr)
				}
			} else {
				discardUpdateError(file.Close())
			}
			keepStaging = true
			if c.markKeepStageLock != nil {
				c.markKeepStageLock()
			}
			return nil, interruptErr
		}
	}
	if err := writeBinaryTemp(file, data, 0o600); err != nil {
		return nil, err
	}
	if c.beforeRename != nil {
		if err := c.beforeRename(stagingDir); err != nil {
			keepStaging = true
			if c.markKeepStageLock != nil {
				c.markKeepStageLock()
			}
			return nil, err
		}
	}
	if err := verifyStageDirIdentity(stagingDir, stageInfo); err != nil {
		return nil, fmt.Errorf("verify worker archive staging: %w", err)
	}
	if err := os.Rename(stagingPath, path); err != nil {
		return nil, err
	}
	return data, nil
}
