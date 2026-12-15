package retention

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/workspace/internal/sourcelock"
	"github.com/digitaldrywood/detent/internal/workspace/internal/workpath"
)

const (
	CheckoutStagingPrefix            = ".runner-checkout-"
	checkoutRetirePrefix             = ".runner-checkout-retire-"
	CheckoutIdentityFile             = "detent-runner-checkout.json"
	checkoutIdentityTempFile         = ".detent-runner-checkout.json.tmp"
	checkoutIdentitySchema           = 1
	defaultCheckoutRetentionBudget   = 8
	defaultCheckoutRetentionMaxBytes = 256 << 20
)

type CheckoutRemovalEntry struct {
	Kind       string `json:"kind"`
	Size       int64  `json:"size,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	LinkTarget string `json:"link_target,omitempty"`
}

type CheckoutRemovalManifest struct {
	Entries map[string]CheckoutRemovalEntry `json:"entries"`
}

type CheckoutIdentity struct {
	Schema                 int                      `json:"schema"`
	ProjectID              string                   `json:"project_id,omitempty"`
	Workdir                string                   `json:"workdir"`
	StagingDir             string                   `json:"staging_dir,omitempty"`
	PayloadIdentity        string                   `json:"payload_identity,omitempty"`
	Repository             string                   `json:"repository,omitempty"`
	RemovalCommitted       bool                     `json:"removal_committed,omitempty"`
	RemovalManifest        *CheckoutRemovalManifest `json:"removal_manifest,omitempty"`
	ProvisionedTags        map[string]string        `json:"provisioned_tags,omitempty"`
	ProvisionedRemoteRefs  map[string]string        `json:"provisioned_remote_refs,omitempty"`
	ProvisionedHooks       map[string]string        `json:"provisioned_hooks,omitempty"`
	ProvisionedInfo        map[string]string        `json:"provisioned_info,omitempty"`
	ProvisionedDescription string                   `json:"provisioned_description,omitempty"`
	ProvisionedConfig      map[string][]string      `json:"provisioned_config,omitempty"`
	CreatedAt              time.Time                `json:"created_at"`
}

type checkoutProvisionedMetadata struct {
	tags                map[string]string
	remoteRefs          map[string]string
	submoduleRemoteRefs map[string]map[string]string
	hooks               map[string]string
	info                map[string]string
	description         string
	config              map[string][]string
}

func (id CheckoutIdentity) provisionedMetadata() checkoutProvisionedMetadata {
	return checkoutProvisionedMetadata{
		tags:        id.ProvisionedTags,
		remoteRefs:  id.ProvisionedRemoteRefs,
		hooks:       id.ProvisionedHooks,
		info:        id.ProvisionedInfo,
		description: id.ProvisionedDescription,
		config:      id.ProvisionedConfig,
	}
}

func checkoutIdentitiesMatch(a, b CheckoutIdentity) bool {
	return a.ProjectID == b.ProjectID &&
		a.Repository == b.Repository &&
		a.PayloadIdentity == b.PayloadIdentity &&
		a.CreatedAt.Equal(b.CreatedAt) &&
		maps.Equal(a.ProvisionedTags, b.ProvisionedTags) &&
		maps.Equal(a.ProvisionedRemoteRefs, b.ProvisionedRemoteRefs) &&
		maps.Equal(a.ProvisionedHooks, b.ProvisionedHooks) &&
		maps.Equal(a.ProvisionedInfo, b.ProvisionedInfo) &&
		a.ProvisionedDescription == b.ProvisionedDescription &&
		maps.EqualFunc(a.ProvisionedConfig, b.ProvisionedConfig, slices.Equal)
}

type ProjectCheckoutRetention struct {
	WorkspaceRoot    string
	ActiveWorkdirs   map[string]struct{}
	ActiveProjectIDs map[string]struct{}
	IsWorkdirActive  func(canonicalWorkdir string) bool
	IsProjectActive  func(projectID string) bool
	Budget           int
	MaxBytes         int64
}

var activeCheckoutPaths = struct {
	mu     sync.Mutex
	counts map[string]int
}{counts: make(map[string]int)}

func TrackActiveCheckoutPath(paths ...string) func() {
	tracked := make([]string, 0, len(paths))
	activeCheckoutPaths.mu.Lock()
	for _, path := range paths {
		if path == "" {
			continue
		}
		key := canonicalCheckoutRetentionPath(path)
		activeCheckoutPaths.counts[key]++
		tracked = append(tracked, key)
	}
	activeCheckoutPaths.mu.Unlock()
	return func() {
		activeCheckoutPaths.mu.Lock()
		for _, key := range tracked {
			if activeCheckoutPaths.counts[key] <= 1 {
				delete(activeCheckoutPaths.counts, key)
			} else {
				activeCheckoutPaths.counts[key]--
			}
		}
		activeCheckoutPaths.mu.Unlock()
	}
}

func isActiveCheckoutPath(path string) bool {
	key := canonicalCheckoutRetentionPath(path)
	activeCheckoutPaths.mu.Lock()
	defer activeCheckoutPaths.mu.Unlock()
	return activeCheckoutPaths.counts[key] > 0
}

func CheckoutPayloadIdentity(path string) string {
	return checkoutPathIdentity(path)
}

func WriteCheckoutStagingIdentity(stagingDir, workdir, projectID, repository string) error {
	return WriteCheckoutStagingIdentityForPayload(stagingDir, workdir, projectID, repository, checkoutPathIdentity(filepath.Join(stagingDir, "checkout")))
}

func WriteCheckoutStagingIdentityForPayload(stagingDir, workdir, projectID, repository, payloadIdentity string) error {
	return WriteCheckoutStagingIdentityForWrapper(stagingDir, "", workdir, projectID, repository, payloadIdentity)
}

func WriteCheckoutStagingIdentityForWrapper(stagingDir, expectedStagingID, workdir, projectID, repository, payloadIdentity string) error {
	dirInfo, err := os.Lstat(stagingDir)
	if err != nil {
		return fmt.Errorf("inspect checkout staging directory: %w", err)
	}
	if !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("checkout staging path is not a directory: %s", stagingDir)
	}
	if expectedStagingID != "" && checkoutPathIdentity(stagingDir) != expectedStagingID {
		return fmt.Errorf("checkout staging wrapper identity mismatch: %s", stagingDir)
	}
	dirRoot, err := os.OpenRoot(stagingDir)
	if err != nil {
		return fmt.Errorf("open checkout identity directory: %w", err)
	}
	rootInfo, statErr := dirRoot.Stat(".")
	if statErr != nil || !os.SameFile(dirInfo, rootInfo) {
		return errors.Join(fmt.Errorf("checkout staging directory changed during inspection: %s", stagingDir), dirRoot.Close())
	}
	if expectedStagingID != "" && CheckoutRootIdentity(dirRoot, ".") != expectedStagingID {
		return errors.Join(fmt.Errorf("checkout staging wrapper identity mismatch: %s", stagingDir), dirRoot.Close())
	}
	record := CheckoutIdentity{
		Schema:          checkoutIdentitySchema,
		ProjectID:       projectID,
		Workdir:         canonicalCheckoutRetentionPath(workdir),
		StagingDir:      canonicalCheckoutRetentionPath(stagingDir),
		PayloadIdentity: payloadIdentity,
		Repository:      strings.ToLower(strings.TrimSpace(repository)),
		CreatedAt:       time.Now().UTC(),
	}
	writeErr := writeCheckoutIdentityInRoot(dirRoot, CheckoutIdentityFile, record)
	return errors.Join(writeErr, dirRoot.Close())
}

var (
	errCheckoutNotGitDir     = errors.New("checkout is not a git directory")
	errCheckoutNoHooksDir    = errors.New("checkout has no hooks directory")
	errCheckoutNoInfoDir     = errors.New("checkout has no info directory")
	errCheckoutNoDescription = errors.New("checkout has no description file")
	errCheckoutNoConfig      = errors.New("checkout has no config file")
)

func WriteCheckoutIdentity(ctx context.Context, checkoutDir, workdir, projectID, repository string) error {
	return WriteCheckoutIdentityForPayload(ctx, checkoutDir, workdir, projectID, repository, "")
}

func WriteCheckoutIdentityForPayload(ctx context.Context, checkoutDir, workdir, projectID, repository, expectedPayloadID string) (resultErr error) {
	dirInfo, err := os.Lstat(checkoutDir)
	if err != nil {
		return fmt.Errorf("inspect checkout directory: %w", err)
	}
	if !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("checkout path is not a directory: %s", checkoutDir)
	}
	checkoutRoot, err := os.OpenRoot(checkoutDir)
	if err != nil {
		return fmt.Errorf("open checkout directory: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, checkoutRoot.Close()) }()
	rootInfo, err := checkoutRoot.Stat(".")
	if err != nil {
		return fmt.Errorf("stat checkout root: %w", err)
	}
	if !os.SameFile(dirInfo, rootInfo) {
		return fmt.Errorf("checkout directory changed during inspection: %s", checkoutDir)
	}
	payloadIdentity := CheckoutRootIdentity(checkoutRoot, ".")
	if payloadIdentity == "" {
		return fmt.Errorf("resolve checkout filesystem identity: %s", checkoutDir)
	}
	if expectedPayloadID != "" && payloadIdentity != expectedPayloadID {
		return fmt.Errorf("checkout payload identity mismatch: %s", checkoutDir)
	}
	gitInfo, err := checkoutRoot.Lstat(".git")
	if errors.Is(err, fs.ErrNotExist) {
		if mkErr := checkoutRoot.Mkdir(".git", 0o700); mkErr != nil {
			return fmt.Errorf("create checkout metadata directory: %w", mkErr)
		}
	} else if err != nil {
		return fmt.Errorf("inspect checkout git directory: %w", err)
	} else if !gitInfo.IsDir() || gitInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("checkout git metadata is not a directory: %s", filepath.Join(checkoutDir, ".git"))
	}
	gitDir := filepath.Join(checkoutDir, ".git")
	ceiling := filepath.Dir(canonicalCheckoutRetentionPath(checkoutDir))
	tagCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	provisionedTags, err := readCheckoutProvisionedTags(tagCtx, ceiling, gitDir)
	if err != nil && !errors.Is(err, errCheckoutNotGitDir) {
		return err
	}
	provisionedRemoteRefs, err := readCheckoutProvisionedRemoteRefs(tagCtx, ceiling, gitDir)
	if err != nil && !errors.Is(err, errCheckoutNotGitDir) {
		return err
	}
	provisionedHooks, err := readCheckoutProvisionedHooks(gitDir)
	if err != nil && !errors.Is(err, errCheckoutNoHooksDir) {
		return err
	}
	provisionedInfo, err := readCheckoutProvisionedInfo(gitDir)
	if err != nil && !errors.Is(err, errCheckoutNoInfoDir) {
		return err
	}
	provisionedDescription, err := readCheckoutProvisionedDescription(gitDir)
	if err != nil && !errors.Is(err, errCheckoutNoDescription) {
		return err
	}
	provisionedConfig, err := readCheckoutProvisionedConfig(tagCtx, ceiling, gitDir)
	if err != nil && !errors.Is(err, errCheckoutNoConfig) {
		return err
	}
	if expectedPayloadID != "" && CheckoutRootIdentity(checkoutRoot, ".") != expectedPayloadID {
		return fmt.Errorf("checkout payload identity mismatch: %s", checkoutDir)
	}
	record := CheckoutIdentity{
		Schema:                 checkoutIdentitySchema,
		ProjectID:              projectID,
		Workdir:                canonicalCheckoutRetentionPath(workdir),
		PayloadIdentity:        payloadIdentity,
		Repository:             strings.ToLower(strings.TrimSpace(repository)),
		ProvisionedTags:        provisionedTags,
		ProvisionedRemoteRefs:  provisionedRemoteRefs,
		ProvisionedHooks:       provisionedHooks,
		ProvisionedInfo:        provisionedInfo,
		ProvisionedDescription: provisionedDescription,
		ProvisionedConfig:      provisionedConfig,
		CreatedAt:              time.Now().UTC(),
	}
	return writeCheckoutIdentityInRoot(checkoutRoot, filepath.Join(".git", CheckoutIdentityFile), record)
}

func CleanupCheckoutStaging(stagingDir, expectedPayloadID string) error {
	return CleanupCheckoutStagingWithIdentity(stagingDir, "", expectedPayloadID)
}

func CleanupCheckoutStagingWithIdentity(stagingDir, expectedStagingID, expectedPayloadID string) error {
	dirInfo, err := os.Lstat(stagingDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect checkout staging directory: %w", err)
	}
	if !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if expectedStagingID != "" && checkoutPathIdentity(stagingDir) != expectedStagingID {
		return nil
	}
	stagingRoot, err := os.OpenRoot(stagingDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open checkout staging directory: %w", err)
	}
	rootInfo, statErr := stagingRoot.Stat(".")
	if statErr != nil || !os.SameFile(dirInfo, rootInfo) {
		return stagingRoot.Close()
	}
	if expectedStagingID != "" && CheckoutRootIdentity(stagingRoot, ".") != expectedStagingID {
		return stagingRoot.Close()
	}
	preserved := false
	if payloadInfo, statErr := stagingRoot.Lstat("checkout"); statErr == nil {
		if !payloadInfo.IsDir() || payloadInfo.Mode()&os.ModeSymlink != 0 || expectedPayloadID == "" || CheckoutRootIdentity(stagingRoot, "checkout") != expectedPayloadID {
			preserved = true
		} else {
			payloadRoot, openErr := stagingRoot.OpenRoot("checkout")
			if errors.Is(openErr, fs.ErrNotExist) {
				// Already removed concurrently.
			} else if openErr != nil {
				return errors.Join(openErr, stagingRoot.Close())
			} else {
				openedPayloadInfo, pStatErr := payloadRoot.Stat(".")
				if pStatErr != nil || !os.SameFile(payloadInfo, openedPayloadInfo) || CheckoutRootIdentity(payloadRoot, ".") != expectedPayloadID {
					preserved = true
					if closeErr := payloadRoot.Close(); closeErr != nil {
						return errors.Join(closeErr, stagingRoot.Close())
					}
				} else {
					rmErr := removeCheckoutRootContents(payloadRoot)
					closeErr := payloadRoot.Close()
					if err := errors.Join(rmErr, closeErr); err != nil {
						return errors.Join(err, stagingRoot.Close())
					}
					if afterPayloadInfo, aStatErr := stagingRoot.Lstat("checkout"); aStatErr == nil {
						if os.SameFile(payloadInfo, afterPayloadInfo) && CheckoutRootIdentity(stagingRoot, "checkout") == expectedPayloadID {
							if rmDirErr := stagingRoot.Remove("checkout"); rmDirErr != nil && !errors.Is(rmDirErr, fs.ErrNotExist) {
								if dirIsNonEmpty(stagingRoot, "checkout") {
									preserved = true
								} else {
									return errors.Join(rmDirErr, stagingRoot.Close())
								}
							}
						} else {
							preserved = true
						}
					} else if !errors.Is(aStatErr, fs.ErrNotExist) {
						return errors.Join(aStatErr, stagingRoot.Close())
					}
				}
			}
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return errors.Join(statErr, stagingRoot.Close())
	}
	var removeMarkerErr error
	if err := removeTempIdentityInRoot(stagingRoot); err != nil {
		removeMarkerErr = errors.Join(removeMarkerErr, err)
	}
	if markerInfo, statErr := stagingRoot.Lstat(CheckoutIdentityFile); statErr == nil && markerInfo.Mode().IsRegular() {
		if err := stagingRoot.Remove(CheckoutIdentityFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
			removeMarkerErr = errors.Join(removeMarkerErr, err)
		}
	} else if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		removeMarkerErr = errors.Join(removeMarkerErr, statErr)
	}
	closeErr := stagingRoot.Close()
	if err := errors.Join(removeMarkerErr, closeErr); err != nil {
		return err
	}
	if preserved {
		return nil
	}
	afterInfo, statErr := os.Lstat(stagingDir)
	if errors.Is(statErr, fs.ErrNotExist) {
		return nil
	}
	if statErr != nil || !afterInfo.IsDir() || afterInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(dirInfo, afterInfo) {
		return nil
	}
	if err := os.Remove(stagingDir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		if entries, readErr := os.ReadDir(stagingDir); readErr == nil && len(entries) > 0 {
			return nil
		}
		return err
	}
	return nil
}

func readCheckoutProvisionedHooks(gitDir string) (hooks map[string]string, resultErr error) {
	hooksDir := filepath.Join(gitDir, "hooks")
	info, err := os.Lstat(hooksDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errCheckoutNoHooksDir
	}
	if err != nil {
		return nil, fmt.Errorf("inspect checkout hooks directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errCheckoutNoHooksDir
	}
	hooksRoot, err := os.OpenRoot(hooksDir)
	if err != nil {
		return nil, fmt.Errorf("open checkout hooks directory: %w", err)
	}
	defer func() {
		resultErr = errors.Join(resultErr, hooksRoot.Close())
	}()
	entries, err := os.ReadDir(hooksDir)
	if err != nil {
		return nil, fmt.Errorf("read checkout hooks directory: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".sample") {
			continue
		}
		entryInfo, statErr := hooksRoot.Lstat(name)
		if statErr != nil || !entryInfo.Mode().IsRegular() {
			continue
		}
		digest, hashErr := hashRegularFileInRoot(hooksRoot, name)
		if hashErr != nil {
			return nil, fmt.Errorf("hash checkout hook %s: %w", name, hashErr)
		}
		if hooks == nil {
			hooks = make(map[string]string)
		}
		hooks[name] = digest
	}
	return hooks, nil
}

func readCheckoutProvisionedInfo(gitDir string) (infoFiles map[string]string, resultErr error) {
	infoDir := filepath.Join(gitDir, "info")
	info, err := os.Lstat(infoDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errCheckoutNoInfoDir
	}
	if err != nil {
		return nil, fmt.Errorf("inspect checkout info directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errCheckoutNoInfoDir
	}
	infoRoot, err := os.OpenRoot(infoDir)
	if err != nil {
		return nil, fmt.Errorf("open checkout info directory: %w", err)
	}
	defer func() {
		resultErr = errors.Join(resultErr, infoRoot.Close())
	}()
	entries, err := os.ReadDir(infoDir)
	if err != nil {
		return nil, fmt.Errorf("read checkout info directory: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		entryInfo, statErr := infoRoot.Lstat(name)
		if statErr != nil || !entryInfo.Mode().IsRegular() {
			continue
		}
		digest, hashErr := hashRegularFileInRoot(infoRoot, name)
		if hashErr != nil {
			return nil, fmt.Errorf("hash checkout info file %s: %w", name, hashErr)
		}
		if infoFiles == nil {
			infoFiles = make(map[string]string)
		}
		infoFiles[name] = digest
	}
	return infoFiles, nil
}

func readCheckoutProvisionedDescription(gitDir string) (description string, resultErr error) {
	descPath := filepath.Join(gitDir, "description")
	info, err := os.Lstat(descPath)
	if errors.Is(err, os.ErrNotExist) {
		return "", errCheckoutNoDescription
	}
	if err != nil {
		return "", fmt.Errorf("inspect checkout description: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("checkout description is not a regular file: %s", descPath)
	}
	gitRoot, err := os.OpenRoot(gitDir)
	if err != nil {
		return "", fmt.Errorf("open checkout git directory: %w", err)
	}
	defer func() {
		resultErr = errors.Join(resultErr, gitRoot.Close())
	}()
	digest, err := hashRegularFileInRoot(gitRoot, "description")
	if err != nil {
		return "", fmt.Errorf("hash checkout description: %w", err)
	}
	return digest, nil
}

func readCheckoutProvisionedConfig(ctx context.Context, ceiling, gitDir string) (map[string][]string, error) {
	configPath := filepath.Join(gitDir, "config")
	info, err := os.Lstat(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errCheckoutNoConfig
	}
	if err != nil {
		return nil, fmt.Errorf("inspect checkout config: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("checkout config is not a regular file: %s", configPath)
	}
	out, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "config", "--file", configPath, "--list", "-z")
	if err != nil {
		return nil, fmt.Errorf("read checkout config: %w", err)
	}
	return parseGitConfigNullList(out), nil
}

func parseGitConfigNullList(raw string) map[string][]string {
	var entries map[string][]string
	for _, entry := range strings.Split(raw, "\x00") {
		if entry == "" {
			continue
		}
		key, value, _ := strings.Cut(entry, "\n")
		if entries == nil {
			entries = make(map[string][]string)
		}
		entries[key] = append(entries[key], value)
	}
	return entries
}

func hashRegularFileInRoot(dirRoot *os.Root, name string) (string, error) {
	_, digest, err := hashAndSizeRegularFileInRoot(dirRoot, name)
	return digest, err
}

func hashAndSizeRegularFileInRoot(dirRoot *os.Root, name string) (int64, string, error) {
	info, err := dirRoot.Lstat(name)
	if err != nil {
		return 0, "", err
	}
	if !info.Mode().IsRegular() {
		return 0, "", fmt.Errorf("not a regular file: %s", name)
	}
	f, err := dirRoot.Open(name)
	if err != nil {
		return 0, "", err
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, f)
	closeErr := f.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func writeCheckoutIdentityInRoot(dirRoot *os.Root, relPath string, record CheckoutIdentity) error {
	return writeCheckoutIdentityAtomicInRoot(dirRoot, relPath, record, nil)
}

func writeCheckoutIdentityAtomicInRoot(dirRoot *os.Root, relPath string, record CheckoutIdentity, beforeRename func(string) error) error {
	payload, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode checkout identity: %w", err)
	}
	tmpRel := checkoutIdentityTempFile
	if dir := filepath.Dir(relPath); dir != "." && dir != "" {
		tmpRel = filepath.Join(dir, checkoutIdentityTempFile)
	}
	if err := dirRoot.Remove(tmpRel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("clear checkout identity temp file: %w", err)
	}
	file, err := dirRoot.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("write checkout identity: %w", err)
	}
	_, writeErr := file.Write(payload)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		if rmErr := dirRoot.Remove(tmpRel); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			err = errors.Join(err, rmErr)
		}
		return fmt.Errorf("persist checkout identity: %w", err)
	}
	if beforeRename != nil {
		if err := beforeRename(tmpRel); err != nil {
			return err
		}
	}
	if err := dirRoot.Rename(tmpRel, relPath); err != nil {
		if rmErr := dirRoot.Remove(tmpRel); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			err = errors.Join(err, rmErr)
		}
		return fmt.Errorf("publish checkout identity: %w", err)
	}
	return nil
}

func readCheckoutProvisionedTags(ctx context.Context, ceiling, gitDir string) (map[string]string, error) {
	if !isCheckoutGitDir(gitDir) {
		return nil, errCheckoutNotGitDir
	}
	out, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "for-each-ref", "--format=%(objectname) %(refname)", "refs/tags")
	if err != nil {
		return nil, fmt.Errorf("inspect checkout tags: %w", err)
	}
	var tags map[string]string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		objectName, refName, ok := strings.Cut(line, " ")
		if !ok || objectName == "" || !strings.HasPrefix(refName, "refs/tags/") {
			return nil, fmt.Errorf("parse checkout tag ref %q", line)
		}
		if tags == nil {
			tags = make(map[string]string)
		}
		tags[refName] = objectName
	}
	return tags, nil
}

func readCheckoutProvisionedRemoteRefs(ctx context.Context, ceiling, gitDir string) (map[string]string, error) {
	if !isCheckoutGitDir(gitDir) {
		return nil, errCheckoutNotGitDir
	}
	out, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "for-each-ref", "--format=%(objectname) %(refname)", "refs/remotes/origin")
	if err != nil {
		return nil, fmt.Errorf("inspect checkout origin refs: %w", err)
	}
	var refs map[string]string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		objectName, refName, ok := strings.Cut(line, " ")
		if !ok || objectName == "" || !strings.HasPrefix(refName, "refs/remotes/origin/") {
			return nil, fmt.Errorf("parse checkout origin ref %q", line)
		}
		if refName == "refs/remotes/origin/HEAD" {
			continue
		}
		if refs == nil {
			refs = make(map[string]string)
		}
		refs[refName] = objectName
	}
	return refs, nil
}

type retireAfterRenameHookKey struct{}

type retireDuringRemovalHookKey struct{}

type commitIdentityBeforeRenameHookKey struct{}

type originRemoteTagsHookKey struct{}

type originRemoteHeadsHookKey struct{}

func commitStagingRemoval(
	ctx context.Context,
	stagingRoot *os.Root,
	identity CheckoutIdentity,
	payloadIdentity string,
	manifest *CheckoutRemovalManifest,
) error {
	if identity.PayloadIdentity == "" {
		identity.PayloadIdentity = payloadIdentity
	}
	identity.RemovalCommitted = true
	identity.RemovalManifest = manifest
	var beforeRename func(string) error
	if hook, ok := ctx.Value(commitIdentityBeforeRenameHookKey{}).(func(string) error); ok {
		beforeRename = hook
	}
	return writeCheckoutIdentityAtomicInRoot(stagingRoot, CheckoutIdentityFile, identity, beforeRename)
}

func removalManifestsEqual(a, b *CheckoutRemovalManifest) bool {
	if a == nil || b == nil {
		return a == b
	}
	return maps.Equal(a.Entries, b.Entries)
}

func captureCheckoutRemovalManifest(ctx context.Context, checkoutRoot *os.Root) (*CheckoutRemovalManifest, error) {
	entries := make(map[string]CheckoutRemovalEntry)
	if err := walkCheckoutRemovalEntries(ctx, checkoutRoot, ".", entries); err != nil {
		return nil, err
	}
	return &CheckoutRemovalManifest{Entries: entries}, nil
}

func walkCheckoutRemovalEntries(ctx context.Context, dirRoot *os.Root, relDir string, entries map[string]CheckoutRemovalEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := dirRoot.Open(relDir)
	if err != nil {
		return err
	}
	names, readErr := f.Readdirnames(-1)
	closeErr := f.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		childRel := name
		if relDir != "." {
			childRel = filepath.Join(relDir, name)
		}
		key := filepath.ToSlash(childRel)
		info, statErr := dirRoot.Lstat(childRel)
		if statErr != nil {
			return statErr
		}
		mode := info.Mode()
		switch {
		case mode&os.ModeSymlink != 0:
			target, linkErr := dirRoot.Readlink(childRel)
			if linkErr != nil {
				return linkErr
			}
			entries[key] = CheckoutRemovalEntry{Kind: "symlink", LinkTarget: target}
		case info.IsDir():
			entries[key] = CheckoutRemovalEntry{Kind: "dir"}
			if walkErr := walkCheckoutRemovalEntries(ctx, dirRoot, childRel, entries); walkErr != nil {
				return walkErr
			}
		case mode.IsRegular():
			size, digest, hashErr := hashAndSizeRegularFileInRoot(dirRoot, childRel)
			if hashErr != nil {
				return hashErr
			}
			entries[key] = CheckoutRemovalEntry{Kind: "file", Size: size, SHA256: digest}
		default:
			return fmt.Errorf("unsupported checkout entry mode %s: %s", mode, key)
		}
	}
	return nil
}

func verifyRemovalManifestInRoot(ctx context.Context, checkoutRoot *os.Root, manifest *CheckoutRemovalManifest) bool {
	if manifest == nil || ctx.Err() != nil {
		return false
	}
	return verifyRemovalManifestEntries(ctx, checkoutRoot, ".", manifest.Entries)
}

func verifyRemovalManifestEntries(ctx context.Context, dirRoot *os.Root, relDir string, expected map[string]CheckoutRemovalEntry) bool {
	if ctx.Err() != nil {
		return false
	}
	f, err := dirRoot.Open(relDir)
	if err != nil {
		return false
	}
	names, readErr := f.Readdirnames(-1)
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return false
	}
	for _, name := range names {
		if ctx.Err() != nil {
			return false
		}
		childRel := name
		if relDir != "." {
			childRel = filepath.Join(relDir, name)
		}
		key := filepath.ToSlash(childRel)
		entry, ok := expected[key]
		if !ok {
			return false
		}
		info, statErr := dirRoot.Lstat(childRel)
		if statErr != nil {
			return false
		}
		mode := info.Mode()
		switch {
		case mode&os.ModeSymlink != 0:
			if entry.Kind != "symlink" {
				return false
			}
			target, linkErr := dirRoot.Readlink(childRel)
			if linkErr != nil || target != entry.LinkTarget {
				return false
			}
		case info.IsDir():
			if entry.Kind != "dir" {
				return false
			}
			if !verifyRemovalManifestEntries(ctx, dirRoot, childRel, expected) {
				return false
			}
		case mode.IsRegular():
			if entry.Kind != "file" || info.Size() != entry.Size {
				return false
			}
			size, digest, hashErr := hashAndSizeRegularFileInRoot(dirRoot, childRel)
			if hashErr != nil || size != entry.Size || digest != entry.SHA256 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func stagingWrapperHasOnlyExpectedEntries(stagingRoot *os.Root) bool {
	f, err := stagingRoot.Open(".")
	if err != nil {
		return false
	}
	entries, readErr := f.Readdirnames(-1)
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return false
	}
	for _, entry := range entries {
		switch entry {
		case CheckoutIdentityFile, "checkout":
		case checkoutIdentityTempFile:
			info, statErr := stagingRoot.Lstat(entry)
			if statErr != nil || !info.Mode().IsRegular() {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func removeTempIdentityInRoot(dirRoot *os.Root) error {
	info, err := dirRoot.Lstat(checkoutIdentityTempFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if err := dirRoot.Remove(checkoutIdentityTempFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

type checkoutRetentionRootState struct {
	mu      sync.Mutex
	dir     *os.File
	dirInfo os.FileInfo
}

var checkoutRetentionRoots = struct {
	mu     sync.Mutex
	byRoot map[string]*checkoutRetentionRootState
}{byRoot: make(map[string]*checkoutRetentionRootState)}

func checkoutRetentionStateFor(canonicalRoot string) *checkoutRetentionRootState {
	checkoutRetentionRoots.mu.Lock()
	defer checkoutRetentionRoots.mu.Unlock()
	state, ok := checkoutRetentionRoots.byRoot[canonicalRoot]
	if !ok {
		state = &checkoutRetentionRootState{}
		checkoutRetentionRoots.byRoot[canonicalRoot] = state
	}
	return state
}

func closeCheckoutRetentionDir(state *checkoutRetentionRootState) error {
	if state.dir == nil {
		state.dirInfo = nil
		return nil
	}
	err := state.dir.Close()
	state.dir = nil
	state.dirInfo = nil
	return err
}

func releaseCheckoutRetentionStateIfIdle(canonicalRoot string, state *checkoutRetentionRootState) {
	if state.dir != nil {
		return
	}
	checkoutRetentionRoots.mu.Lock()
	if checkoutRetentionRoots.byRoot[canonicalRoot] == state {
		delete(checkoutRetentionRoots.byRoot, canonicalRoot)
	}
	checkoutRetentionRoots.mu.Unlock()
}

func checkoutLockGitEnv(ceiling string) []string {
	raw := os.Environ()
	env := make([]string, 0, len(raw)+4)
	for _, entry := range raw {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_SUPER_PREFIX":
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_CEILING_DIRECTORIES="+ceiling,
	)
}

func acquireCheckoutCommonDirLock(ctx context.Context, dir string) (string, func(), error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", nil, fmt.Errorf("source git common dir: %w", err)
	}
	cleanDir := filepath.Clean(absDir)
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--git-common-dir")
	cmd.Dir = cleanDir
	cmd.Env = checkoutLockGitEnv(filepath.Dir(cleanDir))
	procgroup.Configure(ctx, cmd)
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", nil, fmt.Errorf("source git common dir: %w", err)
	}
	commonDir := strings.TrimSpace(stdout.String())
	if commonDir == "" {
		return "", nil, errors.New("source git common dir: git common dir is empty")
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(cleanDir, commonDir)
	}
	resolved, err := workpath.CanonicalExistingPath(commonDir)
	if err != nil {
		return "", nil, fmt.Errorf("source git common dir: %w", err)
	}
	release, err := sourcelock.For(resolved).Acquire(ctx)
	if err != nil {
		return "", nil, err
	}
	return resolved, release, nil
}

func SweepProjectCheckouts(
	ctx context.Context,
	request Request,
	scanOwned ProcessScanner,
	acquireCommonDirLock func(context.Context, string) (string, func(), error),
	logger *slog.Logger,
) (RetentionTotals, error) {
	now := request.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if request.ProjectCheckouts == nil || strings.TrimSpace(request.ProjectCheckouts.WorkspaceRoot) == "" {
		return RetentionTotals{At: now}, nil
	}
	canonicalRoot := canonicalCheckoutRetentionPath(request.ProjectCheckouts.WorkspaceRoot)
	totals := RetentionTotals{Workdir: canonicalRoot, At: now}
	err := sweepProjectCheckouts(ctx, *request.ProjectCheckouts, scanOwned, acquireCommonDirLock, &totals.Clones, &totals.Staging, &totals.Scanned)
	if logger != nil && (totals.Clones.Count > 0 || totals.Staging.Count > 0 || err != nil) {
		var errCount int
		if err != nil {
			errCount = 1
			if joined, ok := err.(interface{ Unwrap() []error }); ok {
				errCount = len(joined.Unwrap())
			}
		}
		logger.Info("workspace retention sweep", "workdir", canonicalRoot, "totals", totals, "errors", errCount)
	}
	return totals, err
}

func nextCheckoutRetentionEntries(canonicalRoot string, budget int) ([]os.DirEntry, error) {
	state := checkoutRetentionStateFor(canonicalRoot)
	if !state.mu.TryLock() {
		return nil, nil
	}
	defer func() {
		releaseCheckoutRetentionStateIfIdle(canonicalRoot, state)
		state.mu.Unlock()
	}()

	rootInfo, statErr := os.Stat(canonicalRoot)
	if errors.Is(statErr, os.ErrNotExist) {
		return nil, closeCheckoutRetentionDir(state)
	}
	if statErr != nil {
		return nil, errors.Join(statErr, closeCheckoutRetentionDir(state))
	}

	if state.dir != nil && (state.dirInfo == nil || !os.SameFile(state.dirInfo, rootInfo)) {
		if closeErr := closeCheckoutRetentionDir(state); closeErr != nil {
			return nil, closeErr
		}
	}
	if state.dir == nil {
		dir, openErr := os.Open(canonicalRoot)
		if errors.Is(openErr, os.ErrNotExist) {
			return nil, nil
		}
		if openErr != nil {
			return nil, openErr
		}
		state.dir = dir
		state.dirInfo = rootInfo
	}
	entries, readErr := state.dir.ReadDir(budget)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, errors.Join(readErr, closeCheckoutRetentionDir(state))
	}
	if errors.Is(readErr, io.EOF) || len(entries) < budget {
		if closeErr := closeCheckoutRetentionDir(state); closeErr != nil {
			return nil, closeErr
		}
	}
	return entries, nil
}

func sweepProjectCheckouts(
	ctx context.Context,
	cfg ProjectCheckoutRetention,
	scanWorkspacePaths ProcessScanner,
	acquireCommonDirLock func(context.Context, string) (string, func(), error),
	clones *RemovalTotal,
	staging *RemovalTotal,
	scanned *int,
) (resultErr error) {
	if acquireCommonDirLock == nil {
		acquireCommonDirLock = acquireCheckoutCommonDirLock
	}
	if strings.TrimSpace(cfg.WorkspaceRoot) == "" {
		return nil
	}
	canonicalRoot := canonicalCheckoutRetentionPath(cfg.WorkspaceRoot)
	budget := cfg.Budget
	if budget <= 0 {
		budget = defaultCheckoutRetentionBudget
	}
	entries, err := nextCheckoutRetentionEntries(canonicalRoot, budget)
	if err != nil || len(entries) == 0 {
		return err
	}

	root, err := os.OpenRoot(canonicalRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()

	var activeWorkdirs map[string]struct{}
	if len(cfg.ActiveWorkdirs) > 0 {
		activeWorkdirs = make(map[string]struct{}, len(cfg.ActiveWorkdirs))
		for workdir := range cfg.ActiveWorkdirs {
			if workdir != "" {
				activeWorkdirs[canonicalCheckoutRetentionPath(workdir)] = struct{}{}
			}
		}
	}
	workdirActive := func(canonicalPath string) bool {
		if cfg.IsWorkdirActive != nil && cfg.IsWorkdirActive(canonicalPath) {
			return true
		}
		_, active := activeWorkdirs[canonicalPath]
		return active
	}
	projectActive := func(projectID string) bool {
		if projectID == "" {
			return false
		}
		if cfg.IsProjectActive != nil && cfg.IsProjectActive(projectID) {
			return true
		}
		_, active := cfg.ActiveProjectIDs[projectID]
		return active
	}

	maxBytes := cfg.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultCheckoutRetentionMaxBytes
	}
	startBytes := int64(0)
	if clones != nil {
		startBytes += clones.Bytes
	}
	if staging != nil {
		startBytes += staging.Bytes
	}

	var failures []error
	for _, entry := range entries {
		if ctx.Err() != nil {
			failures = append(failures, ctx.Err())
			break
		}
		currentBytes := int64(0)
		if clones != nil {
			currentBytes += clones.Bytes
		}
		if staging != nil {
			currentBytes += staging.Bytes
		}
		if currentBytes-startBytes >= maxBytes {
			break
		}
		if scanned != nil {
			*scanned++
		}
		name := entry.Name()

		info, entryStatErr := root.Lstat(name)
		if errors.Is(entryStatErr, fs.ErrNotExist) {
			continue
		}
		if entryStatErr != nil {
			failures = append(failures, entryStatErr)
			continue
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		fullPath := filepath.Join(canonicalRoot, name)
		if strings.HasPrefix(name, CheckoutStagingPrefix) {
			targetTotal := staging
			if strings.HasPrefix(name, checkoutRetirePrefix) {
				targetTotal = clones
			}
			if err := reconcileInterruptedStaging(ctx, root, canonicalRoot, name, fullPath, workdirActive, projectActive, scanWorkspacePaths, acquireCommonDirLock, targetTotal); err != nil {
				failures = append(failures, err)
			}
			continue
		}
		if strings.HasPrefix(name, ".") {
			continue
		}
		if err := retireDetachedClone(ctx, root, canonicalRoot, name, fullPath, workdirActive, projectActive, scanWorkspacePaths, acquireCommonDirLock, clones); err != nil {
			failures = append(failures, err)
		}
	}

	return errors.Join(failures...)
}

func reconcileInterruptedStaging(
	ctx context.Context,
	root *os.Root,
	canonicalRoot string,
	name string,
	fullPath string,
	workdirActive func(string) bool,
	projectActive func(string) bool,
	scanWorkspacePaths ProcessScanner,
	acquireCommonDirLock func(context.Context, string) (string, func(), error),
	total *RemovalTotal,
) (resultErr error) {
	if isActiveCheckoutPath(fullPath) || workdirActive(fullPath) {
		return nil
	}
	checkoutSubdir := filepath.Join(fullPath, "checkout")
	if isActiveCheckoutPath(checkoutSubdir) || workdirActive(checkoutSubdir) {
		return nil
	}
	beforeDirInfo, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || !beforeDirInfo.IsDir() || beforeDirInfo.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	stagingRoot, err := root.OpenRoot(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return nil
	}
	defer func() {
		if stagingRoot != nil {
			resultErr = errors.Join(resultErr, stagingRoot.Close())
		}
	}()
	stagingRootInfo, err := stagingRoot.Stat(".")
	if err != nil || !os.SameFile(beforeDirInfo, stagingRootInfo) {
		return nil
	}
	stagingIdentity, ok := readVerifiedStagingIdentityInRoot(stagingRoot, fullPath)
	if !ok {
		return nil
	}
	if !stagingWrapperHasOnlyExpectedEntries(stagingRoot) {
		return nil
	}

	isRetire := strings.HasPrefix(name, checkoutRetirePrefix)
	resumedCommittedRemoval := stagingIdentity.RemovalCommitted && stagingIdentity.PayloadIdentity != "" && stagingIdentity.RemovalManifest != nil
	recordedWorkdir := canonicalCheckoutRetentionPath(stagingIdentity.Workdir)
	retirementTargetActive := func() bool {
		if !isRetire {
			return false
		}
		return isActiveCheckoutPath(recordedWorkdir) || workdirActive(recordedWorkdir) || projectActive(stagingIdentity.ProjectID)
	}
	if retirementTargetActive() {
		return nil
	}
	var checkoutRoot *os.Root
	var beforeCheckoutInfo os.FileInfo
	var beforeCheckoutGitInfo os.FileInfo
	var movedIdentity CheckoutIdentity
	var checkoutHasGit bool
	defer func() {
		if checkoutRoot != nil {
			resultErr = errors.Join(resultErr, checkoutRoot.Close())
		}
	}()
	checkoutInfo, statErr := stagingRoot.Lstat("checkout")
	if statErr == nil {
		if !checkoutInfo.IsDir() || checkoutInfo.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		openedCheckoutRoot, openErr := stagingRoot.OpenRoot("checkout")
		if openErr != nil {
			return nil
		}
		checkoutRoot = openedCheckoutRoot
		openedInfo, openedStatErr := checkoutRoot.Stat(".")
		if openedStatErr != nil || !os.SameFile(checkoutInfo, openedInfo) {
			return nil
		}
		if stagingIdentity.PayloadIdentity != "" && CheckoutRootIdentity(checkoutRoot, ".") != stagingIdentity.PayloadIdentity {
			return nil
		}
		beforeCheckoutInfo = checkoutInfo
		if resumedCommittedRemoval {
			gitInfo, gitStatErr := checkoutRoot.Lstat(".git")
			if gitStatErr == nil {
				if !gitInfo.IsDir() || gitInfo.Mode()&os.ModeSymlink != 0 {
					return nil
				}
				beforeCheckoutGitInfo = gitInfo
				checkoutHasGit = true
			} else if !errors.Is(gitStatErr, fs.ErrNotExist) {
				return nil
			}
		} else if isRetire {
			gitInfo, gitStatErr := checkoutRoot.Lstat(".git")
			if gitStatErr != nil || !gitInfo.IsDir() || gitInfo.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			var valid bool
			movedIdentity, valid = readVerifiedCheckoutIdentityInRoot(checkoutRoot, canonicalCheckoutRetentionPath(stagingIdentity.Workdir))
			if !valid || movedIdentity.ProjectID != stagingIdentity.ProjectID || movedIdentity.Repository != stagingIdentity.Repository {
				return nil
			}
			beforeCheckoutGitInfo = gitInfo
			checkoutHasGit = true
		} else {
			gitInfo, gitStatErr := checkoutRoot.Lstat(".git")
			if gitStatErr == nil {
				if !gitInfo.IsDir() || gitInfo.Mode()&os.ModeSymlink != 0 {
					return nil
				}
				markerRel := filepath.Join(".git", CheckoutIdentityFile)
				_, markerErr := checkoutRoot.Lstat(markerRel)
				if stagingIdentity.PayloadIdentity == "" || markerErr == nil {
					id, valid := readVerifiedCheckoutIdentityInRoot(checkoutRoot, canonicalCheckoutRetentionPath(stagingIdentity.Workdir))
					if !valid || id.ProjectID != stagingIdentity.ProjectID || id.Repository != stagingIdentity.Repository {
						return nil
					}
					if stagingIdentity.PayloadIdentity != "" && id.PayloadIdentity != stagingIdentity.PayloadIdentity {
						return nil
					}
					movedIdentity = id
				} else if !errors.Is(markerErr, fs.ErrNotExist) {
					return nil
				}
				beforeCheckoutGitInfo = gitInfo
				checkoutHasGit = true
			} else if errors.Is(gitStatErr, fs.ErrNotExist) {
				if !dirRootHasOnlyExpectedEntries(checkoutRoot) {
					return nil
				}
			} else {
				return nil
			}
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return nil
	}

	allowUnrecordedStaging := !resumedCommittedRemoval && !isRetire && movedIdentity.Schema == 0
	var observedOriginTags map[string]string
	var observedOriginRemoteRefs map[string]string
	var observedSubmoduleRemoteRefs map[string]map[string]string
	if checkoutRoot != nil && checkoutHasGit && !resumedCommittedRemoval {
		checkoutGitDir := filepath.Join(checkoutSubdir, ".git")
		expectedRepo := stagingIdentity.Repository
		if isRetire {
			expectedRepo = movedIdentity.Repository
		}
		if checkoutRepositoryMatches(ctx, canonicalRoot, checkoutSubdir, expectedRepo) {
			if allowUnrecordedStaging {
				if localTags, tagErr := readCheckoutProvisionedTags(ctx, canonicalRoot, checkoutGitDir); tagErr == nil && len(localTags) > 0 {
					if originTags, originErr := readOriginRemoteTags(ctx, canonicalRoot, checkoutGitDir); originErr == nil {
						observedOriginTags = originTags
					}
				}
			}
			if hasUnverifiedOriginRemoteRefs(ctx, canonicalRoot, checkoutGitDir, movedIdentity.ProvisionedRemoteRefs) {
				if originRefs, originErr := readOriginRemoteHeads(ctx, canonicalRoot, checkoutGitDir); originErr == nil {
					observedOriginRemoteRefs = originRefs
				}
			}
		}
		observedSubmoduleRemoteRefs = collectSubmoduleOriginRemoteRefs(ctx, canonicalRoot, checkoutGitDir)
	}

	var (
		emptyUninitializedGit bool
		releaseCommonDirLock  func()
		commonDirLockReleased bool
	)
	unlockCommonDir := func() {
		if releaseCommonDirLock != nil && !commonDirLockReleased {
			commonDirLockReleased = true
			releaseCommonDirLock()
		}
	}
	defer unlockCommonDir()
	if checkoutRoot != nil && checkoutHasGit {
		expectedGitDir := canonicalCheckoutRetentionPath(filepath.Join(checkoutSubdir, ".git"))
		commonDir, release, lockErr := acquireCommonDirLock(ctx, checkoutSubdir)
		if lockErr != nil {
			if resumedCommittedRemoval {
				releaseLock, acquireErr := sourcelock.For(expectedGitDir).Acquire(ctx)
				if acquireErr != nil {
					return nil
				}
				releaseCommonDirLock = releaseLock
			} else {
				if isRetire || stagingIdentity.PayloadIdentity == "" || movedIdentity.Schema != 0 {
					return nil
				}
				if !checkoutHasOnlyEmptyGitDir(checkoutRoot, beforeCheckoutGitInfo) {
					return nil
				}
				releaseLock, acquireErr := sourcelock.For(expectedGitDir).Acquire(ctx)
				if acquireErr != nil {
					return nil
				}
				releaseCommonDirLock = releaseLock
				emptyUninitializedGit = true
			}
		} else {
			releaseCommonDirLock = release
			if commonDir != expectedGitDir {
				return nil
			}
		}
	}

	pids, err := scanWorkspacePaths(ctx, fullPath)
	if err != nil {
		return fmt.Errorf("scan processes for interrupted staging %s: %w", name, err)
	}
	if len(pids) > 0 {
		return nil
	}

	verifyStagingHandles := func() bool {
		afterDirInfo, statErr := root.Lstat(name)
		if statErr != nil || !afterDirInfo.IsDir() || afterDirInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(beforeDirInfo, afterDirInfo) {
			return false
		}
		if isActiveCheckoutPath(fullPath) || workdirActive(fullPath) || isActiveCheckoutPath(checkoutSubdir) || workdirActive(checkoutSubdir) || retirementTargetActive() {
			return false
		}
		afterStagingIdentity, ok := readVerifiedStagingIdentityInRoot(stagingRoot, fullPath)
		if !ok {
			return false
		}
		if resumedCommittedRemoval && (!afterStagingIdentity.RemovalCommitted ||
			afterStagingIdentity.PayloadIdentity != stagingIdentity.PayloadIdentity ||
			!removalManifestsEqual(afterStagingIdentity.RemovalManifest, stagingIdentity.RemovalManifest)) {
			return false
		}
		if !stagingWrapperHasOnlyExpectedEntries(stagingRoot) {
			return false
		}
		if checkoutRoot != nil {
			afterCheckoutInfo, checkoutStatErr := stagingRoot.Lstat("checkout")
			if checkoutStatErr != nil || !afterCheckoutInfo.IsDir() || afterCheckoutInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(beforeCheckoutInfo, afterCheckoutInfo) {
				return false
			}
			if stagingIdentity.PayloadIdentity != "" && CheckoutRootIdentity(checkoutRoot, ".") != stagingIdentity.PayloadIdentity {
				return false
			}
			if resumedCommittedRemoval {
				if checkoutHasGit {
					afterCheckoutGitInfo, gitStatErr := checkoutRoot.Lstat(".git")
					if gitStatErr != nil || !afterCheckoutGitInfo.IsDir() || afterCheckoutGitInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(beforeCheckoutGitInfo, afterCheckoutGitInfo) {
						return false
					}
				} else if _, gitStatErr := checkoutRoot.Lstat(".git"); !errors.Is(gitStatErr, fs.ErrNotExist) {
					return false
				}
			} else if checkoutHasGit {
				afterCheckoutGitInfo, gitStatErr := checkoutRoot.Lstat(".git")
				if gitStatErr != nil || !afterCheckoutGitInfo.IsDir() || afterCheckoutGitInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(beforeCheckoutGitInfo, afterCheckoutGitInfo) {
					return false
				}
				if emptyUninitializedGit {
					if !checkoutHasOnlyEmptyGitDir(checkoutRoot, beforeCheckoutGitInfo) {
						return false
					}
				} else if isRetire || movedIdentity.Schema != 0 {
					lockedMovedIdentity, valid := readVerifiedCheckoutIdentityInRoot(checkoutRoot, canonicalCheckoutRetentionPath(stagingIdentity.Workdir))
					if !valid || !checkoutIdentitiesMatch(lockedMovedIdentity, movedIdentity) {
						return false
					}
				} else {
					if _, markerErr := checkoutRoot.Lstat(filepath.Join(".git", CheckoutIdentityFile)); !errors.Is(markerErr, fs.ErrNotExist) {
						return false
					}
				}
			} else if !dirRootHasOnlyExpectedEntries(checkoutRoot) {
				return false
			}
		} else {
			if _, checkoutStatErr := stagingRoot.Lstat("checkout"); !errors.Is(checkoutStatErr, fs.ErrNotExist) {
				return false
			}
		}
		return true
	}

	if !verifyStagingHandles() {
		return nil
	}
	var removalManifest *CheckoutRemovalManifest
	if checkoutRoot != nil {
		if resumedCommittedRemoval {
			if !verifyRemovalManifestInRoot(ctx, checkoutRoot, stagingIdentity.RemovalManifest) {
				return nil
			}
			if !verifyStagingHandles() {
				return nil
			}
			removalManifest = stagingIdentity.RemovalManifest
		} else {
			manifest, manifestErr := captureCheckoutRemovalManifest(ctx, checkoutRoot)
			if manifestErr != nil {
				return fmt.Errorf("capture interrupted staging manifest %s: %w", name, manifestErr)
			}
			if checkoutHasGit && !emptyUninitializedGit {
				expectedRepo := stagingIdentity.Repository
				if isRetire {
					expectedRepo = movedIdentity.Repository
				}
				provisioned := movedIdentity.provisionedMetadata()
				if provisioned.tags == nil && observedOriginTags != nil {
					provisioned.tags = observedOriginTags
				}
				if observedOriginRemoteRefs != nil {
					provisioned.remoteRefs = mergeVerifiedRemoteRefs(provisioned.remoteRefs, observedOriginRemoteRefs)
				}
				if observedSubmoduleRemoteRefs != nil {
					provisioned.submoduleRemoteRefs = observedSubmoduleRemoteRefs
				}
				if !stagingPayloadSafeToRemove(ctx, canonicalRoot, checkoutSubdir, checkoutRoot, expectedRepo, provisioned, isRetire, allowUnrecordedStaging, scanWorkspacePaths) {
					return nil
				}
			}
			if !verifyStagingHandles() {
				return nil
			}
			removalManifest = manifest
		}
	}
	if checkoutRoot != nil && hasWorktreeEntriesInRoot(checkoutRoot, filepath.Join(".git", "worktrees")) {
		return nil
	}
	if hasWorktreeEntriesInRoot(stagingRoot, filepath.Join(".git", "worktrees")) {
		return nil
	}
	if checkoutRoot != nil && !resumedCommittedRemoval {
		afterManifest, manifestErr := captureCheckoutRemovalManifest(ctx, checkoutRoot)
		if errors.Is(manifestErr, fs.ErrNotExist) {
			return nil
		}
		if manifestErr != nil {
			return fmt.Errorf("re-verify interrupted staging manifest %s: %w", name, manifestErr)
		}
		if !removalManifestsEqual(removalManifest, afterManifest) {
			return nil
		}
	}

	size, err := retentionBytesWritable(stagingRoot, ".")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("measure interrupted staging %s: %w", name, err)
	}
	if checkoutRoot != nil && !resumedCommittedRemoval {
		payloadID := stagingIdentity.PayloadIdentity
		if payloadID == "" {
			payloadID = CheckoutRootIdentity(checkoutRoot, ".")
		}
		if payloadID == "" {
			return nil
		}
		if err := commitStagingRemoval(ctx, stagingRoot, stagingIdentity, payloadID, removalManifest); err != nil {
			return fmt.Errorf("commit interrupted staging removal %s: %w", name, err)
		}
	}
	unlockCommonDir()
	if hook, ok := ctx.Value(retireDuringRemovalHookKey{}).(func(string) error); ok && hook != nil {
		if err := hook(fullPath); err != nil {
			return err
		}
	}
	if checkoutRoot != nil {
		removedAll, err := removeVerifiedManifestContents(ctx, checkoutRoot, removalManifest)
		if err != nil {
			return fmt.Errorf("remove interrupted staging payload %s: %w", name, err)
		}
		if !removedAll {
			return nil
		}
		closeErr := checkoutRoot.Close()
		checkoutRoot = nil
		if closeErr != nil {
			return fmt.Errorf("close interrupted staging payload %s: %w", name, closeErr)
		}
		afterCheckoutInfo, statErr := stagingRoot.Lstat("checkout")
		if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
			return fmt.Errorf("inspect interrupted staging payload %s: %w", name, statErr)
		}
		if statErr == nil && !os.SameFile(beforeCheckoutInfo, afterCheckoutInfo) {
			return nil
		}
		if statErr == nil {
			if err := stagingRoot.Remove("checkout"); err != nil && !errors.Is(err, fs.ErrNotExist) {
				if dirIsNonEmpty(stagingRoot, "checkout") {
					return nil
				}
				return fmt.Errorf("remove interrupted staging payload %s: %w", name, err)
			}
		}
	}
	if err := removeTempIdentityInRoot(stagingRoot); err != nil {
		return fmt.Errorf("remove interrupted staging temp identity %s: %w", name, err)
	}
	if err := stagingRoot.Remove(CheckoutIdentityFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove interrupted staging identity %s: %w", name, err)
	}
	closeErr := stagingRoot.Close()
	stagingRoot = nil
	if closeErr != nil {
		return fmt.Errorf("close interrupted staging %s: %w", name, closeErr)
	}
	finalDirInfo, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || !os.SameFile(beforeDirInfo, finalDirInfo) {
		return nil
	}
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove interrupted staging %s: %w", name, err)
	}
	total.Count++
	total.Bytes += size
	return nil
}

func retireDetachedClone(
	ctx context.Context,
	root *os.Root,
	canonicalRoot string,
	name string,
	fullPath string,
	workdirActive func(string) bool,
	projectActive func(string) bool,
	scanWorkspacePaths ProcessScanner,
	acquireCommonDirLock func(context.Context, string) (string, func(), error),
	total *RemovalTotal,
) (resultErr error) {
	if isActiveCheckoutPath(fullPath) || workdirActive(fullPath) {
		return nil
	}
	beforeDirInfo, err := root.Lstat(name)
	if err != nil || !beforeDirInfo.IsDir() || beforeDirInfo.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	beforeGitInfo, err := root.Lstat(filepath.Join(name, ".git"))
	if err != nil || !beforeGitInfo.IsDir() || beforeGitInfo.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	identity, ok := readVerifiedCheckoutIdentity(root, name, fullPath)
	if !ok {
		return nil
	}
	if projectActive(identity.ProjectID) {
		return nil
	}

	var observedOriginRemoteRefs map[string]string
	preLockGitDir := filepath.Join(fullPath, ".git")
	if checkoutRepositoryMatches(ctx, canonicalRoot, fullPath, identity.Repository) &&
		hasUnverifiedOriginRemoteRefs(ctx, canonicalRoot, preLockGitDir, identity.ProvisionedRemoteRefs) {
		if originRefs, originErr := readOriginRemoteHeads(ctx, canonicalRoot, preLockGitDir); originErr == nil {
			observedOriginRemoteRefs = originRefs
		}
	}
	observedSubmoduleRemoteRefs := collectSubmoduleOriginRemoteRefs(ctx, canonicalRoot, preLockGitDir)

	commonDir, release, err := acquireCommonDirLock(ctx, fullPath)
	if err != nil {
		return nil
	}
	lockReleased := false
	releaseLock := func() {
		if !lockReleased {
			lockReleased = true
			release()
		}
	}
	defer releaseLock()

	afterDirInfo, err := root.Lstat(name)
	if err != nil || !afterDirInfo.IsDir() || afterDirInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(beforeDirInfo, afterDirInfo) {
		return nil
	}
	afterGitInfo, err := root.Lstat(filepath.Join(name, ".git"))
	if err != nil || !afterGitInfo.IsDir() || afterGitInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(beforeGitInfo, afterGitInfo) {
		return nil
	}
	lockedIdentity, ok := readVerifiedCheckoutIdentity(root, name, fullPath)
	if !ok {
		return nil
	}
	if !checkoutIdentitiesMatch(lockedIdentity, identity) {
		return nil
	}
	if projectActive(lockedIdentity.ProjectID) {
		return nil
	}

	expectedGitDir := canonicalCheckoutRetentionPath(filepath.Join(fullPath, ".git"))
	if commonDir != expectedGitDir {
		return nil
	}
	if isActiveCheckoutPath(fullPath) || workdirActive(fullPath) {
		return nil
	}
	if !checkoutRepositoryMatches(ctx, canonicalRoot, fullPath, lockedIdentity.Repository) {
		return nil
	}
	provisioned := lockedIdentity.provisionedMetadata()
	if observedOriginRemoteRefs != nil {
		provisioned.remoteRefs = mergeVerifiedRemoteRefs(provisioned.remoteRefs, observedOriginRemoteRefs)
	}
	if observedSubmoduleRemoteRefs != nil {
		provisioned.submoduleRemoteRefs = observedSubmoduleRemoteRefs
	}
	if !checkoutSafeToRetire(ctx, canonicalRoot, fullPath, provisioned, false, scanWorkspacePaths) {
		return nil
	}

	retireName, err := newCheckoutRetireName()
	if err != nil {
		return fmt.Errorf("allocate retire staging name for %s: %w", name, err)
	}
	retirePath := filepath.Join(canonicalRoot, retireName)
	retireCheckoutRel := filepath.Join(retireName, "checkout")
	retireCheckoutPath := filepath.Join(retirePath, "checkout")
	releaseRetire := TrackActiveCheckoutPath(retirePath, retireCheckoutPath)
	defer releaseRetire()

	if err := root.Mkdir(retireName, 0o700); err != nil {
		return fmt.Errorf("create retire staging directory for %s: %w", name, err)
	}
	if err := WriteCheckoutStagingIdentityForPayload(retirePath, fullPath, lockedIdentity.ProjectID, lockedIdentity.Repository, lockedIdentity.PayloadIdentity); err != nil {
		cleanupErr := removeRetireWrapperIfEmpty(root, retireName)
		return errors.Join(fmt.Errorf("record retire staging identity for %s: %w", name, err), cleanupErr)
	}
	if isActiveCheckoutPath(fullPath) || workdirActive(fullPath) || projectActive(lockedIdentity.ProjectID) {
		return removeRetireWrapperIfEmpty(root, retireName)
	}
	if err := root.Rename(name, retireCheckoutRel); err != nil {
		cleanupErr := removeRetireWrapperIfEmpty(root, retireName)
		if errors.Is(err, fs.ErrNotExist) {
			return cleanupErr
		}
		return errors.Join(fmt.Errorf("stage retired checkout %s: %w", name, err), cleanupErr)
	}
	if hook, ok := ctx.Value(retireAfterRenameHookKey{}).(func(string) error); ok && hook != nil {
		if err := hook(retirePath); err != nil {
			return err
		}
	}
	if isActiveCheckoutPath(fullPath) || workdirActive(fullPath) || projectActive(lockedIdentity.ProjectID) ||
		!verifyMovedCheckoutIdentity(root, retireCheckoutRel, fullPath, afterDirInfo, afterGitInfo, lockedIdentity) {
		return restoreMovedCheckout(root, name, retireName, retireCheckoutRel)
	}
	retireRoot, err := root.OpenRoot(retireName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open retired checkout staging %s: %w", name, err)
	}
	defer func() {
		if retireRoot != nil {
			resultErr = errors.Join(resultErr, retireRoot.Close())
		}
	}()
	var retireCheckoutRoot *os.Root
	closeAndRestore := func() error {
		var closeErr error
		if retireCheckoutRoot != nil {
			closeErr = errors.Join(closeErr, retireCheckoutRoot.Close())
			retireCheckoutRoot = nil
		}
		if retireRoot != nil {
			closeErr = errors.Join(closeErr, retireRoot.Close())
			retireRoot = nil
		}
		return errors.Join(closeErr, restoreMovedCheckout(root, name, retireName, retireCheckoutRel))
	}
	retireStagingIdentity, ok := readVerifiedStagingIdentityInRoot(retireRoot, retirePath)
	if !ok || retireStagingIdentity.PayloadIdentity != lockedIdentity.PayloadIdentity {
		return closeAndRestore()
	}
	retireCheckoutRoot, err = retireRoot.OpenRoot("checkout")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open retired checkout payload %s: %w", name, err)
	}
	defer func() {
		if retireCheckoutRoot != nil {
			resultErr = errors.Join(resultErr, retireCheckoutRoot.Close())
		}
	}()
	openedRetireCheckoutInfo, err := retireCheckoutRoot.Stat(".")
	if err != nil || !os.SameFile(afterDirInfo, openedRetireCheckoutInfo) || CheckoutRootIdentity(retireCheckoutRoot, ".") != lockedIdentity.PayloadIdentity {
		return closeAndRestore()
	}
	manifest, err := captureCheckoutRemovalManifest(ctx, retireCheckoutRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return closeAndRestore()
		}
		return errors.Join(fmt.Errorf("capture retired checkout manifest %s: %w", name, err), closeAndRestore())
	}
	if !checkoutRepositoryMatches(ctx, canonicalRoot, retireCheckoutPath, lockedIdentity.Repository) ||
		!checkoutSafeToRetire(ctx, canonicalRoot, retireCheckoutPath, provisioned, false, scanWorkspacePaths) ||
		!verifyMovedCheckoutIdentity(root, retireCheckoutRel, fullPath, afterDirInfo, afterGitInfo, lockedIdentity) {
		return closeAndRestore()
	}
	afterManifest, err := captureCheckoutRemovalManifest(ctx, retireCheckoutRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return closeAndRestore()
		}
		return errors.Join(fmt.Errorf("re-verify retired checkout manifest %s: %w", name, err), closeAndRestore())
	}
	if !removalManifestsEqual(manifest, afterManifest) {
		return closeAndRestore()
	}
	size, err := retentionBytesWritable(retireCheckoutRoot, ".")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("measure retired checkout %s: %w", name, err)
	}
	if markerInfo, statErr := retireRoot.Lstat(CheckoutIdentityFile); statErr == nil && markerInfo.Mode().IsRegular() {
		size += markerInfo.Size()
	} else if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return fmt.Errorf("measure retired checkout identity %s: %w", name, statErr)
	}
	if err := commitStagingRemoval(ctx, retireRoot, retireStagingIdentity, lockedIdentity.PayloadIdentity, manifest); err != nil {
		return fmt.Errorf("commit retired checkout %s: %w", name, err)
	}
	releaseLock()
	if hook, ok := ctx.Value(retireDuringRemovalHookKey{}).(func(string) error); ok && hook != nil {
		if err := hook(retirePath); err != nil {
			return err
		}
	}
	removedAll, err := removeVerifiedManifestContents(ctx, retireCheckoutRoot, manifest)
	if err != nil {
		return fmt.Errorf("remove retired checkout payload %s: %w", name, err)
	}
	if !removedAll {
		return nil
	}
	if err := retireCheckoutRoot.Close(); err != nil {
		retireCheckoutRoot = nil
		return fmt.Errorf("close retired checkout payload %s: %w", name, err)
	}
	retireCheckoutRoot = nil
	afterRemovedInfo, statErr := retireRoot.Lstat("checkout")
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return fmt.Errorf("inspect retired checkout payload %s: %w", name, statErr)
	}
	if statErr == nil && !os.SameFile(afterDirInfo, afterRemovedInfo) {
		return nil
	}
	if statErr == nil {
		if err := retireRoot.Remove("checkout"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			if dirIsNonEmpty(retireRoot, "checkout") {
				return nil
			}
			return fmt.Errorf("remove retired checkout payload %s: %w", name, err)
		}
	}
	if err := retireRoot.Close(); err != nil {
		retireRoot = nil
		return fmt.Errorf("close retired checkout staging %s: %w", name, err)
	}
	retireRoot = nil
	if err := removeRetireWrapperIfEmpty(root, retireName); err != nil {
		return fmt.Errorf("remove retired checkout %s: %w", name, err)
	}
	total.Count++
	total.Bytes += size
	return nil
}

func verifyMovedCheckoutIdentity(
	root *os.Root,
	movedRel string,
	expectedWorkdir string,
	expectedDirInfo os.FileInfo,
	expectedGitInfo os.FileInfo,
	expectedIdentity CheckoutIdentity,
) bool {
	movedDirInfo, err := root.Lstat(movedRel)
	if err != nil || !movedDirInfo.IsDir() || movedDirInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(expectedDirInfo, movedDirInfo) {
		return false
	}
	movedGitInfo, err := root.Lstat(filepath.Join(movedRel, ".git"))
	if err != nil || !movedGitInfo.IsDir() || movedGitInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(expectedGitInfo, movedGitInfo) {
		return false
	}
	movedIdentity, ok := readVerifiedCheckoutIdentity(root, movedRel, expectedWorkdir)
	if !ok {
		return false
	}
	return checkoutIdentitiesMatch(movedIdentity, expectedIdentity)
}

func readVerifiedStagingIdentityInRoot(dirRoot *os.Root, canonicalPath string) (CheckoutIdentity, bool) {
	markerInfo, err := dirRoot.Lstat(CheckoutIdentityFile)
	if err != nil || !markerInfo.Mode().IsRegular() {
		return CheckoutIdentity{}, false
	}
	raw, err := dirRoot.ReadFile(CheckoutIdentityFile)
	if err != nil {
		return CheckoutIdentity{}, false
	}
	var identity CheckoutIdentity
	if err := json.Unmarshal(raw, &identity); err != nil {
		return CheckoutIdentity{}, false
	}
	if identity.Schema != checkoutIdentitySchema || identity.StagingDir == "" || identity.Workdir == "" {
		return CheckoutIdentity{}, false
	}
	if canonicalCheckoutRetentionPath(identity.StagingDir) != canonicalPath {
		return CheckoutIdentity{}, false
	}
	return identity, true
}

func readVerifiedCheckoutIdentityInRoot(checkoutRoot *os.Root, canonicalPath string) (CheckoutIdentity, bool) {
	actualPayloadID := CheckoutRootIdentity(checkoutRoot, ".")
	if actualPayloadID == "" {
		return CheckoutIdentity{}, false
	}
	gitInfo, err := checkoutRoot.Lstat(".git")
	if err != nil || !gitInfo.IsDir() || gitInfo.Mode()&os.ModeSymlink != 0 {
		return CheckoutIdentity{}, false
	}
	markerRel := filepath.Join(".git", CheckoutIdentityFile)
	markerInfo, err := checkoutRoot.Lstat(markerRel)
	if err != nil || !markerInfo.Mode().IsRegular() {
		return CheckoutIdentity{}, false
	}
	raw, err := checkoutRoot.ReadFile(markerRel)
	if err != nil {
		return CheckoutIdentity{}, false
	}
	var identity CheckoutIdentity
	if err := json.Unmarshal(raw, &identity); err != nil {
		return CheckoutIdentity{}, false
	}
	if identity.Schema != checkoutIdentitySchema || identity.Workdir == "" || identity.PayloadIdentity == "" {
		return CheckoutIdentity{}, false
	}
	if identity.PayloadIdentity != actualPayloadID {
		return CheckoutIdentity{}, false
	}
	if canonicalCheckoutRetentionPath(identity.Workdir) != canonicalPath {
		return CheckoutIdentity{}, false
	}
	return identity, true
}

func readVerifiedCheckoutIdentity(root *os.Root, name, canonicalPath string) (CheckoutIdentity, bool) {
	actualPayloadID := CheckoutRootIdentity(root, name)
	if actualPayloadID == "" {
		return CheckoutIdentity{}, false
	}
	gitRel := filepath.Join(name, ".git")
	gitInfo, err := root.Lstat(gitRel)
	if err != nil || !gitInfo.IsDir() || gitInfo.Mode()&os.ModeSymlink != 0 {
		return CheckoutIdentity{}, false
	}
	markerRel := filepath.Join(gitRel, CheckoutIdentityFile)
	markerInfo, err := root.Lstat(markerRel)
	if err != nil || !markerInfo.Mode().IsRegular() {
		return CheckoutIdentity{}, false
	}
	raw, err := root.ReadFile(markerRel)
	if err != nil {
		return CheckoutIdentity{}, false
	}
	var identity CheckoutIdentity
	if err := json.Unmarshal(raw, &identity); err != nil {
		return CheckoutIdentity{}, false
	}
	if identity.Schema != checkoutIdentitySchema || identity.Workdir == "" || identity.PayloadIdentity == "" {
		return CheckoutIdentity{}, false
	}
	if identity.PayloadIdentity != actualPayloadID {
		return CheckoutIdentity{}, false
	}
	if canonicalCheckoutRetentionPath(identity.Workdir) != canonicalPath {
		return CheckoutIdentity{}, false
	}
	return identity, true
}

func checkoutRepositoryMatches(ctx context.Context, ceiling, fullPath, expectedRepo string) bool {
	if expectedRepo == "" {
		return true
	}
	out, err := runCheckoutRetentionGit(ctx, ceiling, fullPath, "config", "--get", "remote.origin.url")
	if err != nil {
		return false
	}
	linked, _ := checkoutGitHubRepositoryFromRemoteURL(strings.TrimSpace(out))
	return linked != "" && strings.EqualFold(linked, expectedRepo)
}

func checkoutGitHubRepositoryFromRemoteURL(remote string) (string, bool) {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return "", false
	}
	clean := func(path string) (string, bool) {
		path = strings.TrimSpace(strings.TrimSuffix(path, ".git"))
		parts := strings.Split(path, "/")
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return "", false
		}
		return strings.TrimSpace(parts[0]) + "/" + strings.TrimSpace(parts[1]), true
	}
	if after, ok := strings.CutPrefix(remote, "git@github.com:"); ok {
		return clean(after)
	}
	if parsed, err := url.Parse(remote); err == nil && strings.EqualFold(parsed.Hostname(), "github.com") {
		return clean(strings.TrimPrefix(parsed.Path, "/"))
	}
	return "", false
}

func checkoutSafeToRetire(ctx context.Context, ceiling, fullPath string, provisioned checkoutProvisionedMetadata, allowUnrecordedStaging bool, scanWorkspacePaths ProcessScanner) bool {
	gitDir := filepath.Join(fullPath, ".git")
	if !hasOnlyMainWorktree(ctx, ceiling, fullPath) {
		return false
	}
	if hasDependentWorkspaces(filepath.Join(fullPath, ".detent", "workspaces")) {
		return false
	}
	if hasCheckoutLandingRecords(gitDir) {
		return false
	}
	if !workingTreeSafeToRetire(ctx, ceiling, fullPath) {
		return false
	}
	if !gitDirRefsSafeToRetire(ctx, ceiling, gitDir, provisioned, allowUnrecordedStaging) {
		return false
	}
	if !submodulesSafeToRetire(ctx, ceiling, fullPath, gitDir, provisioned.submoduleRemoteRefs) {
		return false
	}
	pids, err := scanWorkspacePaths(ctx, fullPath)
	if err != nil || len(pids) > 0 {
		return false
	}
	return true
}

func gitDirRefsSafeToRetire(ctx context.Context, ceiling, gitDir string, provisioned checkoutProvisionedMetadata, allowUnrecordedStaging bool) bool {
	if hasWorktreeEntries(filepath.Join(gitDir, "worktrees")) {
		return false
	}
	if hasInProgressGitState(gitDir) {
		return false
	}
	if !gitDirMetadataSafeToRetire(ctx, ceiling, gitDir, provisioned, allowUnrecordedStaging) {
		return false
	}
	if _, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "rev-parse", "--verify", "--quiet", "refs/stash"); err == nil {
		return false
	}
	allowedLocalBranch := ""
	if originHead, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil {
		originHead = strings.TrimSpace(originHead)
		if branch, ok := strings.CutPrefix(originHead, "refs/remotes/origin/"); ok && branch != "" {
			allowedLocalBranch = "refs/heads/" + branch
		}
	}
	refs, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "for-each-ref", "--format=%(objecttype)%09%(objectname)%09%(refname)")
	if err != nil {
		return false
	}
	hasRemote := false
	var observedTags map[string]string
	var observedRemoteRefs map[string]string
	for _, line := range strings.Split(refs, "\n") {
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			return false
		}
		objectType, objectName, refName := fields[0], fields[1], fields[2]
		if objectType == "" || objectName == "" || refName == "" {
			return false
		}
		if refName == "refs/stash" || strings.HasPrefix(refName, "refs/heads/detent/") {
			return false
		}
		if strings.HasPrefix(refName, "refs/tags/") {
			if observedTags == nil {
				observedTags = make(map[string]string)
			}
			observedTags[refName] = objectName
			continue
		}
		if objectType != "commit" {
			return false
		}
		if strings.HasPrefix(refName, "refs/remotes/origin/") {
			hasRemote = true
			if refName == "refs/remotes/origin/HEAD" {
				if allowedLocalBranch == "" {
					return false
				}
				continue
			}
			if observedRemoteRefs == nil {
				observedRemoteRefs = make(map[string]string)
			}
			observedRemoteRefs[refName] = objectName
			continue
		}
		if strings.HasPrefix(refName, "refs/heads/") {
			if allowedLocalBranch == "" || refName != allowedLocalBranch {
				return false
			}
			continue
		}
		return false
	}
	if !hasRemote {
		return emptyOriginCloneSafeToRetire(ctx, ceiling, gitDir)
	}
	if len(observedRemoteRefs) == 0 {
		return false
	}
	for refName, objectName := range observedRemoteRefs {
		expectedOID, ok := provisioned.remoteRefs[refName]
		if !ok || expectedOID == "" || expectedOID != objectName {
			return false
		}
	}
	var verifiedTagOIDs map[string]struct{}
	if len(observedTags) > 0 {
		expectedTags := provisioned.tags
		verifiedTagOIDs = make(map[string]struct{}, len(observedTags))
		for refName, objectName := range observedTags {
			expectedOID, ok := expectedTags[refName]
			if !ok || expectedOID == "" || expectedOID != objectName {
				return false
			}
			verifiedTagOIDs[objectName] = struct{}{}
		}
	}
	fetchHeadCommits, ok := gitDirFetchHeadCommits(ctx, ceiling, gitDir, verifiedTagOIDs)
	if !ok {
		return false
	}
	origHeadCommit, ok := gitDirOrigHeadCommit(ctx, ceiling, gitDir)
	if !ok {
		return false
	}
	revListArgs := []string{"--git-dir=" + gitDir, "rev-list", "--count"}
	if _, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		revListArgs = append(revListArgs, "HEAD")
	}
	var extraCommits []string
	extraCommits = append(extraCommits, fetchHeadCommits...)
	if origHeadCommit != "" {
		extraCommits = append(extraCommits, origHeadCommit)
	}
	var revListInput string
	if len(extraCommits) > 0 {
		revListArgs = append(revListArgs, "--stdin")
		revListInput = strings.Join(extraCommits, "\n") + "\n"
	}
	revListArgs = append(revListArgs, "--exclude=refs/tags/*", "--all", "--reflog", "--not", "--glob=refs/remotes/origin/*")
	unpushed, err := runCheckoutRetentionGitWithInput(ctx, ceiling, gitDir, revListInput, revListArgs...)
	if err != nil || strings.TrimSpace(unpushed) != "0" {
		return false
	}
	return true
}

func gitDirOrigHeadCommit(ctx context.Context, ceiling, gitDir string) (string, bool) {
	origHeadPath := filepath.Join(gitDir, "ORIG_HEAD")
	info, err := os.Lstat(origHeadPath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", true
	}
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	out, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "rev-parse", "--verify", "--quiet", "ORIG_HEAD^{commit}")
	if err != nil {
		return "", false
	}
	oid := strings.ToLower(strings.TrimSpace(out))
	if !isHexOID(oid) {
		return "", false
	}
	return oid, true
}

func readCheckoutFetchHeadOIDs(gitDir string) ([]string, bool) {
	fetchHeadPath := filepath.Join(gitDir, "FETCH_HEAD")
	info, err := os.Lstat(fetchHeadPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, true
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	data, err := os.ReadFile(fetchHeadPath)
	if err != nil {
		return nil, false
	}
	var (
		oids []string
		seen map[string]struct{}
	)
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		oid, _, ok := strings.Cut(line, "\t")
		if !ok || !isHexOID(oid) {
			return nil, false
		}
		oid = strings.ToLower(oid)
		if seen == nil {
			seen = make(map[string]struct{})
		}
		if _, dup := seen[oid]; dup {
			continue
		}
		seen[oid] = struct{}{}
		oids = append(oids, oid)
	}
	return oids, true
}

func isHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func gitDirFetchHeadCommits(ctx context.Context, ceiling, gitDir string, verifiedTagOIDs map[string]struct{}) ([]string, bool) {
	oids, ok := readCheckoutFetchHeadOIDs(gitDir)
	if !ok {
		return nil, false
	}
	if len(oids) == 0 {
		return nil, true
	}
	out, err := runCheckoutRetentionGitWithInput(
		ctx,
		ceiling,
		gitDir,
		strings.Join(oids, "\n")+"\n",
		"--git-dir="+gitDir,
		"cat-file",
		"--batch-check=%(objecttype) %(objectname)",
	)
	if err != nil {
		return nil, false
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != len(oids) {
		return nil, false
	}
	var commits []string
	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		objectType, objectName, ok := strings.Cut(line, " ")
		if !ok || objectName != oids[i] {
			return nil, false
		}
		if _, verified := verifiedTagOIDs[objectName]; verified && (objectType == "tag" || objectType == "commit") {
			continue
		}
		if objectType != "commit" {
			return nil, false
		}
		commits = append(commits, objectName)
	}
	return commits, true
}

func emptyOriginCloneSafeToRetire(ctx context.Context, ceiling, gitDir string) bool {
	remoteURL, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "config", "--get", "remote.origin.url")
	if err != nil || strings.TrimSpace(remoteURL) == "" {
		return false
	}
	if _, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "symbolic-ref", "--quiet", "HEAD"); err != nil {
		return false
	}
	return gitDirHasNoCommits(ctx, ceiling, gitDir)
}

func submodulesSafeToRetire(ctx context.Context, ceiling, fullPath, gitDir string, submoduleRemoteRefs map[string]map[string]string) bool {
	modulesRoot := filepath.Join(gitDir, "modules")
	checkedGitDirs := make(map[string]struct{})
	if !checkModulesDirSafeToRetire(ctx, ceiling, modulesRoot, modulesRoot, checkedGitDirs, submoduleRemoteRefs) {
		return false
	}
	if _, err := os.Lstat(filepath.Join(fullPath, ".gitmodules")); err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	out, err := runCheckoutRetentionGit(ctx, ceiling, fullPath, "submodule", "status", "--recursive")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case '-':
			continue
		case ' ':
		default:
			return false
		}
		rest := strings.TrimSpace(line[1:])
		_, afterSHA, ok := strings.Cut(rest, " ")
		if !ok {
			return false
		}
		subPath := strings.TrimSpace(afterSHA)
		if idx := strings.LastIndex(subPath, " ("); idx > 0 && strings.HasSuffix(subPath, ")") {
			subPath = subPath[:idx]
		}
		if subPath == "" {
			return false
		}
		subFullPath := filepath.Join(fullPath, filepath.FromSlash(subPath))
		if !workingTreeSafeToRetire(ctx, ceiling, subFullPath) {
			return false
		}
		subGitDirRaw, err := runCheckoutRetentionGit(ctx, ceiling, subFullPath, "rev-parse", "--absolute-git-dir")
		if err != nil {
			return false
		}
		subGitDir := canonicalCheckoutRetentionPath(strings.TrimSpace(subGitDirRaw))
		if subGitDir == "" {
			return false
		}
		if _, seen := checkedGitDirs[subGitDir]; seen {
			continue
		}
		checkedGitDirs[subGitDir] = struct{}{}
		subKey := submoduleRemoteRefKey(modulesRoot, subGitDir)
		if !gitDirRefsSafeToRetire(ctx, ceiling, subGitDir, checkoutProvisionedMetadata{remoteRefs: submoduleRemoteRefs[subKey]}, true) {
			return false
		}
	}
	return true
}

func submoduleRemoteRefKey(modulesRoot, candidate string) string {
	canonRoot := canonicalCheckoutRetentionPath(modulesRoot)
	canonCandidate := canonicalCheckoutRetentionPath(candidate)
	if rel, err := filepath.Rel(canonRoot, canonCandidate); err == nil && rel != "" && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return canonCandidate
}

func checkModulesDirSafeToRetire(ctx context.Context, ceiling, modulesRoot, modulesDir string, checkedGitDirs map[string]struct{}, submoduleRemoteRefs map[string]map[string]string) bool {
	entries, err := os.ReadDir(modulesDir)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			return false
		}
		if !entry.IsDir() {
			return false
		}
		candidate := filepath.Join(modulesDir, entry.Name())
		if isCheckoutGitDir(candidate) {
			canon := canonicalCheckoutRetentionPath(candidate)
			if _, seen := checkedGitDirs[canon]; !seen {
				checkedGitDirs[canon] = struct{}{}
				subKey := submoduleRemoteRefKey(modulesRoot, canon)
				if !gitDirIndexSafeToRetire(ctx, ceiling, candidate, candidate) ||
					!gitDirRefsSafeToRetire(ctx, ceiling, candidate, checkoutProvisionedMetadata{remoteRefs: submoduleRemoteRefs[subKey]}, true) {
					return false
				}
			}
			if !checkModulesDirSafeToRetire(ctx, ceiling, modulesRoot, filepath.Join(candidate, "modules"), checkedGitDirs, submoduleRemoteRefs) {
				return false
			}
			continue
		}
		if !checkModulesDirSafeToRetire(ctx, ceiling, modulesRoot, candidate, checkedGitDirs, submoduleRemoteRefs) {
			return false
		}
	}
	return true
}

func collectSubmoduleOriginRemoteRefs(ctx context.Context, ceiling, gitDir string) map[string]map[string]string {
	modulesRoot := filepath.Join(gitDir, "modules")
	var collected map[string]map[string]string
	var walk func(modulesDir string)
	walk = func(modulesDir string) {
		entries, err := os.ReadDir(modulesDir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
				continue
			}
			candidate := filepath.Join(modulesDir, entry.Name())
			if isCheckoutGitDir(candidate) {
				subKey := submoduleRemoteRefKey(modulesRoot, candidate)
				if _, seen := collected[subKey]; !seen {
					if refs, err := readOriginRemoteHeads(ctx, ceiling, candidate); err == nil {
						if collected == nil {
							collected = make(map[string]map[string]string)
						}
						collected[subKey] = refs
					}
				}
				walk(filepath.Join(candidate, "modules"))
				continue
			}
			walk(candidate)
		}
	}
	walk(modulesRoot)
	return collected
}

func isCheckoutGitDir(dir string) bool {
	headInfo, err := os.Lstat(filepath.Join(dir, "HEAD"))
	if err != nil || !headInfo.Mode().IsRegular() {
		return false
	}
	objectsInfo, err := os.Lstat(filepath.Join(dir, "objects"))
	return err == nil && objectsInfo.IsDir() && objectsInfo.Mode()&os.ModeSymlink == 0
}

func workingTreeSafeToRetire(ctx context.Context, ceiling, worktreeDir string) bool {
	status, err := runCheckoutRetentionGit(ctx, ceiling, worktreeDir, "status", "--porcelain", "--untracked-files=all", "--ignored")
	if err != nil || strings.TrimSpace(status) != "" {
		return false
	}
	indexEntries, err := runCheckoutRetentionGit(ctx, ceiling, worktreeDir, "ls-files", "-v", "-z")
	if err != nil {
		return false
	}
	for _, entry := range strings.Split(indexEntries, "\x00") {
		if entry == "" {
			continue
		}
		if !strings.HasPrefix(entry, "H ") {
			return false
		}
	}
	return true
}

func hasWorktreeEntries(worktreesDir string) bool {
	entries, err := os.ReadDir(worktreesDir)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	return len(entries) > 0
}

func hasOnlyMainWorktree(ctx context.Context, ceiling, fullPath string) bool {
	out, err := runCheckoutRetentionGit(ctx, ceiling, fullPath, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return false
	}
	var worktrees []string
	for _, field := range strings.Split(out, "\x00") {
		if path, ok := strings.CutPrefix(field, "worktree "); ok {
			worktrees = append(worktrees, path)
		}
	}
	return len(worktrees) == 1 && canonicalCheckoutRetentionPath(worktrees[0]) == fullPath
}

func hasDependentWorkspaces(workspacesDir string) bool {
	entries, err := os.ReadDir(workspacesDir)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	for _, entry := range entries {
		if entry.Name() != ".detent" {
			return true
		}
	}
	ownershipDir := filepath.Join(workspacesDir, ".detent", "cleanup-ownership")
	records, err := os.ReadDir(ownershipDir)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	return len(records) > 0
}

func hasCheckoutLandingRecords(gitDir string) bool {
	entries, err := os.ReadDir(gitDir)
	if err != nil {
		return true
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "detent-landing.json" || strings.HasPrefix(name, "detent-landing-") {
			return true
		}
	}
	return false
}

func hasInProgressGitState(gitDir string) bool {
	for _, marker := range []string{"rebase-merge", "rebase-apply", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_LOG"} {
		if _, err := os.Lstat(filepath.Join(gitDir, marker)); err == nil || !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

func checkoutHasOnlyEmptyGitDir(checkoutRoot *os.Root, expectedGitInfo os.FileInfo) bool {
	if !dirRootHasOnlyExpectedEntries(checkoutRoot, ".git") {
		return false
	}
	gitInfo, err := checkoutRoot.Lstat(".git")
	if err != nil || !gitInfo.IsDir() || gitInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(expectedGitInfo, gitInfo) {
		return false
	}
	gitRoot, err := checkoutRoot.OpenRoot(".git")
	if err != nil {
		return false
	}
	openedInfo, statErr := gitRoot.Stat(".")
	empty := statErr == nil && os.SameFile(expectedGitInfo, openedInfo) && dirRootHasOnlyExpectedEntries(gitRoot)
	return gitRoot.Close() == nil && empty
}

func gitDirEntriesSafeToRetire(gitDir string, allowTempIdentity bool) bool {
	entries, err := os.ReadDir(gitDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		mode := entry.Type()
		if mode&os.ModeSymlink != 0 {
			return false
		}
		name := entry.Name()
		if entry.IsDir() {
			switch name {
			case "branches":
				branchEntries, branchErr := os.ReadDir(filepath.Join(gitDir, name))
				if branchErr != nil || len(branchEntries) > 0 {
					return false
				}
				continue
			case "hooks", "info", "logs", "modules", "objects", "refs", "reftable", "worktrees":
				continue
			default:
				return false
			}
		}
		if !mode.IsRegular() {
			return false
		}
		switch name {
		case "HEAD", "FETCH_HEAD", "ORIG_HEAD", "config", "description", "index", "packed-refs", "shallow", CheckoutIdentityFile:
			continue
		case checkoutIdentityTempFile:
			if allowTempIdentity {
				continue
			}
			return false
		default:
			return false
		}
	}
	return true
}

func gitDirMetadataSafeToRetire(ctx context.Context, ceiling, gitDir string, provisioned checkoutProvisionedMetadata, allowDefaultTemplate bool) bool {
	if !gitDirEntriesSafeToRetire(gitDir, allowDefaultTemplate) {
		return false
	}
	var (
		templateLoaded      bool
		templateHooks       map[string]string
		templateInfo        map[string]string
		templateDescription string
		templateErr         error
	)
	loadTemplate := func() (map[string]string, map[string]string, string, error) {
		if !templateLoaded {
			templateHooks, templateInfo, templateDescription, templateErr = defaultGitTemplateMetadata(ctx)
			templateLoaded = true
		}
		return templateHooks, templateInfo, templateDescription, templateErr
	}
	if !gitDirHooksSafeToRetire(gitDir, provisioned.hooks, allowDefaultTemplate, loadTemplate) {
		return false
	}
	if !gitDirInfoSafeToRetire(gitDir, provisioned.info, allowDefaultTemplate, loadTemplate) {
		return false
	}
	if !gitDirDescriptionSafeToRetire(gitDir, provisioned.description, allowDefaultTemplate, loadTemplate) {
		return false
	}
	return gitDirLocalConfigSafeToRetire(ctx, ceiling, gitDir, provisioned.config, allowDefaultTemplate)
}

func gitDirHooksSafeToRetire(
	gitDir string,
	provisionedHooks map[string]string,
	allowDefaultTemplate bool,
	loadTemplate func() (map[string]string, map[string]string, string, error),
) bool {
	hooksDir := filepath.Join(gitDir, "hooks")
	info, err := os.Lstat(hooksDir)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	entries, err := os.ReadDir(hooksDir)
	if err != nil {
		return false
	}
	if len(entries) == 0 {
		return true
	}
	expectedHooks := provisionedHooks
	if expectedHooks == nil && allowDefaultTemplate {
		templateHooks, _, _, tmplErr := loadTemplate()
		if tmplErr != nil {
			return false
		}
		expectedHooks = templateHooks
	}
	hooksRoot, openErr := os.OpenRoot(hooksDir)
	if openErr != nil {
		return false
	}
	hooksMatch := true
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() {
			hooksMatch = false
			break
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".sample") {
			hooksMatch = false
			break
		}
		expectedHash, ok := expectedHooks[name]
		if !ok || expectedHash == "" {
			hooksMatch = false
			break
		}
		actualHash, hashErr := hashRegularFileInRoot(hooksRoot, name)
		if hashErr != nil || actualHash != expectedHash {
			hooksMatch = false
			break
		}
	}
	return hooksRoot.Close() == nil && hooksMatch
}

func gitDirInfoSafeToRetire(
	gitDir string,
	provisionedInfo map[string]string,
	allowDefaultTemplate bool,
	loadTemplate func() (map[string]string, map[string]string, string, error),
) bool {
	infoDir := filepath.Join(gitDir, "info")
	info, err := os.Lstat(infoDir)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	entries, err := os.ReadDir(infoDir)
	if err != nil {
		return false
	}
	if len(entries) == 0 {
		return true
	}
	expectedInfo := provisionedInfo
	if expectedInfo == nil && allowDefaultTemplate {
		_, templateInfo, _, tmplErr := loadTemplate()
		if tmplErr != nil {
			return false
		}
		expectedInfo = templateInfo
	}
	infoRoot, openErr := os.OpenRoot(infoDir)
	if openErr != nil {
		return false
	}
	infoMatch := true
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() {
			infoMatch = false
			break
		}
		name := entry.Name()
		expectedHash, ok := expectedInfo[name]
		if !ok || expectedHash == "" {
			infoMatch = false
			break
		}
		actualHash, hashErr := hashRegularFileInRoot(infoRoot, name)
		if hashErr != nil || actualHash != expectedHash {
			infoMatch = false
			break
		}
	}
	return infoRoot.Close() == nil && infoMatch
}

func gitDirDescriptionSafeToRetire(
	gitDir string,
	provisionedDescription string,
	allowDefaultTemplate bool,
	loadTemplate func() (map[string]string, map[string]string, string, error),
) bool {
	descPath := filepath.Join(gitDir, "description")
	info, err := os.Lstat(descPath)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	if !info.Mode().IsRegular() {
		return false
	}
	expectedHash := provisionedDescription
	if expectedHash == "" && allowDefaultTemplate {
		_, _, templateDescription, tmplErr := loadTemplate()
		if tmplErr != nil {
			return false
		}
		expectedHash = templateDescription
	}
	if expectedHash == "" {
		return false
	}
	gitRoot, openErr := os.OpenRoot(gitDir)
	if openErr != nil {
		return false
	}
	actualHash, hashErr := hashRegularFileInRoot(gitRoot, "description")
	return gitRoot.Close() == nil && hashErr == nil && actualHash == expectedHash
}

func gitDirLocalConfigSafeToRetire(ctx context.Context, ceiling, gitDir string, provisionedConfig map[string][]string, allowDefaultConfig bool) bool {
	configPath := filepath.Join(gitDir, "config")
	configInfo, err := os.Lstat(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || !configInfo.Mode().IsRegular() {
		return false
	}
	includedOut, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "config", "--file", configPath, "--includes", "--list", "-z")
	if err != nil {
		return false
	}
	for _, entry := range strings.Split(includedOut, "\x00") {
		if entry == "" {
			continue
		}
		key, _, _ := strings.Cut(entry, "\n")
		if strings.EqualFold(key, "core.hookspath") || strings.EqualFold(key, "core.excludesfile") || strings.EqualFold(key, "core.attributesfile") {
			return false
		}
	}
	localOut, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "config", "--file", configPath, "--list", "-z")
	if err != nil {
		return false
	}
	actualConfig := parseGitConfigNullList(localOut)
	if len(actualConfig) == 0 {
		return true
	}

	var (
		gitmodulesLoaded bool
		gitmodulesURLs   map[string]string
	)
	loadGitmodules := func() map[string]string {
		if !gitmodulesLoaded {
			gitmodulesURLs = readGitmodulesSubmoduleURLs(ctx, ceiling, filepath.Dir(gitDir))
			gitmodulesLoaded = true
		}
		return gitmodulesURLs
	}

	if provisionedConfig != nil {
		for key, actualVals := range actualConfig {
			if expectedVals, ok := provisionedConfig[key]; ok && slices.Equal(actualVals, expectedVals) {
				continue
			}
			if isExpectedSubmoduleConfigEntry(key, actualVals, loadGitmodules()) {
				continue
			}
			return false
		}
		return true
	}
	if !allowDefaultConfig {
		return false
	}

	originURL := ""
	if vals := actualConfig["remote.origin.url"]; len(vals) == 1 {
		originURL = vals[0]
	}
	allowedBranch := ""
	if originHead, symErr := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); symErr == nil {
		originHead = strings.TrimSpace(originHead)
		if branch, ok := strings.CutPrefix(originHead, "refs/remotes/origin/"); ok && branch != "" {
			allowedBranch = branch
		}
	}
	for key, actualVals := range actualConfig {
		if !isDefaultCloneConfigEntry(key, actualVals, originURL, allowedBranch, loadGitmodules) {
			return false
		}
	}
	return true
}

func readGitmodulesSubmoduleURLs(ctx context.Context, ceiling, worktreeDir string) map[string]string {
	gitmodulesPath := filepath.Join(worktreeDir, ".gitmodules")
	info, err := os.Lstat(gitmodulesPath)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	out, err := runCheckoutRetentionGit(ctx, ceiling, worktreeDir, "config", "--file", gitmodulesPath, "--list", "-z")
	if err != nil {
		return nil
	}
	entries := parseGitConfigNullList(out)
	var urls map[string]string
	for key, vals := range entries {
		if len(vals) != 1 {
			continue
		}
		rest, ok := strings.CutPrefix(key, "submodule.")
		if !ok {
			continue
		}
		name, ok := strings.CutSuffix(rest, ".url")
		if !ok || name == "" {
			continue
		}
		if urls == nil {
			urls = make(map[string]string)
		}
		urls[name] = vals[0]
	}
	return urls
}

func isExpectedSubmoduleConfigEntry(key string, actualVals []string, gitmodulesURLs map[string]string) bool {
	if len(actualVals) != 1 || len(gitmodulesURLs) == 0 {
		return false
	}
	rest, ok := strings.CutPrefix(key, "submodule.")
	if !ok {
		return false
	}
	if name, ok := strings.CutSuffix(rest, ".active"); ok && name != "" {
		_, declared := gitmodulesURLs[name]
		return declared && actualVals[0] == "true"
	}
	if name, ok := strings.CutSuffix(rest, ".url"); ok && name != "" {
		expectedURL, declared := gitmodulesURLs[name]
		return declared && expectedURL != "" && actualVals[0] == expectedURL
	}
	return false
}

func isDefaultCloneConfigEntry(
	key string,
	actualVals []string,
	originURL string,
	allowedBranch string,
	loadGitmodules func() map[string]string,
) bool {
	if len(actualVals) == 0 {
		return false
	}
	switch key {
	case "core.repositoryformatversion",
		"core.filemode",
		"core.bare",
		"core.logallrefupdates",
		"core.ignorecase",
		"core.precomposeunicode",
		"core.symlinks",
		"core.autocrlf",
		"core.worktree",
		"remote.origin.url":
		return len(actualVals) == 1
	case "remote.origin.fetch":
		return len(actualVals) == 1 && actualVals[0] == "+refs/heads/*:refs/remotes/origin/*"
	case "extensions.partialclone":
		return len(actualVals) == 1 && actualVals[0] == "origin"
	case "remote.origin.promisor":
		return len(actualVals) == 1 && actualVals[0] == "true"
	case "remote.origin.partialclonefilter":
		return len(actualVals) == 1 && actualVals[0] == "blob:none"
	}
	if allowedBranch != "" {
		if key == "branch."+allowedBranch+".remote" {
			return len(actualVals) == 1 && actualVals[0] == "origin"
		}
		if key == "branch."+allowedBranch+".merge" {
			return len(actualVals) == 1 && actualVals[0] == "refs/heads/"+allowedBranch
		}
	}
	if originURL != "" && strings.HasPrefix(key, "url.") && strings.HasSuffix(key, ".insteadof") {
		for _, val := range actualVals {
			if val != originURL {
				return false
			}
		}
		return true
	}
	if strings.HasPrefix(key, "submodule.") {
		return isExpectedSubmoduleConfigEntry(key, actualVals, loadGitmodules())
	}
	return false
}

func defaultGitTemplateMetadata(ctx context.Context) (hooks map[string]string, infoFiles map[string]string, description string, resultErr error) {
	templateDir, err := os.MkdirTemp("", "detent-git-template-*")
	if err != nil {
		return nil, nil, "", err
	}
	defer func() {
		resultErr = errors.Join(resultErr, os.RemoveAll(templateDir))
	}()
	initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := runCheckoutRetentionGit(initCtx, filepath.Dir(templateDir), templateDir, "init", "--bare", "-q", templateDir); err != nil {
		return nil, nil, "", err
	}
	hooks, err = readCheckoutProvisionedHooks(templateDir)
	if errors.Is(err, errCheckoutNoHooksDir) {
		hooks = map[string]string{}
	} else if err != nil {
		return nil, nil, "", err
	}
	infoFiles, err = readCheckoutProvisionedInfo(templateDir)
	if errors.Is(err, errCheckoutNoInfoDir) {
		infoFiles = map[string]string{}
	} else if err != nil {
		return nil, nil, "", err
	}
	description, err = readCheckoutProvisionedDescription(templateDir)
	if errors.Is(err, errCheckoutNoDescription) {
		description = ""
	} else if err != nil {
		return nil, nil, "", err
	}
	return hooks, infoFiles, description, nil
}

func readOriginRemoteTags(ctx context.Context, ceiling, gitDir string) (map[string]string, error) {
	if hook, ok := ctx.Value(originRemoteTagsHookKey{}).(func(string) error); ok && hook != nil {
		if err := hook(gitDir); err != nil {
			return nil, err
		}
	}
	tagCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := []string{}
	if _, err := exec.LookPath("gh"); err == nil {
		args = append(args, "-c", "credential.https://github.com.helper=!gh auth git-credential")
	}
	args = append(args, "--git-dir="+gitDir, "ls-remote", "--tags", "origin")
	cmd := exec.CommandContext(tagCtx, "git")
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = gitDir
	sshCmd := strings.TrimSpace(os.Getenv("GIT_SSH_COMMAND"))
	if sshCmd == "" {
		sshCmd = "ssh"
	}
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		"GIT_CEILING_DIRECTORIES="+ceiling,
		"GIT_SSH_COMMAND="+sshCmd+" -o BatchMode=yes",
	)
	procgroup.Configure(tagCtx, cmd)
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	tags := make(map[string]string)
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		oid, refName, ok := strings.Cut(line, "\t")
		if !ok || oid == "" || !strings.HasPrefix(refName, "refs/tags/") {
			continue
		}
		if strings.HasSuffix(refName, "^{}") {
			continue
		}
		tags[refName] = oid
	}
	return tags, nil
}

func hasUnverifiedOriginRemoteRefs(ctx context.Context, ceiling, gitDir string, provisioned map[string]string) bool {
	observed, err := readCheckoutProvisionedRemoteRefs(ctx, ceiling, gitDir)
	if err != nil {
		return false
	}
	for refName, oid := range observed {
		if provisioned[refName] != oid {
			return true
		}
	}
	return false
}

func mergeVerifiedRemoteRefs(provisioned, observed map[string]string) map[string]string {
	merged := make(map[string]string, len(provisioned)+len(observed))
	maps.Copy(merged, provisioned)
	maps.Copy(merged, observed)
	return merged
}

func readOriginRemoteHeads(ctx context.Context, ceiling, gitDir string) (map[string]string, error) {
	if hook, ok := ctx.Value(originRemoteHeadsHookKey{}).(func(string) error); ok && hook != nil {
		if err := hook(gitDir); err != nil {
			return nil, err
		}
	}
	refCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := []string{}
	if _, err := exec.LookPath("gh"); err == nil {
		args = append(args, "-c", "credential.https://github.com.helper=!gh auth git-credential")
	}
	args = append(args, "--git-dir="+gitDir, "ls-remote", "--heads", "origin")
	cmd := exec.CommandContext(refCtx, "git")
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = gitDir
	sshCmd := strings.TrimSpace(os.Getenv("GIT_SSH_COMMAND"))
	if sshCmd == "" {
		sshCmd = "ssh"
	}
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		"GIT_CEILING_DIRECTORIES="+ceiling,
		"GIT_SSH_COMMAND="+sshCmd+" -o BatchMode=yes",
	)
	procgroup.Configure(refCtx, cmd)
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	refs := make(map[string]string)
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		oid, refName, ok := strings.Cut(line, "\t")
		if !ok || oid == "" {
			continue
		}
		branch, ok := strings.CutPrefix(refName, "refs/heads/")
		if !ok || branch == "" {
			continue
		}
		refs["refs/remotes/origin/"+branch] = oid
	}
	return refs, nil
}

func runCheckoutRetentionGit(ctx context.Context, ceiling, dir string, args ...string) (string, error) {
	return runCheckoutRetentionGitWithInput(ctx, ceiling, dir, "", args...)
}

func runCheckoutRetentionGitWithInput(ctx context.Context, ceiling, dir, input string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_CEILING_DIRECTORIES="+ceiling,
	)
	procgroup.Configure(ctx, cmd)
	cmd.WaitDelay = time.Second
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return stdout.String(), nil
}

func newCheckoutRetireName() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return checkoutRetirePrefix + hex.EncodeToString(raw[:]), nil
}

func restoreMovedCheckout(root *os.Root, name, retireName, retireCheckoutRel string) error {
	if _, statErr := root.Lstat(name); errors.Is(statErr, fs.ErrNotExist) {
		if restoreErr := root.Rename(retireCheckoutRel, name); restoreErr == nil {
			return removeRetireWrapperIfEmpty(root, retireName)
		}
	}
	return nil
}

func removeRetireWrapperIfEmpty(root *os.Root, retireName string) error {
	for _, markerName := range []string{checkoutIdentityTempFile, CheckoutIdentityFile} {
		retireMarkerRel := filepath.Join(retireName, markerName)
		if markerInfo, err := root.Lstat(retireMarkerRel); err == nil && markerInfo.Mode().IsRegular() {
			if err := root.Remove(retireMarkerRel); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := root.Remove(retireName); err != nil && !errors.Is(err, fs.ErrNotExist) {
		if dirIsNonEmpty(root, retireName) {
			return nil
		}
		return err
	}
	return nil
}

func dirIsNonEmpty(root *os.Root, name string) bool {
	f, err := root.Open(name)
	if err != nil {
		return false
	}
	entries, readErr := f.Readdirnames(1)
	closeErr := f.Close()
	if closeErr != nil {
		return false
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return false
	}
	return len(entries) > 0
}

func dirRootHasOnlyExpectedEntries(dirRoot *os.Root, allowed ...string) bool {
	f, err := dirRoot.Open(".")
	if err != nil {
		return false
	}
	entries, readErr := f.Readdirnames(-1)
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return false
	}
	for _, entry := range entries {
		if !slices.Contains(allowed, entry) {
			return false
		}
	}
	return true
}

func stagingPayloadSafeToRemove(
	ctx context.Context,
	canonicalRoot string,
	checkoutSubdir string,
	checkoutRoot *os.Root,
	expectedRepo string,
	provisioned checkoutProvisionedMetadata,
	isRetire bool,
	allowUnrecordedStaging bool,
	scanWorkspacePaths ProcessScanner,
) bool {
	if checkoutRepositoryMatches(ctx, canonicalRoot, checkoutSubdir, expectedRepo) &&
		checkoutSafeToRetire(ctx, canonicalRoot, checkoutSubdir, provisioned, allowUnrecordedStaging, scanWorkspacePaths) {
		return true
	}
	if isRetire {
		return false
	}
	if !dirRootHasOnlyExpectedEntries(checkoutRoot, ".git") {
		return false
	}
	gitDir := filepath.Join(checkoutSubdir, ".git")
	if hasWorktreeEntriesInRoot(checkoutRoot, filepath.Join(".git", "worktrees")) ||
		hasCheckoutLandingRecords(gitDir) ||
		hasInProgressGitState(gitDir) ||
		!gitDirMetadataSafeToRetire(ctx, canonicalRoot, gitDir, provisioned, allowUnrecordedStaging) {
		return false
	}
	modulesRoot := filepath.Join(gitDir, "modules")
	if !checkModulesDirSafeToRetire(ctx, canonicalRoot, modulesRoot, modulesRoot, make(map[string]struct{}), provisioned.submoduleRemoteRefs) {
		return false
	}
	if !gitDirIndexSafeToRetire(ctx, canonicalRoot, checkoutSubdir, gitDir) {
		return false
	}
	if !checkoutOriginCompatibleWithExpectedRepo(ctx, canonicalRoot, gitDir, expectedRepo) {
		return false
	}
	if isCheckoutGitDir(gitDir) && !gitDirHasNoCommits(ctx, canonicalRoot, gitDir) {
		if !checkoutRepositoryMatches(ctx, canonicalRoot, checkoutSubdir, expectedRepo) ||
			!gitDirRefsSafeToRetire(ctx, canonicalRoot, gitDir, provisioned, allowUnrecordedStaging) {
			return false
		}
	}
	pids, err := scanWorkspacePaths(ctx, checkoutSubdir)
	return err == nil && len(pids) == 0
}

func checkoutOriginCompatibleWithExpectedRepo(ctx context.Context, ceiling, gitDir, expectedRepo string) bool {
	if expectedRepo == "" {
		return true
	}
	configPath := filepath.Join(gitDir, "config")
	configInfo, err := os.Lstat(configPath)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil || !configInfo.Mode().IsRegular() {
		return false
	}
	localOut, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "config", "--file", configPath, "--list", "-z")
	if err != nil {
		return false
	}
	actualConfig := parseGitConfigNullList(localOut)
	vals := actualConfig["remote.origin.url"]
	if len(vals) == 0 {
		return true
	}
	if len(vals) != 1 {
		return false
	}
	linked, ok := checkoutGitHubRepositoryFromRemoteURL(vals[0])
	return ok && strings.EqualFold(linked, expectedRepo)
}

func gitDirIndexSafeToRetire(ctx context.Context, ceiling, worktreeDir, gitDir string) bool {
	info, err := os.Lstat(filepath.Join(gitDir, "index"))
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if !isCheckoutGitDir(gitDir) {
		return false
	}
	if _, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
		staged, lsErr := runCheckoutRetentionGit(ctx, ceiling, worktreeDir, "--git-dir="+gitDir, "--work-tree="+worktreeDir, "ls-files", "--stage", "-z")
		return lsErr == nil && staged == ""
	}
	_, err = runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "diff-index", "--cached", "--quiet", "HEAD", "--")
	return err == nil
}

func gitDirHasNoCommits(ctx context.Context, ceiling, gitDir string) bool {
	if _, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "rev-parse", "--verify", "--quiet", "refs/stash"); err == nil {
		return false
	}
	if _, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		return false
	}
	if fetchHeadOIDs, ok := readCheckoutFetchHeadOIDs(gitDir); !ok || len(fetchHeadOIDs) > 0 {
		return false
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "ORIG_HEAD")); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	refs, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "for-each-ref", "--count=1", "--format=%(refname)")
	if err != nil || strings.TrimSpace(refs) != "" {
		return false
	}
	count, err := runCheckoutRetentionGit(ctx, ceiling, gitDir, "--git-dir="+gitDir, "rev-list", "--count", "--all", "--reflog")
	return err == nil && strings.TrimSpace(count) == "0"
}

func hasWorktreeEntriesInRoot(dirRoot *os.Root, relPath string) bool {
	f, err := dirRoot.Open(relPath)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	entries, readErr := f.Readdirnames(1)
	closeErr := f.Close()
	if errors.Is(readErr, io.EOF) {
		return closeErr != nil
	}
	if readErr != nil || closeErr != nil {
		return true
	}
	return len(entries) > 0
}

func removeVerifiedManifestContents(ctx context.Context, dirRoot *os.Root, manifest *CheckoutRemovalManifest) (bool, error) {
	if manifest == nil {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !verifyRemovalManifestInRoot(ctx, dirRoot, manifest) {
		return false, ctx.Err()
	}
	return removeVerifiedManifestEntries(ctx, dirRoot, ".", manifest.Entries)
}

func removeVerifiedManifestEntries(ctx context.Context, dirRoot *os.Root, relDir string, expected map[string]CheckoutRemovalEntry) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if info, err := dirRoot.Stat(relDir); err == nil {
		if perm := info.Mode().Perm(); perm&0o700 != 0o700 {
			if err := dirRoot.Chmod(relDir, perm|0o700); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return true, nil
				}
				return false, err
			}
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	} else {
		return false, err
	}
	f, err := dirRoot.Open(relDir)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	names, readErr := f.Readdirnames(-1)
	closeErr := f.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return false, err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		childRel := name
		if relDir != "." {
			childRel = filepath.Join(relDir, name)
		}
		key := filepath.ToSlash(childRel)
		entry, ok := expected[key]
		if !ok {
			return false, nil
		}
		info, statErr := dirRoot.Lstat(childRel)
		if errors.Is(statErr, fs.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return false, statErr
		}
		mode := info.Mode()
		switch {
		case mode&os.ModeSymlink != 0:
			if entry.Kind != "symlink" {
				return false, nil
			}
			target, linkErr := dirRoot.Readlink(childRel)
			if errors.Is(linkErr, fs.ErrNotExist) {
				continue
			}
			if linkErr != nil || target != entry.LinkTarget {
				return false, nil
			}
			if err := dirRoot.Remove(childRel); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return false, err
			}
		case info.IsDir():
			if entry.Kind != "dir" {
				return false, nil
			}
			removedAll, err := removeVerifiedManifestEntries(ctx, dirRoot, childRel, expected)
			if err != nil || !removedAll {
				return false, err
			}
			if err := dirRoot.Remove(childRel); err != nil && !errors.Is(err, fs.ErrNotExist) {
				if dirIsNonEmpty(dirRoot, childRel) {
					return false, nil
				}
				return false, err
			}
		case mode.IsRegular():
			if entry.Kind != "file" || info.Size() != entry.Size {
				return false, nil
			}
			size, digest, hashErr := hashAndSizeRegularFileInRoot(dirRoot, childRel)
			if errors.Is(hashErr, fs.ErrNotExist) {
				continue
			}
			if hashErr != nil || size != entry.Size || digest != entry.SHA256 {
				return false, nil
			}
			if err := removeVerifiedRegularFile(dirRoot, childRel, mode.Perm()); err != nil {
				return false, err
			}
		default:
			return false, nil
		}
	}
	return true, nil
}

func removeVerifiedRegularFile(dirRoot *os.Root, relPath string, perm fs.FileMode) error {
	if err := dirRoot.Remove(relPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		if perm&0o200 != 0o200 {
			if chmodErr := dirRoot.Chmod(relPath, perm|0o200); chmodErr != nil && !errors.Is(chmodErr, fs.ErrNotExist) {
				return errors.Join(err, chmodErr)
			}
			if retryErr := dirRoot.Remove(relPath); retryErr != nil && !errors.Is(retryErr, fs.ErrNotExist) {
				return retryErr
			}
			return nil
		}
		return err
	}
	return nil
}

func removeCheckoutRootContents(dirRoot *os.Root) error {
	f, err := dirRoot.Open(".")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	names, readErr := f.Readdirnames(-1)
	closeErr := f.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return err
	}
	for _, name := range names {
		if err := removeCheckoutTree(dirRoot, name); err != nil {
			return err
		}
	}
	return nil
}

func removeCheckoutTree(root *os.Root, name string) error {
	if err := root.RemoveAll(name); err != nil {
		if chmodErr := makeRetentionTreeWritable(root, name); chmodErr != nil && !errors.Is(chmodErr, fs.ErrNotExist) {
			return errors.Join(err, chmodErr)
		}
		if retryErr := root.RemoveAll(name); retryErr != nil && !errors.Is(retryErr, fs.ErrNotExist) {
			return retryErr
		}
	}
	return nil
}

func canonicalCheckoutRetentionPath(path string) string {
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	parent := filepath.Dir(clean)
	if parent != clean {
		if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil {
			return filepath.Join(filepath.Clean(resolvedParent), filepath.Base(clean))
		}
	}
	return clean
}
