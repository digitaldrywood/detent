package reworkdirty

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/workspace/gitexec"
)

const PendingRef = "refs/worktree/detent-rework-pending"

var ErrDirtyWorktree = errors.New("dirty worktree cannot preserve staged deletion shadow")

type Snapshot struct {
	origHead              string
	origTree              string
	baseHead              string
	baseTree              string
	stagedTree            string
	stagedCommit          string
	unstagedTree          string
	unstagedCommit        string
	unmergedTree          string
	unmergedCommit        string
	unmergedDeletedTree   string
	unmergedDeletedCommit string
	shadowsTree           string
	shadowsCommit         string
	untrackedTree         string
	untrackedCommit       string
	persisted             bool
}

func (s Snapshot) HasTracked() bool {
	return s.stagedCommit != "" || s.unstagedCommit != "" || s.unmergedCommit != "" || s.unmergedDeletedCommit != ""
}

func (s Snapshot) HasPending() bool {
	return s.HasTracked() || s.untrackedCommit != ""
}

func (s Snapshot) HasUntracked() bool {
	return s.untrackedCommit != ""
}

func (s Snapshot) diffBaseTree() string {
	if s.baseTree != "" {
		return s.baseTree
	}
	return s.origTree
}

func (s Snapshot) fromPausedRebase() bool {
	return s.baseHead != "" && s.baseHead != s.origHead
}

func Capture(ctx context.Context, path, origHead string) (Snapshot, error) {
	return captureWithBase(ctx, path, origHead, origHead)
}

func CaptureWithUntracked(ctx context.Context, path, origHead string, untrackedPaths []string) (Snapshot, error) {
	return captureWithBaseAndUntracked(ctx, path, origHead, origHead, untrackedPaths)
}

func captureWithBaseAndUntracked(ctx context.Context, path, origHead, baseHead string, untrackedPaths []string) (Snapshot, error) {
	untrackedTree, untrackedCommit, err := captureUntrackedCommit(ctx, path, untrackedPaths)
	if err != nil {
		return Snapshot{}, err
	}
	snap, err := captureWithBase(ctx, path, origHead, baseHead)
	if err != nil {
		return Snapshot{}, err
	}
	if untrackedCommit != "" {
		if snap.origTree == "" {
			origTreeOut, err := gitexec.Run(ctx, path, "rev-parse", "--verify", origHead+"^{tree}")
			if err != nil {
				return Snapshot{}, err
			}
			snap.origTree = strings.TrimSpace(origTreeOut)
		}
		if snap.baseTree == "" {
			if baseHead != origHead {
				baseTreeOut, err := gitexec.Run(ctx, path, "rev-parse", "--verify", baseHead+"^{tree}")
				if err != nil {
					return Snapshot{}, err
				}
				snap.baseTree = strings.TrimSpace(baseTreeOut)
			} else {
				snap.baseTree = snap.origTree
			}
		}
		snap.untrackedTree = untrackedTree
		snap.untrackedCommit = untrackedCommit
	}
	return snap, nil
}

func captureWithBase(ctx context.Context, path, origHead, baseHead string) (snap Snapshot, retErr error) {
	unmerged, err := conflictPaths(ctx, path)
	if err != nil {
		return Snapshot{}, err
	}
	if len(unmerged) != 0 {
		return captureUnmergedWithBase(ctx, path, origHead, baseHead, unmerged)
	}
	staged, err := gitexec.WithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--cached", "--no-renames", "--ignore-submodules=none", "--name-only", "-z")
	if err != nil {
		return Snapshot{}, err
	}
	unstaged, err := gitexec.WithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--no-renames", "--ignore-submodules=none", "--name-only", "-z")
	if err != nil {
		return Snapshot{}, err
	}
	if staged == "" && unstaged == "" {
		return Snapshot{origHead: origHead, baseHead: baseHead}, nil
	}
	origTreeOut, err := gitexec.Run(ctx, path, "rev-parse", "--verify", origHead+"^{tree}")
	if err != nil {
		return Snapshot{}, err
	}
	baseTree := strings.TrimSpace(origTreeOut)
	if baseHead != origHead {
		baseTreeOut, err := gitexec.Run(ctx, path, "rev-parse", "--verify", baseHead+"^{tree}")
		if err != nil {
			return Snapshot{}, err
		}
		baseTree = strings.TrimSpace(baseTreeOut)
	}
	snap = Snapshot{
		origHead: origHead,
		origTree: strings.TrimSpace(origTreeOut),
		baseHead: baseHead,
		baseTree: baseTree,
	}
	parent := baseHead
	indexTree := baseTree
	if staged != "" {
		shadowsTree, shadowsCommit, err := captureDeletedShadowCommit(ctx, path)
		if err != nil {
			return Snapshot{}, err
		}
		snap.shadowsTree = shadowsTree
		snap.shadowsCommit = shadowsCommit
		treeOut, err := gitexec.Run(ctx, path, "write-tree")
		if err != nil {
			return Snapshot{}, err
		}
		snap.stagedTree = strings.TrimSpace(treeOut)
		commitOut, err := gitexec.Run(ctx, path, "-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "commit-tree", snap.stagedTree, "-p", parent, "-m", "detent temporary staged work")
		if err != nil {
			return Snapshot{}, err
		}
		snap.stagedCommit = strings.TrimSpace(commitOut)
		parent = snap.stagedCommit
		indexTree = snap.stagedTree
	}
	if unstaged != "" {
		tmpIndexFile, err := os.CreateTemp("", "detent-rework-index-*")
		if err != nil {
			return Snapshot{}, err
		}
		tmpIndexPath := tmpIndexFile.Name()
		defer func() {
			if removeErr := os.Remove(tmpIndexPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				retErr = errors.Join(retErr, removeErr)
				snap = Snapshot{}
			}
		}()
		if err := tmpIndexFile.Close(); err != nil {
			return Snapshot{}, err
		}
		if err := os.Remove(tmpIndexPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return Snapshot{}, err
		}
		env := []string{"GIT_INDEX_FILE=" + tmpIndexPath}
		if _, err := gitexec.WithEnv(ctx, path, env, "read-tree", indexTree); err != nil {
			return Snapshot{}, err
		}
		if _, err := gitexec.WithEnv(ctx, path, env, "add", "-u"); err != nil {
			return Snapshot{}, err
		}
		treeOut, err := gitexec.WithEnv(ctx, path, env, "write-tree")
		if err != nil {
			return Snapshot{}, err
		}
		snap.unstagedTree = strings.TrimSpace(treeOut)
		commitOut, err := gitexec.Run(ctx, path, "-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "commit-tree", snap.unstagedTree, "-p", parent, "-m", "detent temporary unstaged work")
		if err != nil {
			return Snapshot{}, err
		}
		snap.unstagedCommit = strings.TrimSpace(commitOut)
	}
	return snap, nil
}

func CapturePausedRebase(ctx context.Context, path, branchHead, pausedHead string, untrackedPaths []string) (Snapshot, error) {
	return captureWithBaseAndUntracked(ctx, path, branchHead, pausedHead, untrackedPaths)
}

func captureUnmergedWithBase(ctx context.Context, path, origHead, baseHead string, unmerged []string) (snap Snapshot, retErr error) {
	unmergedSet := make(map[string]struct{}, len(unmerged))
	for _, p := range unmerged {
		unmergedSet[p] = struct{}{}
	}
	filterPaths := func(raw string) []string {
		if raw == "" {
			return nil
		}
		var out []string
		for rel := range strings.SplitSeq(strings.TrimSuffix(raw, "\x00"), "\x00") {
			if rel == "" {
				continue
			}
			if _, skip := unmergedSet[rel]; skip {
				continue
			}
			out = append(out, rel)
		}
		return out
	}
	stagedRaw, err := gitexec.WithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--cached", "--no-renames", "--ignore-submodules=none", "--name-only", "-z")
	if err != nil {
		return Snapshot{}, err
	}
	unstagedRaw, err := gitexec.WithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--no-renames", "--ignore-submodules=none", "--name-only", "-z")
	if err != nil {
		return Snapshot{}, err
	}
	stagedPaths := filterPaths(stagedRaw)
	unstagedPaths := filterPaths(unstagedRaw)
	var unmergedExisting, unmergedDeleted []string
	for _, rel := range unmerged {
		fullPath, pathErr := safeWorktreePath(path, rel)
		if pathErr != nil {
			return Snapshot{}, pathErr
		}
		fi, statErr := os.Lstat(fullPath)
		if errors.Is(statErr, os.ErrNotExist) {
			unmergedDeleted = append(unmergedDeleted, rel)
			continue
		}
		if statErr != nil {
			return Snapshot{}, statErr
		}
		if !fi.IsDir() {
			unmergedExisting = append(unmergedExisting, rel)
		}
	}
	if len(stagedPaths) == 0 && len(unstagedPaths) == 0 && len(unmergedExisting) == 0 && len(unmergedDeleted) == 0 {
		return Snapshot{origHead: origHead, baseHead: baseHead}, nil
	}
	origTreeOut, err := gitexec.Run(ctx, path, "rev-parse", "--verify", origHead+"^{tree}")
	if err != nil {
		return Snapshot{}, err
	}
	origTree := strings.TrimSpace(origTreeOut)
	baseTree := origTree
	if baseHead != origHead {
		baseTreeOut, err := gitexec.Run(ctx, path, "rev-parse", "--verify", baseHead+"^{tree}")
		if err != nil {
			return Snapshot{}, err
		}
		baseTree = strings.TrimSpace(baseTreeOut)
	}
	snap = Snapshot{
		origHead: origHead,
		origTree: origTree,
		baseHead: baseHead,
		baseTree: baseTree,
	}
	tmpIndexFile, err := os.CreateTemp("", "detent-rework-paused-index-*")
	if err != nil {
		return Snapshot{}, err
	}
	tmpIndexPath := tmpIndexFile.Name()
	defer func() {
		if removeErr := os.Remove(tmpIndexPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			retErr = errors.Join(retErr, removeErr)
			snap = Snapshot{}
		}
	}()
	if err := tmpIndexFile.Close(); err != nil {
		return Snapshot{}, err
	}
	if err := os.Remove(tmpIndexPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return Snapshot{}, err
	}
	env := []string{"GIT_INDEX_FILE=" + tmpIndexPath}
	if _, err := gitexec.WithEnv(ctx, path, env, "read-tree", snap.baseTree); err != nil {
		return Snapshot{}, err
	}
	parent := baseHead
	indexTree := snap.baseTree
	if len(stagedPaths) != 0 {
		lsArgs := append([]string{"--literal-pathspecs", "ls-files", "--stage", "-z", "--"}, stagedPaths...)
		stageOut, err := gitexec.WithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, lsArgs...)
		if err != nil {
			return Snapshot{}, err
		}
		present := make(map[string]struct{}, len(stagedPaths))
		var indexInfo strings.Builder
		for entry := range strings.SplitSeq(strings.TrimSuffix(stageOut, "\x00"), "\x00") {
			if entry == "" {
				continue
			}
			meta, rel, ok := strings.Cut(entry, "\t")
			if !ok {
				continue
			}
			fields := strings.Fields(meta)
			if len(fields) != 3 || fields[2] != "0" {
				continue
			}
			present[rel] = struct{}{}
			indexInfo.WriteString(entry)
			indexInfo.WriteByte('\x00')
		}
		if indexInfo.Len() != 0 {
			if _, err := gitexec.WithInput(ctx, path, env, true, indexInfo.String(), "update-index", "-z", "--index-info"); err != nil {
				return Snapshot{}, err
			}
		}
		var deleted []string
		for _, rel := range stagedPaths {
			if _, ok := present[rel]; !ok {
				deleted = append(deleted, rel)
			}
		}
		if len(deleted) != 0 {
			rmArgs := append([]string{"update-index", "--force-remove", "--"}, deleted...)
			if _, err := gitexec.WithEnv(ctx, path, env, rmArgs...); err != nil {
				return Snapshot{}, err
			}
		}
		treeOut, err := gitexec.WithEnv(ctx, path, env, "write-tree")
		if err != nil {
			return Snapshot{}, err
		}
		if stagedTree := strings.TrimSpace(treeOut); stagedTree != snap.baseTree {
			shadowsTree, shadowsCommit, err := captureDeletedShadowCommit(ctx, path)
			if err != nil {
				return Snapshot{}, err
			}
			snap.shadowsTree = shadowsTree
			snap.shadowsCommit = shadowsCommit
			snap.stagedTree = stagedTree
			commitOut, err := gitexec.Run(ctx, path, "-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "commit-tree", snap.stagedTree, "-p", parent, "-m", "detent temporary staged work")
			if err != nil {
				return Snapshot{}, err
			}
			snap.stagedCommit = strings.TrimSpace(commitOut)
			parent = snap.stagedCommit
			indexTree = snap.stagedTree
		}
	}
	if len(unstagedPaths) != 0 || len(unmergedExisting) != 0 || len(unmergedDeleted) != 0 {
		if len(unstagedPaths) != 0 {
			addArgs := append([]string{"--literal-pathspecs", "add", "-u", "--"}, unstagedPaths...)
			if _, err := gitexec.WithEnv(ctx, path, env, addArgs...); err != nil {
				return Snapshot{}, err
			}
		}
		if len(unmergedExisting) != 0 {
			addArgs := append([]string{"--literal-pathspecs", "add", "--force", "--"}, unmergedExisting...)
			if _, err := gitexec.WithEnv(ctx, path, env, addArgs...); err != nil {
				return Snapshot{}, err
			}
		}
		if len(unmergedDeleted) != 0 {
			rmArgs := append([]string{"update-index", "--force-remove", "--"}, unmergedDeleted...)
			if _, err := gitexec.WithEnv(ctx, path, env, rmArgs...); err != nil {
				return Snapshot{}, err
			}
		}
		treeOut, err := gitexec.WithEnv(ctx, path, env, "write-tree")
		if err != nil {
			return Snapshot{}, err
		}
		unstagedTree := strings.TrimSpace(treeOut)
		if unstagedTree != indexTree {
			snap.unstagedTree = unstagedTree
			commitOut, err := gitexec.Run(ctx, path, "-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "commit-tree", snap.unstagedTree, "-p", parent, "-m", "detent temporary unstaged work")
			if err != nil {
				return Snapshot{}, err
			}
			snap.unstagedCommit = strings.TrimSpace(commitOut)
		}
		if len(unmergedExisting) != 0 || len(unmergedDeleted) != 0 {
			indexByPath, err := listTreeEntriesForPaths(ctx, path, indexTree, unmerged)
			if err != nil {
				return Snapshot{}, err
			}
			if len(unmergedExisting) != 0 {
				worktreeByPath, err := listTreeEntriesForPaths(ctx, path, unstagedTree, unmergedExisting)
				if err != nil {
					return Snapshot{}, err
				}
				var matchingBase []treeEntry
				for _, rel := range unmergedExisting {
					wtEntry, wtOK := worktreeByPath[rel]
					idxEntry, idxOK := indexByPath[rel]
					if wtOK && idxOK && wtEntry.mode == idxEntry.mode && wtEntry.oid == idxEntry.oid {
						matchingBase = append(matchingBase, wtEntry)
					}
				}
				if len(matchingBase) != 0 {
					uTree, uCommit, err := commitEntriesTree(ctx, path, matchingBase, "detent temporary unmerged work")
					if err != nil {
						return Snapshot{}, err
					}
					snap.unmergedTree = uTree
					snap.unmergedCommit = uCommit
				}
			}
			if len(unmergedDeleted) != 0 {
				var deletedAbsent []string
				for _, rel := range unmergedDeleted {
					if _, idxOK := indexByPath[rel]; !idxOK {
						deletedAbsent = append(deletedAbsent, rel)
					}
				}
				if len(deletedAbsent) != 0 {
					emptyOIDOut, err := gitexec.WithInput(ctx, path, nil, true, "", "hash-object", "-w", "--stdin")
					if err != nil {
						return Snapshot{}, err
					}
					emptyOID := strings.TrimSpace(emptyOIDOut)
					entries := make([]treeEntry, 0, len(deletedAbsent))
					for _, rel := range deletedAbsent {
						entries = append(entries, treeEntry{mode: "100644", oid: emptyOID, path: rel})
					}
					dTree, dCommit, err := commitEntriesTree(ctx, path, entries, "detent temporary unmerged deleted work")
					if err != nil {
						return Snapshot{}, err
					}
					snap.unmergedDeletedTree = dTree
					snap.unmergedDeletedCommit = dCommit
				}
			}
		}
	}
	return snap, nil
}

func PersistPending(ctx context.Context, path string, snap *Snapshot) error {
	var msg strings.Builder
	msg.WriteString("detent pending rework snapshot\n")
	msg.WriteString("orig_head " + snap.origHead + "\n")
	args := []string{"-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "commit-tree", snap.origTree, "-p", snap.origHead}
	if snap.fromPausedRebase() {
		msg.WriteString("base_head " + snap.baseHead + "\n")
		args = append(args, "-p", snap.baseHead)
	}
	if snap.stagedCommit != "" {
		msg.WriteString("staged_commit " + snap.stagedCommit + "\n")
		args = append(args, "-p", snap.stagedCommit)
	}
	if snap.unstagedCommit != "" {
		msg.WriteString("unstaged_commit " + snap.unstagedCommit + "\n")
		args = append(args, "-p", snap.unstagedCommit)
	}
	if snap.unmergedCommit != "" {
		msg.WriteString("unmerged_commit " + snap.unmergedCommit + "\n")
		args = append(args, "-p", snap.unmergedCommit)
	}
	if snap.unmergedDeletedCommit != "" {
		msg.WriteString("unmerged_deleted_commit " + snap.unmergedDeletedCommit + "\n")
		args = append(args, "-p", snap.unmergedDeletedCommit)
	}
	if snap.shadowsCommit != "" {
		msg.WriteString("shadows_commit " + snap.shadowsCommit + "\n")
		args = append(args, "-p", snap.shadowsCommit)
	}
	if snap.untrackedCommit != "" {
		msg.WriteString("untracked_commit " + snap.untrackedCommit + "\n")
		args = append(args, "-p", snap.untrackedCommit)
	}
	args = append(args, "-m", msg.String())
	pendingOut, err := gitexec.Run(ctx, path, args...)
	if err != nil {
		return fmt.Errorf("record pending rework snapshot commit: %w", err)
	}
	pendingCommit := strings.TrimSpace(pendingOut)
	if _, err := gitexec.Run(ctx, path, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--no-deref", PendingRef, pendingCommit); err != nil {
		return fmt.Errorf("record pending rework snapshot ref: %w", err)
	}
	snap.persisted = true
	return nil
}

func ClearPending(ctx context.Context, path string) error {
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, err := gitexec.Run(clearCtx, path, "-c", "core.hooksPath="+os.DevNull, "update-ref", "-d", PendingRef); err != nil {
		return fmt.Errorf("clear pending rework snapshot ref: %w", err)
	}
	return nil
}

func LoadPending(ctx context.Context, path string) (Snapshot, bool, error) {
	out, err := gitexec.Run(ctx, path, "rev-parse", "--verify", "--quiet", PendingRef+"^{commit}")
	if err != nil {
		var commandErr *gitexec.CommandError
		if errors.As(err, &commandErr) && commandErr.ExitCode == 1 {
			return Snapshot{}, false, nil
		}
		return Snapshot{}, false, err
	}
	pendingCommit := strings.TrimSpace(out)
	if !gitexec.ValidHead(pendingCommit) {
		return Snapshot{}, false, nil
	}
	msg, err := gitexec.Run(ctx, path, "log", "-1", "--format=%B", pendingCommit)
	if err != nil {
		return Snapshot{}, false, err
	}
	snap := Snapshot{persisted: true}
	for line := range strings.SplitSeq(msg, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || !gitexec.ValidHead(fields[1]) {
			continue
		}
		switch fields[0] {
		case "orig_head":
			snap.origHead = fields[1]
		case "base_head":
			snap.baseHead = fields[1]
		case "staged_commit":
			snap.stagedCommit = fields[1]
		case "unstaged_commit":
			snap.unstagedCommit = fields[1]
		case "unmerged_commit":
			snap.unmergedCommit = fields[1]
		case "unmerged_deleted_commit":
			snap.unmergedDeletedCommit = fields[1]
		case "shadows_commit":
			snap.shadowsCommit = fields[1]
		case "untracked_commit":
			snap.untrackedCommit = fields[1]
		}
	}
	if !gitexec.ValidHead(snap.origHead) || !snap.HasPending() {
		return Snapshot{}, false, errors.New("pending rework snapshot metadata is incomplete")
	}
	resolveTree := func(commit string) (string, error) {
		if commit == "" {
			return "", nil
		}
		treeOut, err := gitexec.Run(ctx, path, "rev-parse", "--verify", commit+"^{tree}")
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(treeOut), nil
	}
	if snap.origTree, err = resolveTree(snap.origHead); err != nil {
		return Snapshot{}, false, err
	}
	if snap.baseHead != "" {
		if snap.baseTree, err = resolveTree(snap.baseHead); err != nil {
			return Snapshot{}, false, err
		}
	}
	if snap.stagedTree, err = resolveTree(snap.stagedCommit); err != nil {
		return Snapshot{}, false, err
	}
	if snap.unstagedTree, err = resolveTree(snap.unstagedCommit); err != nil {
		return Snapshot{}, false, err
	}
	if snap.unmergedTree, err = resolveTree(snap.unmergedCommit); err != nil {
		return Snapshot{}, false, err
	}
	if snap.unmergedDeletedTree, err = resolveTree(snap.unmergedDeletedCommit); err != nil {
		return Snapshot{}, false, err
	}
	if snap.shadowsTree, err = resolveTree(snap.shadowsCommit); err != nil {
		return Snapshot{}, false, err
	}
	if snap.untrackedTree, err = resolveTree(snap.untrackedCommit); err != nil {
		return Snapshot{}, false, err
	}
	return snap, true, nil
}

func captureDeletedShadowCommit(ctx context.Context, path string) (shadowsTree, shadowsCommit string, retErr error) {
	deleted, err := gitexec.WithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--cached", "--no-renames", "--diff-filter=D", "--ignore-submodules=none", "--name-only", "-z")
	if err != nil || deleted == "" {
		return "", "", err
	}
	var shadowPaths []string
	for rel := range strings.SplitSeq(strings.TrimSuffix(deleted, "\x00"), "\x00") {
		if rel == "" {
			continue
		}
		fullPath := filepath.Join(path, filepath.FromSlash(rel))
		info, err := os.Lstat(fullPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", "", fmt.Errorf("%w: staged deletion %s conflicts with working tree path: %w", ErrDirtyWorktree, rel, err)
		}
		if info.Mode()&os.ModeSymlink == 0 && !info.Mode().IsRegular() {
			return "", "", fmt.Errorf("%w: staged deletion %s is shadowed by non-regular working tree entry", ErrDirtyWorktree, rel)
		}
		shadowPaths = append(shadowPaths, rel)
	}
	if len(shadowPaths) == 0 {
		return "", "", nil
	}
	tmpIndexFile, err := os.CreateTemp("", "detent-rework-shadow-index-*")
	if err != nil {
		return "", "", err
	}
	tmpIndexPath := tmpIndexFile.Name()
	defer func() {
		if removeErr := os.Remove(tmpIndexPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			retErr = errors.Join(retErr, removeErr)
			shadowsTree, shadowsCommit = "", ""
		}
	}()
	if err := tmpIndexFile.Close(); err != nil {
		return "", "", err
	}
	if err := os.Remove(tmpIndexPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	env := []string{"GIT_INDEX_FILE=" + tmpIndexPath}
	addArgs := append([]string{"--literal-pathspecs", "add", "--force", "--"}, shadowPaths...)
	if _, err := gitexec.WithEnv(ctx, path, env, addArgs...); err != nil {
		return "", "", err
	}
	treeOut, err := gitexec.WithEnv(ctx, path, env, "write-tree")
	if err != nil {
		return "", "", err
	}
	shadowsTree = strings.TrimSpace(treeOut)
	commitOut, err := gitexec.Run(ctx, path, "-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "commit-tree", shadowsTree, "-m", "detent temporary shadow work")
	if err != nil {
		return "", "", err
	}
	shadowsCommit = strings.TrimSpace(commitOut)
	return shadowsTree, shadowsCommit, nil
}

func restoreDeletedShadowTree(ctx context.Context, path, shadowsTree string) (retErr error) {
	if shadowsTree == "" {
		return nil
	}
	tmpIndexFile, err := os.CreateTemp("", "detent-rework-shadow-restore-*")
	if err != nil {
		return err
	}
	tmpIndexPath := tmpIndexFile.Name()
	defer func() {
		if removeErr := os.Remove(tmpIndexPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			retErr = errors.Join(retErr, removeErr)
		}
	}()
	if err := tmpIndexFile.Close(); err != nil {
		return err
	}
	if err := os.Remove(tmpIndexPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	env := []string{"GIT_INDEX_FILE=" + tmpIndexPath}
	if _, err := gitexec.WithEnv(ctx, path, env, "read-tree", shadowsTree); err != nil {
		return err
	}
	if _, err := gitexec.WithEnv(ctx, path, env, "checkout-index", "--all", "--force"); err != nil {
		return err
	}
	return nil
}

func validateUntrackedPathForCapture(fullPath, rel string) error {
	info, err := os.Lstat(fullPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		dirEntries, err := os.ReadDir(fullPath)
		if err != nil {
			return err
		}
		for _, de := range dirEntries {
			if de.Name() == ".git" {
				return fmt.Errorf("%w: untracked collision path %s contains embedded git repository", ErrDirtyWorktree, rel)
			}
			if err := validateUntrackedPathForCapture(filepath.Join(fullPath, de.Name()), rel+"/"+de.Name()); err != nil {
				return err
			}
		}
		return nil
	}
	if info.Mode()&os.ModeSymlink == 0 && !info.Mode().IsRegular() {
		return fmt.Errorf("%w: untracked collision path %s has unsupported file mode", ErrDirtyWorktree, rel)
	}
	return nil
}

func collectUntrackedEntries(ctx context.Context, path, rel, fullPath string, seen map[string]struct{}, entries *[]treeEntry) error {
	info, err := os.Lstat(fullPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		dirEntries, err := os.ReadDir(fullPath)
		if err != nil {
			return err
		}
		for _, de := range dirEntries {
			if de.Name() == ".git" {
				return fmt.Errorf("%w: untracked collision path %s contains embedded git repository", ErrDirtyWorktree, rel)
			}
			if err := collectUntrackedEntries(ctx, path, rel+"/"+de.Name(), filepath.Join(fullPath, de.Name()), seen, entries); err != nil {
				return err
			}
		}
		return nil
	}
	if _, dup := seen[rel]; dup {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(fullPath)
		if err != nil {
			return err
		}
		oidOut, err := gitexec.WithInput(ctx, path, nil, true, target, "hash-object", "-w", "--stdin")
		if err != nil {
			return err
		}
		seen[rel] = struct{}{}
		*entries = append(*entries, treeEntry{mode: "120000", oid: strings.TrimSpace(oidOut), path: rel})
		return nil
	}
	if info.Mode().IsRegular() {
		oidOut, err := gitexec.Run(ctx, path, "hash-object", "-w", "--no-filters", "--", fullPath)
		if err != nil {
			return err
		}
		mode := "100644"
		if info.Mode().Perm()&0o111 != 0 {
			mode = "100755"
		}
		seen[rel] = struct{}{}
		*entries = append(*entries, treeEntry{mode: mode, oid: strings.TrimSpace(oidOut), path: rel})
		return nil
	}
	return fmt.Errorf("%w: untracked collision path %s has unsupported file mode", ErrDirtyWorktree, rel)
}

func captureUntrackedCommit(ctx context.Context, path string, paths []string) (string, string, error) {
	if len(paths) == 0 {
		return "", "", nil
	}
	seen := make(map[string]struct{}, len(paths))
	var entries []treeEntry
	for _, rel := range paths {
		cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSuffix(rel, "/"))))
		if cleaned == "" || cleaned == "." {
			continue
		}
		fullPath, err := safeWorktreePath(path, cleaned)
		if err != nil {
			return "", "", err
		}
		ok, err := hasRealDirAncestors(path, cleaned)
		if err != nil {
			return "", "", err
		}
		if !ok {
			continue
		}
		if err := collectUntrackedEntries(ctx, path, cleaned, fullPath, seen, &entries); err != nil {
			return "", "", err
		}
	}
	if len(entries) == 0 {
		return "", "", nil
	}
	return commitEntriesTree(ctx, path, entries, "detent temporary untracked work")
}

func safeWorktreePath(root, rel string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(rel))
	if cleaned == "" || cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid worktree path %q", rel)
	}
	return filepath.Join(root, cleaned), nil
}

func hasRealDirAncestors(root, rel string) (bool, error) {
	cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
	for idx := strings.IndexByte(cleaned, '/'); idx > 0; {
		dir := cleaned[:idx]
		ancPath, err := safeWorktreePath(root, dir)
		if err != nil {
			return false, err
		}
		info, statErr := os.Lstat(ancPath)
		if errors.Is(statErr, os.ErrNotExist) {
			return false, nil
		}
		if statErr != nil {
			return false, statErr
		}
		if !info.IsDir() {
			return false, nil
		}
		next := strings.IndexByte(cleaned[idx+1:], '/')
		if next < 0 {
			break
		}
		idx += 1 + next
	}
	return true, nil
}

func RemoveUntracked(ctx context.Context, path string, snap Snapshot, extraPaths []string) error {
	cleanRoot := filepath.Clean(path)
	if snap.untrackedTree != "" {
		entries, err := listTreeEntries(ctx, path, snap.untrackedTree)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			fullPath, err := safeWorktreePath(cleanRoot, entry.path)
			if err != nil {
				return err
			}
			ok, err := hasRealDirAncestors(cleanRoot, entry.path)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			info, statErr := os.Lstat(fullPath)
			if errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			if statErr != nil {
				return statErr
			}
			if info.IsDir() {
				continue
			}
			if err := os.Remove(fullPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			for dir := filepath.Dir(fullPath); dir != cleanRoot && strings.HasPrefix(dir, cleanRoot+string(filepath.Separator)); dir = filepath.Dir(dir) {
				if err := os.Remove(dir); err != nil {
					break
				}
			}
		}
	}
	for _, rel := range extraPaths {
		if rel == "" {
			continue
		}
		fullPath, err := safeWorktreePath(cleanRoot, rel)
		if err != nil {
			return err
		}
		ok, err := hasRealDirAncestors(cleanRoot, rel)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := validateUntrackedPathForCapture(fullPath, rel); err != nil {
			return err
		}
		if err := os.RemoveAll(fullPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

type treeEntry struct {
	mode string
	oid  string
	path string
}

func listTreeEntriesForPaths(ctx context.Context, path, tree string, paths []string) (map[string]treeEntry, error) {
	if tree == "" || len(paths) == 0 {
		return map[string]treeEntry{}, nil
	}
	args := make([]string, 0, 6+len(paths))
	args = append(args, "--literal-pathspecs", "ls-tree", "-r", "-z", tree, "--")
	args = append(args, paths...)
	out, err := gitexec.Run(ctx, path, args...)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return map[string]treeEntry{}, nil
	}
	entries := make(map[string]treeEntry, len(paths))
	for rec := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		if rec == "" {
			continue
		}
		meta, rel, ok := strings.Cut(rec, "\t")
		if !ok || rel == "" {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			continue
		}
		entries[rel] = treeEntry{mode: fields[0], oid: fields[2], path: rel}
	}
	return entries, nil
}

func commitEntriesTree(ctx context.Context, path string, entries []treeEntry, message string) (tree, commit string, retErr error) {
	tmpIndexFile, err := os.CreateTemp("", "detent-rework-unmerged-index-*")
	if err != nil {
		return "", "", err
	}
	tmpIndexPath := tmpIndexFile.Name()
	defer func() {
		if removeErr := os.Remove(tmpIndexPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			retErr = errors.Join(retErr, removeErr)
			tree, commit = "", ""
		}
	}()
	if err := tmpIndexFile.Close(); err != nil {
		return "", "", err
	}
	if err := os.Remove(tmpIndexPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	var indexInfo strings.Builder
	for _, entry := range entries {
		indexInfo.WriteString(entry.mode + " " + entry.oid + " 0\t" + entry.path + "\x00")
	}
	env := []string{"GIT_INDEX_FILE=" + tmpIndexPath}
	if _, err := gitexec.WithInput(ctx, path, env, true, indexInfo.String(), "update-index", "-z", "--index-info"); err != nil {
		return "", "", err
	}
	treeOut, err := gitexec.WithEnv(ctx, path, env, "write-tree")
	if err != nil {
		return "", "", err
	}
	tree = strings.TrimSpace(treeOut)
	commitOut, err := gitexec.Run(ctx, path, "-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "commit-tree", tree, "-m", message)
	if err != nil {
		return "", "", err
	}
	return tree, strings.TrimSpace(commitOut), nil
}

func listTreeEntries(ctx context.Context, path, tree string) ([]treeEntry, error) {
	out, err := gitexec.Run(ctx, path, "ls-tree", "-r", "-z", tree)
	if err != nil || out == "" {
		return nil, err
	}
	var entries []treeEntry
	for rec := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		if rec == "" {
			continue
		}
		meta, rel, ok := strings.Cut(rec, "\t")
		if !ok || rel == "" {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			continue
		}
		entries = append(entries, treeEntry{mode: fields[0], oid: fields[2], path: rel})
	}
	return entries, nil
}

type indexStageEntry struct {
	mode  string
	oid   string
	stage int
}

func readAllIndexStages(ctx context.Context, path string) (map[string][]indexStageEntry, map[string][]string, error) {
	out, err := gitexec.WithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, nil, err
	}
	entries := make(map[string][]indexStageEntry)
	dirEntries := make(map[string][]string)
	seenDirChild := make(map[string]struct{})
	for rec := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		if rec == "" {
			continue
		}
		meta, rel, ok := strings.Cut(rec, "\t")
		if !ok || rel == "" {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			continue
		}
		var stage int
		switch fields[2] {
		case "0":
			stage = 0
		case "1":
			stage = 1
		case "2":
			stage = 2
		case "3":
			stage = 3
		default:
			continue
		}
		entries[rel] = append(entries[rel], indexStageEntry{mode: fields[0], oid: fields[1], stage: stage})
		for dir := rel; ; {
			slash := strings.LastIndexByte(dir, '/')
			if slash <= 0 {
				break
			}
			dir = dir[:slash]
			key := dir + "\x00" + rel
			if _, ok := seenDirChild[key]; !ok {
				seenDirChild[key] = struct{}{}
				dirEntries[dir] = append(dirEntries[dir], rel)
			}
		}
	}
	return entries, dirEntries, nil
}

func findAncestorCollision(path, relPath string, indexEntries map[string][]indexStageEntry) (string, error) {
	for idx := strings.IndexByte(relPath, '/'); idx > 0; {
		dir := relPath[:idx]
		if _, ok := indexEntries[dir]; ok {
			return dir, nil
		}
		ancPath, err := safeWorktreePath(path, dir)
		if err != nil {
			return "", err
		}
		info, statErr := os.Lstat(ancPath)
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return "", statErr
		}
		if statErr == nil && !info.IsDir() {
			return dir, nil
		}
		next := strings.IndexByte(relPath[idx+1:], '/')
		if next < 0 {
			break
		}
		idx += 1 + next
	}
	return "", nil
}

func clearNonDirAncestors(path, relPath string) error {
	for idx := strings.IndexByte(relPath, '/'); idx > 0; {
		dir := relPath[:idx]
		ancPath, err := safeWorktreePath(path, dir)
		if err != nil {
			return err
		}
		info, statErr := os.Lstat(ancPath)
		if errors.Is(statErr, os.ErrNotExist) {
			break
		}
		if statErr != nil {
			return statErr
		}
		if !info.IsDir() {
			if rmErr := os.Remove(ancPath); rmErr != nil {
				return rmErr
			}
			break
		}
		next := strings.IndexByte(relPath[idx+1:], '/')
		if next < 0 {
			break
		}
		idx += 1 + next
	}
	return nil
}

func writeTreeEntryToWorktree(ctx context.Context, path string, entry treeEntry) error {
	fullPath, err := safeWorktreePath(path, entry.path)
	if err != nil {
		return err
	}
	if err := clearNonDirAncestors(path, entry.path); err != nil {
		return err
	}
	data, err := readGitBlob(ctx, path, entry.oid)
	if err != nil {
		return err
	}
	if entry.mode == "120000" {
		return writeWorktreeSymlink(fullPath, string(data))
	}
	return writeWorktreeBlob(fullPath, entry.mode, data)
}

func restoreUntrackedTree(ctx context.Context, path, untrackedTree string) error {
	if untrackedTree == "" {
		return nil
	}
	entries, err := listTreeEntries(ctx, path, untrackedTree)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := writeTreeEntryToWorktree(ctx, path, entry); err != nil {
			return err
		}
	}
	return nil
}

func worktreeMatchesEntry(ctx context.Context, path string, entry treeEntry) (bool, error) {
	fullPath, err := safeWorktreePath(path, entry.path)
	if err != nil {
		return false, err
	}
	info, err := os.Lstat(fullPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	expected, err := readGitBlob(ctx, path, entry.oid)
	if err != nil {
		return false, err
	}
	if entry.mode == "120000" {
		if info.Mode()&os.ModeSymlink == 0 {
			return false, nil
		}
		target, err := os.Readlink(fullPath)
		if err != nil {
			return false, err
		}
		return target == string(expected), nil
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	actual, err := os.ReadFile(fullPath)
	if err != nil {
		return false, err
	}
	return bytes.Equal(actual, expected), nil
}

func replayUntrackedTree(ctx context.Context, path, untrackedTree string) ([]string, error) {
	if untrackedTree == "" {
		return nil, nil
	}
	entries, err := listTreeEntries(ctx, path, untrackedTree)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	indexEntries, indexDirEntries, err := readAllIndexStages(ctx, path)
	if err != nil {
		return nil, err
	}
	zeroOID := strings.Repeat("0", 40)
	var indexInfo strings.Builder
	markedUnmerged := make(map[string]struct{})
	markStage2 := func(rel string) {
		if _, ok := markedUnmerged[rel]; ok {
			return
		}
		stages := indexEntries[rel]
		if len(stages) == 1 && stages[0].stage == 0 {
			indexInfo.WriteString("0 " + zeroOID + "\t" + rel + "\x00")
			indexInfo.WriteString(stages[0].mode + " " + stages[0].oid + " 2\t" + rel + "\x00")
			markedUnmerged[rel] = struct{}{}
		}
	}
	markStage2And3 := func(rel, uMode, uOID string) {
		if _, ok := markedUnmerged[rel]; ok {
			return
		}
		stages := indexEntries[rel]
		if len(stages) == 1 && stages[0].stage == 0 {
			indexInfo.WriteString("0 " + zeroOID + "\t" + rel + "\x00")
			indexInfo.WriteString(stages[0].mode + " " + stages[0].oid + " 2\t" + rel + "\x00")
			indexInfo.WriteString(uMode + " " + uOID + " 3\t" + rel + "\x00")
			markedUnmerged[rel] = struct{}{}
		}
	}
	conflictSet := make(map[string]struct{})
	for _, entry := range entries {
		if stages, exact := indexEntries[entry.path]; exact {
			if len(stages) == 1 && stages[0].stage == 0 && stages[0].mode == entry.mode {
				if stages[0].oid == entry.oid {
					if err := writeTreeEntryToWorktree(ctx, path, entry); err != nil {
						return nil, err
					}
					continue
				}
				same, eqErr := worktreeMatchesEntry(ctx, path, entry)
				if eqErr != nil {
					return nil, eqErr
				}
				if same {
					continue
				}
			}
			markStage2And3(entry.path, entry.mode, entry.oid)
			if err := writeTreeEntryToWorktree(ctx, path, entry); err != nil {
				return nil, err
			}
			conflictSet[entry.path] = struct{}{}
			continue
		}
		ancestorCollided := ""
		for idx := strings.IndexByte(entry.path, '/'); idx > 0; {
			dir := entry.path[:idx]
			if _, ok := indexEntries[dir]; ok {
				ancestorCollided = dir
				break
			}
			next := strings.IndexByte(entry.path[idx+1:], '/')
			if next < 0 {
				break
			}
			idx += 1 + next
		}
		if ancestorCollided != "" {
			markStage2(ancestorCollided)
			if err := writeTreeEntryToWorktree(ctx, path, entry); err != nil {
				return nil, err
			}
			conflictSet[ancestorCollided] = struct{}{}
			continue
		}
		if children := indexDirEntries[entry.path]; len(children) != 0 {
			for _, child := range children {
				markStage2(child)
			}
			if err := clearNonDirAncestors(path, entry.path); err != nil {
				return nil, err
			}
			fullPath, err := safeWorktreePath(path, entry.path)
			if err != nil {
				return nil, err
			}
			if err := os.RemoveAll(fullPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			if err := writeTreeEntryToWorktree(ctx, path, entry); err != nil {
				return nil, err
			}
			conflictSet[entry.path] = struct{}{}
			continue
		}
		if err := writeTreeEntryToWorktree(ctx, path, entry); err != nil {
			return nil, err
		}
	}
	if indexInfo.Len() != 0 {
		if _, err := gitexec.WithInput(ctx, path, nil, true, indexInfo.String(), "update-index", "-z", "--index-info"); err != nil {
			return nil, err
		}
	}
	if len(conflictSet) == 0 {
		return nil, nil
	}
	conflicts := make([]string, 0, len(conflictSet))
	for p := range conflictSet {
		conflicts = append(conflicts, p)
	}
	slices.Sort(conflicts)
	return conflicts, nil
}

func Restore(ctx context.Context, path string, snap Snapshot) error {
	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, err := gitexec.Run(restoreCtx, path, "-c", "core.hooksPath="+os.DevNull, "reset", "--hard", snap.origHead); err != nil {
		return err
	}
	if snap.fromPausedRebase() {
		if _, err := ReplayOntoPausedRebase(restoreCtx, path, snap); err != nil {
			return err
		}
		return nil
	}
	if snap.unstagedTree != "" {
		if _, err := gitexec.Run(restoreCtx, path, "read-tree", "--reset", "-u", snap.unstagedTree); err != nil {
			return err
		}
		targetIndex := snap.origTree
		if snap.stagedTree != "" {
			targetIndex = snap.stagedTree
		}
		if _, err := gitexec.Run(restoreCtx, path, "read-tree", targetIndex); err != nil {
			return err
		}
		if err := restoreDeletedShadowTree(restoreCtx, path, snap.shadowsTree); err != nil {
			return err
		}
	} else if snap.stagedTree != "" {
		if _, err := gitexec.Run(restoreCtx, path, "read-tree", "--reset", "-u", snap.stagedTree); err != nil {
			return err
		}
		if err := restoreDeletedShadowTree(restoreCtx, path, snap.shadowsTree); err != nil {
			return err
		}
	}
	if err := restoreUntrackedTree(restoreCtx, path, snap.untrackedTree); err != nil {
		return err
	}
	if snap.persisted {
		if err := ClearPending(restoreCtx, path); err != nil {
			return err
		}
	}
	return nil
}

func mergeConflictPaths(groups ...[]string) []string {
	set := make(map[string]struct{})
	for _, group := range groups {
		for _, p := range group {
			if p != "" {
				set[p] = struct{}{}
			}
		}
	}
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func Replay(ctx context.Context, path, _ string, snap Snapshot) ([]string, bool, error) {
	finishReplay := func(conflicts []string) ([]string, bool, error) {
		if snap.unmergedTree != "" {
			unmergedConflicts, err := replayUnmergedMatchingBase(ctx, path, snap.origTree, snap.unmergedTree, snap.fromPausedRebase())
			if err != nil {
				restoreErr := Restore(ctx, path, snap)
				return nil, false, errors.Join(err, restoreErr)
			}
			conflicts = mergeConflictPaths(conflicts, unmergedConflicts)
		}
		if snap.unmergedDeletedTree != "" {
			unmergedDelConflicts, err := replayUnmergedDeletedMatchingBase(ctx, path, snap.origTree, snap.unmergedDeletedTree)
			if err != nil {
				restoreErr := Restore(ctx, path, snap)
				return nil, false, errors.Join(err, restoreErr)
			}
			conflicts = mergeConflictPaths(conflicts, unmergedDelConflicts)
		}
		if err := restoreDeletedShadowTree(ctx, path, snap.shadowsTree); err != nil {
			restoreErr := Restore(ctx, path, snap)
			return nil, false, errors.Join(err, restoreErr)
		}
		untrackedConflicts, err := replayUntrackedTree(ctx, path, snap.untrackedTree)
		if err != nil {
			restoreErr := Restore(ctx, path, snap)
			return nil, false, errors.Join(err, restoreErr)
		}
		if snap.persisted {
			if err := ClearPending(ctx, path); err != nil {
				return nil, false, err
			}
		}
		merged := mergeConflictPaths(conflicts, untrackedConflicts)
		if len(merged) != 0 {
			return merged, true, nil
		}
		return nil, false, nil
	}
	if snap.stagedCommit != "" {
		if _, err := gitexec.Run(ctx, path, "-c", "core.hooksPath="+os.DevNull, "-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "cherry-pick", "--no-commit", snap.stagedCommit); err != nil {
			conflicts, cErr := conflictPaths(ctx, path)
			if cErr != nil {
				restoreErr := Restore(ctx, path, snap)
				return nil, false, errors.Join(err, cErr, restoreErr)
			}
			if len(conflicts) == 0 {
				restoreErr := Restore(ctx, path, snap)
				return nil, false, errors.Join(err, restoreErr)
			}
			if snap.unstagedCommit == "" {
				return finishReplay(conflicts)
			}
			unstagedConflicts, applyErr := applyTreeDiffOntoWorktree(ctx, path, snap.stagedTree, snap.unstagedTree, false, false, true)
			if applyErr != nil {
				restoreErr := Restore(ctx, path, snap)
				return nil, false, errors.Join(applyErr, restoreErr)
			}
			return finishReplay(mergeConflictPaths(conflicts, unstagedConflicts))
		}
	}
	if snap.unstagedCommit != "" {
		if snap.stagedCommit != "" {
			unstagedConflicts, applyErr := applyTreeDiffOntoWorktree(ctx, path, snap.stagedTree, snap.unstagedTree, false, false, true)
			if applyErr != nil {
				restoreErr := Restore(ctx, path, snap)
				return nil, false, errors.Join(applyErr, restoreErr)
			}
			if len(unstagedConflicts) != 0 {
				return finishReplay(unstagedConflicts)
			}
		} else {
			indexTreeOut, err := gitexec.Run(ctx, path, "write-tree")
			if err != nil {
				restoreErr := Restore(ctx, path, snap)
				return nil, false, errors.Join(err, restoreErr)
			}
			indexTree := strings.TrimSpace(indexTreeOut)
			if _, err := gitexec.Run(ctx, path, "-c", "core.hooksPath="+os.DevNull, "-c", "user.name=Detent", "-c", "user.email=detent@local", "-c", "commit.gpgsign=false", "cherry-pick", "--no-commit", snap.unstagedCommit); err != nil {
				conflicts, cErr := conflictPaths(ctx, path)
				if cErr != nil {
					restoreErr := Restore(ctx, path, snap)
					return nil, false, errors.Join(err, cErr, restoreErr)
				}
				if len(conflicts) != 0 {
					return finishReplay(conflicts)
				}
				restoreErr := Restore(ctx, path, snap)
				return nil, false, errors.Join(err, restoreErr)
			}
			if _, err := gitexec.Run(ctx, path, "read-tree", indexTree); err != nil {
				restoreErr := Restore(ctx, path, snap)
				return nil, false, errors.Join(err, restoreErr)
			}
		}
	}
	return finishReplay(nil)
}

func ReplayOntoPausedRebase(ctx context.Context, path string, snap Snapshot) ([]string, error) {
	conflictSet := make(map[string]struct{})
	addConflicts := func(paths []string) {
		for _, p := range paths {
			if p != "" {
				conflictSet[p] = struct{}{}
			}
		}
	}
	baseTree := snap.diffBaseTree()
	if snap.stagedCommit != "" {
		conflicts, err := applyTreeDiffOntoWorktree(ctx, path, baseTree, snap.stagedTree, true, snap.fromPausedRebase(), false)
		if err != nil {
			return nil, err
		}
		addConflicts(conflicts)
		baseTree = snap.stagedTree
	}
	if snap.unstagedCommit != "" {
		conflicts, err := applyTreeDiffOntoWorktree(ctx, path, baseTree, snap.unstagedTree, false, snap.fromPausedRebase(), false)
		if err != nil {
			return nil, err
		}
		addConflicts(conflicts)
	}
	if snap.unmergedTree != "" {
		conflicts, err := replayUnmergedMatchingBase(ctx, path, snap.origTree, snap.unmergedTree, snap.fromPausedRebase())
		if err != nil {
			return nil, err
		}
		addConflicts(conflicts)
	}
	if snap.unmergedDeletedTree != "" {
		conflicts, err := replayUnmergedDeletedMatchingBase(ctx, path, snap.origTree, snap.unmergedDeletedTree)
		if err != nil {
			return nil, err
		}
		addConflicts(conflicts)
	}
	if err := restoreDeletedShadowTree(ctx, path, snap.shadowsTree); err != nil {
		return nil, err
	}
	untrackedConflicts, err := replayUntrackedTree(ctx, path, snap.untrackedTree)
	if err != nil {
		return nil, err
	}
	addConflicts(untrackedConflicts)
	if snap.persisted {
		if err := ClearPending(ctx, path); err != nil {
			return nil, err
		}
	}
	unmerged, err := conflictPaths(ctx, path)
	if err != nil {
		return nil, err
	}
	addConflicts(unmerged)
	if len(conflictSet) == 0 {
		return nil, nil
	}
	conflicts := make([]string, 0, len(conflictSet))
	for p := range conflictSet {
		conflicts = append(conflicts, p)
	}
	slices.Sort(conflicts)
	return conflicts, nil
}

func replayUnmergedMatchingBase(ctx context.Context, path, origTree, unmergedTree string, fromPausedRebase bool) ([]string, error) {
	entries, err := listTreeEntries(ctx, path, unmergedTree)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	unmerged, err := conflictPaths(ctx, path)
	if err != nil {
		return nil, err
	}
	unmergedSet := make(map[string]struct{}, len(unmerged))
	for _, p := range unmerged {
		unmergedSet[p] = struct{}{}
	}
	var cleanPaths []string
	for _, entry := range entries {
		if _, isUnmerged := unmergedSet[entry.path]; !isUnmerged {
			cleanPaths = append(cleanPaths, entry.path)
		}
	}
	var origByPath map[string]treeEntry
	var indexEntries map[string][]indexStageEntry
	var indexDirEntries map[string][]string
	if len(cleanPaths) != 0 {
		if origTree != "" {
			origByPath, err = listTreeEntriesForPaths(ctx, path, origTree, cleanPaths)
			if err != nil {
				return nil, err
			}
		}
		indexEntries, indexDirEntries, err = readAllIndexStages(ctx, path)
		if err != nil {
			return nil, err
		}
	}
	markStage2 := func(rel string) error {
		stages := indexEntries[rel]
		if len(stages) != 1 || stages[0].stage != 0 {
			return nil
		}
		if err := markPathUnmerged(ctx, path, rel, "", "", stages[0].mode, stages[0].oid, "", ""); err != nil {
			return err
		}
		indexEntries[rel] = []indexStageEntry{{mode: stages[0].mode, oid: stages[0].oid, stage: 2}}
		return nil
	}
	var conflicts []string
	for _, entry := range entries {
		fullPath, err := safeWorktreePath(path, entry.path)
		if err != nil {
			return nil, err
		}
		if _, isUnmerged := unmergedSet[entry.path]; !isUnmerged {
			entryConflicts, err := replayUnmergedEntryOntoCleanWorktree(ctx, path, fullPath, entry, origByPath, indexEntries, indexDirEntries, markStage2)
			if err != nil {
				return nil, err
			}
			conflicts = append(conflicts, entryConflicts...)
			continue
		}
		if entry.mode == "120000" {
			theirs, err := readGitBlob(ctx, path, entry.oid)
			if err != nil {
				return nil, err
			}
			if err := writeWorktreeSymlink(fullPath, string(theirs)); err != nil {
				return nil, err
			}
			conflicts = append(conflicts, entry.path)
			continue
		}
		stages, err := readIndexStageEntries(ctx, path, entry.path)
		if err != nil {
			return nil, err
		}
		ours, err := readGitBlob(ctx, path, stages[2].oid)
		if err != nil {
			return nil, err
		}
		theirs, err := readGitBlob(ctx, path, entry.oid)
		if err != nil {
			return nil, err
		}
		baseOID := stages[1].oid
		if fromPausedRebase {
			baseOID = entry.oid
		}
		baseBytes, err := readGitBlob(ctx, path, baseOID)
		if err != nil {
			return nil, err
		}
		merged, conflicted, binary, err := mergeFileThreeWay(ctx, path, ours, baseBytes, theirs)
		if err != nil {
			return nil, err
		}
		writeMode := effectiveWorktreeMode(fullPath, entry.mode, entry.mode)
		if err := writeWorktreeBlob(fullPath, writeMode, merged); err != nil {
			return nil, err
		}
		if binary {
			if err := markPathUnmerged(ctx, path, entry.path, stages[1].mode, stages[1].oid, stages[2].mode, stages[2].oid, entry.mode, entry.oid); err != nil {
				return nil, err
			}
		}
		if conflicted {
			conflicts = append(conflicts, entry.path)
		}
	}
	return conflicts, nil
}

func replayUnmergedEntryOntoCleanWorktree(
	ctx context.Context,
	path, fullPath string,
	entry treeEntry,
	origByPath map[string]treeEntry,
	indexEntries map[string][]indexStageEntry,
	indexDirEntries map[string][]string,
	markStage2 func(string) error,
) ([]string, error) {
	origEntry, hasOrig := origByPath[entry.path]
	theirs, err := readGitBlob(ctx, path, entry.oid)
	if err != nil {
		return nil, err
	}
	ancestorCollided, err := findAncestorCollision(path, entry.path, indexEntries)
	if err != nil {
		return nil, err
	}
	if ancestorCollided != "" {
		if err := markStage2(ancestorCollided); err != nil {
			return nil, err
		}
		if err := clearNonDirAncestors(path, entry.path); err != nil {
			return nil, err
		}
		if entry.mode == "120000" {
			if err := writeWorktreeSymlink(fullPath, string(theirs)); err != nil {
				return nil, err
			}
		} else if err := writeWorktreeBlob(fullPath, entry.mode, theirs); err != nil {
			return nil, err
		}
		if err := markPathUnmerged(ctx, path, entry.path, origEntry.mode, origEntry.oid, "", "", entry.mode, entry.oid); err != nil {
			return nil, err
		}
		return []string{ancestorCollided, entry.path}, nil
	}
	if children := indexDirEntries[entry.path]; len(children) != 0 {
		for _, child := range children {
			if err := markStage2(child); err != nil {
				return nil, err
			}
		}
		if err := os.RemoveAll(fullPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if entry.mode == "120000" {
			if err := writeWorktreeSymlink(fullPath, string(theirs)); err != nil {
				return nil, err
			}
		} else if err := writeWorktreeBlob(fullPath, entry.mode, theirs); err != nil {
			return nil, err
		}
		if err := markPathUnmerged(ctx, path, entry.path, origEntry.mode, origEntry.oid, "", "", entry.mode, entry.oid); err != nil {
			return nil, err
		}
		return []string{entry.path}, nil
	}
	stages, err := readIndexStageEntries(ctx, path, entry.path)
	if err != nil {
		return nil, err
	}
	if entry.mode == "120000" {
		if fi, statErr := os.Lstat(fullPath); statErr == nil && fi.Mode()&os.ModeSymlink != 0 {
			if target, linkErr := os.Readlink(fullPath); linkErr == nil && target == string(theirs) {
				return nil, nil
			}
		}
		if (!hasOrig && stages[0].oid == "") || (hasOrig && stages[0].mode == origEntry.mode && stages[0].oid == origEntry.oid) {
			if err := writeWorktreeSymlink(fullPath, string(theirs)); err != nil {
				return nil, err
			}
			return nil, nil
		}
		if err := markPathUnmerged(ctx, path, entry.path, origEntry.mode, origEntry.oid, stages[0].mode, stages[0].oid, entry.mode, entry.oid); err != nil {
			return nil, err
		}
		if err := writeWorktreeSymlink(fullPath, string(theirs)); err != nil {
			return nil, err
		}
		return []string{entry.path}, nil
	}
	if fi, statErr := os.Lstat(fullPath); statErr == nil && fi.Mode()&os.ModeSymlink != 0 {
		if hasOrig && stages[0].mode == origEntry.mode && stages[0].oid == origEntry.oid {
			if err := writeWorktreeBlob(fullPath, entry.mode, theirs); err != nil {
				return nil, err
			}
			return nil, nil
		}
		if err := markPathUnmerged(ctx, path, entry.path, origEntry.mode, origEntry.oid, stages[0].mode, stages[0].oid, entry.mode, entry.oid); err != nil {
			return nil, err
		}
		if err := writeWorktreeBlob(fullPath, entry.mode, theirs); err != nil {
			return nil, err
		}
		return []string{entry.path}, nil
	}
	ours, readErr := os.ReadFile(fullPath)
	if errors.Is(readErr, os.ErrNotExist) {
		if !hasOrig {
			if err := writeWorktreeBlob(fullPath, entry.mode, theirs); err != nil {
				return nil, err
			}
			return nil, nil
		}
		if err := markPathUnmerged(ctx, path, entry.path, origEntry.mode, origEntry.oid, "", "", entry.mode, entry.oid); err != nil {
			return nil, err
		}
		if err := writeWorktreeBlob(fullPath, entry.mode, theirs); err != nil {
			return nil, err
		}
		return []string{entry.path}, nil
	}
	if readErr != nil {
		return nil, readErr
	}
	if bytes.Equal(ours, theirs) {
		if entry.mode != stages[0].mode && hasOrig && stages[0].mode == origEntry.mode && stages[0].oid == origEntry.oid {
			if err := writeWorktreeBlob(fullPath, entry.mode, theirs); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	var baseBytes []byte
	if hasOrig && origEntry.mode != "120000" {
		baseBytes, err = readGitBlob(ctx, path, origEntry.oid)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(ours, baseBytes) {
			writeMode := effectiveWorktreeMode(fullPath, origEntry.mode, entry.mode)
			if err := writeWorktreeBlob(fullPath, writeMode, theirs); err != nil {
				return nil, err
			}
			return nil, nil
		}
	}
	merged, conflicted, _, err := mergeFileThreeWay(ctx, path, ours, baseBytes, theirs)
	if err != nil {
		return nil, err
	}
	writeMode := entry.mode
	if hasOrig {
		writeMode = effectiveWorktreeMode(fullPath, origEntry.mode, entry.mode)
	}
	if err := writeWorktreeBlob(fullPath, writeMode, merged); err != nil {
		return nil, err
	}
	if conflicted {
		if err := markPathUnmerged(ctx, path, entry.path, origEntry.mode, origEntry.oid, stages[0].mode, stages[0].oid, entry.mode, entry.oid); err != nil {
			return nil, err
		}
		return []string{entry.path}, nil
	}
	return nil, nil
}

func replayUnmergedDeletedMatchingBase(ctx context.Context, path, origTree, deletedTree string) ([]string, error) {
	entries, err := listTreeEntries(ctx, path, deletedTree)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	unmerged, err := conflictPaths(ctx, path)
	if err != nil {
		return nil, err
	}
	unmergedSet := make(map[string]struct{}, len(unmerged))
	for _, p := range unmerged {
		unmergedSet[p] = struct{}{}
	}
	var cleanPaths []string
	for _, entry := range entries {
		if _, isUnmerged := unmergedSet[entry.path]; !isUnmerged {
			cleanPaths = append(cleanPaths, entry.path)
		}
	}
	var origByPath map[string]treeEntry
	if len(cleanPaths) != 0 && origTree != "" {
		origByPath, err = listTreeEntriesForPaths(ctx, path, origTree, cleanPaths)
		if err != nil {
			return nil, err
		}
	}
	var conflicts []string
	for _, entry := range entries {
		fullPath, err := safeWorktreePath(path, entry.path)
		if err != nil {
			return nil, err
		}
		if _, isUnmerged := unmergedSet[entry.path]; isUnmerged {
			if removeErr := os.Remove(fullPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				return nil, removeErr
			}
			conflicts = append(conflicts, entry.path)
			continue
		}
		stages, err := readIndexStageEntries(ctx, path, entry.path)
		if err != nil {
			return nil, err
		}
		origEntry, hasOrig := origByPath[entry.path]
		if stages[0].oid != "" && (!hasOrig || stages[0].oid != origEntry.oid) {
			if err := markPathUnmerged(ctx, path, entry.path, origEntry.mode, origEntry.oid, stages[0].mode, stages[0].oid, "", ""); err != nil {
				return nil, err
			}
			conflicts = append(conflicts, entry.path)
			continue
		}
		if removeErr := os.Remove(fullPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return nil, removeErr
		}
	}
	return conflicts, nil
}

func applyTreeDiffOntoWorktree(ctx context.Context, path, fromTree, toTree string, stageInIndex, fromPausedRebase, markUnmergedOnConflict bool) ([]string, error) {
	diffOut, err := gitexec.Run(ctx, path, "diff-tree", "-r", "--no-renames", "--raw", "-z", fromTree, toTree)
	if err != nil || diffOut == "" {
		return nil, err
	}
	unmerged, err := conflictPaths(ctx, path)
	if err != nil {
		return nil, err
	}
	unmergedSet := make(map[string]struct{}, len(unmerged))
	for _, p := range unmerged {
		unmergedSet[p] = struct{}{}
	}
	indexEntries, indexDirEntries, err := readAllIndexStages(ctx, path)
	if err != nil {
		return nil, err
	}
	markStage2 := func(rel string) error {
		stages := indexEntries[rel]
		if len(stages) != 1 || stages[0].stage != 0 {
			return nil
		}
		if err := markPathUnmerged(ctx, path, rel, "", "", stages[0].mode, stages[0].oid, "", ""); err != nil {
			return err
		}
		indexEntries[rel] = []indexStageEntry{{mode: stages[0].mode, oid: stages[0].oid, stage: 2}}
		return nil
	}
	parts := strings.Split(strings.TrimSuffix(diffOut, "\x00"), "\x00")
	var conflicts []string
	for i := 0; i+1 < len(parts); i += 2 {
		meta := strings.TrimPrefix(parts[i], ":")
		fields := strings.Fields(meta)
		if len(fields) != 5 {
			continue
		}
		oldMode, newMode, oldOID, newOID, status := fields[0], fields[1], fields[2], fields[3], fields[4]
		relPath := parts[i+1]
		if relPath == "" {
			continue
		}
		fullPath, err := safeWorktreePath(path, relPath)
		if err != nil {
			return nil, err
		}
		ancestorCollided, err := findAncestorCollision(path, relPath, indexEntries)
		if err != nil {
			return nil, err
		}
		if ancestorCollided != "" {
			if err := markStage2(ancestorCollided); err != nil {
				return nil, err
			}
			if status == "D" {
				conflicts = append(conflicts, ancestorCollided)
				continue
			}
			if err := clearNonDirAncestors(path, relPath); err != nil {
				return nil, err
			}
			theirs, err := readGitBlob(ctx, path, newOID)
			if err != nil {
				return nil, err
			}
			if newMode == "120000" {
				if err := writeWorktreeSymlink(fullPath, string(theirs)); err != nil {
					return nil, err
				}
			} else if err := writeWorktreeBlob(fullPath, newMode, theirs); err != nil {
				return nil, err
			}
			if err := markPathUnmerged(ctx, path, relPath, oldMode, oldOID, "", "", newMode, newOID); err != nil {
				return nil, err
			}
			conflicts = append(conflicts, ancestorCollided, relPath)
			continue
		}
		if children := indexDirEntries[relPath]; len(children) != 0 {
			for _, child := range children {
				if err := markStage2(child); err != nil {
					return nil, err
				}
			}
			if status == "D" {
				conflicts = append(conflicts, relPath)
				continue
			}
			if err := os.RemoveAll(fullPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			theirs, err := readGitBlob(ctx, path, newOID)
			if err != nil {
				return nil, err
			}
			if newMode == "120000" {
				if err := writeWorktreeSymlink(fullPath, string(theirs)); err != nil {
					return nil, err
				}
			} else if err := writeWorktreeBlob(fullPath, newMode, theirs); err != nil {
				return nil, err
			}
			if err := markPathUnmerged(ctx, path, relPath, oldMode, oldOID, "", "", newMode, newOID); err != nil {
				return nil, err
			}
			conflicts = append(conflicts, relPath)
			continue
		}
		if _, isUnmerged := unmergedSet[relPath]; isUnmerged {
			if status == "D" {
				if removeErr := os.Remove(fullPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
					return nil, removeErr
				}
				conflicts = append(conflicts, relPath)
				continue
			}
			if newMode == "120000" {
				theirs, err := readGitBlob(ctx, path, newOID)
				if err != nil {
					return nil, err
				}
				if err := writeWorktreeSymlink(fullPath, string(theirs)); err != nil {
					return nil, err
				}
				conflicts = append(conflicts, relPath)
				continue
			}
			if oldMode == "120000" {
				theirs, err := readGitBlob(ctx, path, newOID)
				if err != nil {
					return nil, err
				}
				if err := writeWorktreeBlob(fullPath, newMode, theirs); err != nil {
					return nil, err
				}
				conflicts = append(conflicts, relPath)
				continue
			}
			stages, err := readIndexStageEntries(ctx, path, relPath)
			if err != nil {
				return nil, err
			}
			ours, err := readGitBlob(ctx, path, stages[2].oid)
			if err != nil {
				return nil, err
			}
			theirs, err := readGitBlob(ctx, path, newOID)
			if err != nil {
				return nil, err
			}
			baseOID := stages[1].oid
			if fromPausedRebase {
				baseOID = oldOID
			}
			baseBytes, err := readGitBlob(ctx, path, baseOID)
			if err != nil {
				return nil, err
			}
			merged, conflicted, binary, err := mergeFileThreeWay(ctx, path, ours, baseBytes, theirs)
			if err != nil {
				return nil, err
			}
			writeMode := effectiveWorktreeMode(fullPath, oldMode, newMode)
			if err := writeWorktreeBlob(fullPath, writeMode, merged); err != nil {
				return nil, err
			}
			if binary {
				if err := markPathUnmerged(ctx, path, relPath, stages[1].mode, stages[1].oid, stages[2].mode, stages[2].oid, newMode, newOID); err != nil {
					return nil, err
				}
			}
			if conflicted {
				conflicts = append(conflicts, relPath)
			} else if stageInIndex {
				if _, err := gitexec.Run(ctx, path, "--literal-pathspecs", "add", "--force", "--", relPath); err != nil {
					return nil, err
				}
			}
			continue
		}
		switch status {
		case "D":
			stages, err := readIndexStageEntries(ctx, path, relPath)
			if err != nil {
				return nil, err
			}
			if stages[0].oid != "" && stages[0].oid != oldOID {
				if markUnmergedOnConflict {
					if err := markPathUnmerged(ctx, path, relPath, oldMode, oldOID, stages[0].mode, stages[0].oid, "", ""); err != nil {
						return nil, err
					}
				}
				conflicts = append(conflicts, relPath)
				continue
			}
			if removeErr := os.Remove(fullPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				return nil, removeErr
			}
			if stageInIndex && stages[0].oid != "" {
				if _, err := gitexec.Run(ctx, path, "update-index", "--force-remove", "--", relPath); err != nil {
					return nil, err
				}
			}
		case "A":
			theirs, err := readGitBlob(ctx, path, newOID)
			if err != nil {
				return nil, err
			}
			if newMode == "120000" {
				if err := writeWorktreeSymlink(fullPath, string(theirs)); err != nil {
					return nil, err
				}
				if stageInIndex {
					if _, err := gitexec.Run(ctx, path, "--literal-pathspecs", "add", "--force", "--", relPath); err != nil {
						return nil, err
					}
				}
				continue
			}
			if fi, statErr := os.Lstat(fullPath); statErr == nil && fi.Mode()&os.ModeSymlink != 0 {
				var oursMode, oursOID string
				for _, st := range indexEntries[relPath] {
					if st.stage == 0 || st.stage == 2 {
						oursMode, oursOID = st.mode, st.oid
						break
					}
				}
				if err := markPathUnmerged(ctx, path, relPath, "", "", oursMode, oursOID, newMode, newOID); err != nil {
					return nil, err
				}
				if err := writeWorktreeBlob(fullPath, newMode, theirs); err != nil {
					return nil, err
				}
				conflicts = append(conflicts, relPath)
				continue
			}
			ours, readErr := os.ReadFile(fullPath)
			if errors.Is(readErr, os.ErrNotExist) {
				if err := writeWorktreeBlob(fullPath, newMode, theirs); err != nil {
					return nil, err
				}
				if stageInIndex {
					if _, err := gitexec.Run(ctx, path, "--literal-pathspecs", "add", "--force", "--", relPath); err != nil {
						return nil, err
					}
				}
				continue
			}
			if readErr != nil {
				return nil, readErr
			}
			if bytes.Equal(ours, theirs) {
				if stageInIndex {
					if _, err := gitexec.Run(ctx, path, "--literal-pathspecs", "add", "--force", "--", relPath); err != nil {
						return nil, err
					}
				}
				continue
			}
			merged, conflicted, binary, err := mergeFileThreeWay(ctx, path, ours, nil, theirs)
			if err != nil {
				return nil, err
			}
			if err := writeWorktreeBlob(fullPath, newMode, merged); err != nil {
				return nil, err
			}
			if conflicted {
				if markUnmergedOnConflict || binary {
					stages, sErr := readIndexStageEntries(ctx, path, relPath)
					if sErr != nil {
						return nil, sErr
					}
					if err := markPathUnmerged(ctx, path, relPath, "", "", stages[0].mode, stages[0].oid, newMode, newOID); err != nil {
						return nil, err
					}
				}
				conflicts = append(conflicts, relPath)
			} else if stageInIndex {
				if _, err := gitexec.Run(ctx, path, "--literal-pathspecs", "add", "--force", "--", relPath); err != nil {
					return nil, err
				}
			}
		default:
			theirs, err := readGitBlob(ctx, path, newOID)
			if err != nil {
				return nil, err
			}
			if newMode == "120000" {
				if err := writeWorktreeSymlink(fullPath, string(theirs)); err != nil {
					return nil, err
				}
				if stageInIndex {
					if _, err := gitexec.Run(ctx, path, "--literal-pathspecs", "add", "--force", "--", relPath); err != nil {
						return nil, err
					}
				}
				continue
			}
			baseBytes, err := readGitBlob(ctx, path, oldOID)
			if err != nil {
				return nil, err
			}
			if fi, statErr := os.Lstat(fullPath); statErr == nil && fi.Mode()&os.ModeSymlink != 0 {
				var oursMode, oursOID string
				for _, st := range indexEntries[relPath] {
					if st.stage == 0 || st.stage == 2 {
						oursMode, oursOID = st.mode, st.oid
						break
					}
				}
				if err := markPathUnmerged(ctx, path, relPath, oldMode, oldOID, oursMode, oursOID, newMode, newOID); err != nil {
					return nil, err
				}
				if err := writeWorktreeBlob(fullPath, newMode, theirs); err != nil {
					return nil, err
				}
				conflicts = append(conflicts, relPath)
				continue
			}
			ours, readErr := os.ReadFile(fullPath)
			if errors.Is(readErr, os.ErrNotExist) {
				if err := writeWorktreeBlob(fullPath, newMode, theirs); err != nil {
					return nil, err
				}
				if stageInIndex {
					if _, err := gitexec.Run(ctx, path, "--literal-pathspecs", "add", "--force", "--", relPath); err != nil {
						return nil, err
					}
				}
				continue
			}
			if readErr != nil {
				return nil, readErr
			}
			if bytes.Equal(ours, theirs) && oldMode == newMode {
				if stageInIndex {
					if _, err := gitexec.Run(ctx, path, "--literal-pathspecs", "add", "--force", "--", relPath); err != nil {
						return nil, err
					}
				}
				continue
			}
			if bytes.Equal(ours, baseBytes) {
				writeMode := effectiveWorktreeMode(fullPath, oldMode, newMode)
				if err := writeWorktreeBlob(fullPath, writeMode, theirs); err != nil {
					return nil, err
				}
				if stageInIndex {
					if _, err := gitexec.Run(ctx, path, "--literal-pathspecs", "add", "--force", "--", relPath); err != nil {
						return nil, err
					}
				}
				continue
			}
			merged, conflicted, binary, err := mergeFileThreeWay(ctx, path, ours, baseBytes, theirs)
			if err != nil {
				return nil, err
			}
			writeMode := effectiveWorktreeMode(fullPath, oldMode, newMode)
			if err := writeWorktreeBlob(fullPath, writeMode, merged); err != nil {
				return nil, err
			}
			if conflicted {
				if markUnmergedOnConflict || binary {
					stages, sErr := readIndexStageEntries(ctx, path, relPath)
					if sErr != nil {
						return nil, sErr
					}
					if err := markPathUnmerged(ctx, path, relPath, oldMode, oldOID, stages[0].mode, stages[0].oid, newMode, newOID); err != nil {
						return nil, err
					}
				}
				conflicts = append(conflicts, relPath)
			} else if stageInIndex {
				if _, err := gitexec.Run(ctx, path, "--literal-pathspecs", "add", "--force", "--", relPath); err != nil {
					return nil, err
				}
			}
		}
	}
	return conflicts, nil
}

func conflictPaths(ctx context.Context, path string) ([]string, error) {
	output, err := gitexec.WithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return nil, err
	}
	if output == "" {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(output, "\x00"), "\x00"), nil
}

func readIndexStageEntries(ctx context.Context, path, relPath string) (map[int]indexStageEntry, error) {
	out, err := gitexec.WithEnv(ctx, path, []string{"GIT_OPTIONAL_LOCKS=0"}, "--literal-pathspecs", "ls-files", "--stage", "-z", "--", relPath)
	if err != nil {
		return nil, err
	}
	stages := make(map[int]indexStageEntry)
	for entry := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		meta, _, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 {
			continue
		}
		switch fields[2] {
		case "0":
			stages[0] = indexStageEntry{mode: fields[0], oid: fields[1], stage: 0}
		case "1":
			stages[1] = indexStageEntry{mode: fields[0], oid: fields[1], stage: 1}
		case "2":
			stages[2] = indexStageEntry{mode: fields[0], oid: fields[1], stage: 2}
		case "3":
			stages[3] = indexStageEntry{mode: fields[0], oid: fields[1], stage: 3}
		}
	}
	return stages, nil
}

func markPathUnmerged(ctx context.Context, path, relPath, mode1, oid1, mode2, oid2, mode3, oid3 string) error {
	zeroOID := strings.Repeat("0", 40)
	var indexInfo strings.Builder
	indexInfo.WriteString("0 " + zeroOID + "\t" + relPath + "\x00")
	if mode1 != "" && oid1 != "" && strings.Trim(oid1, "0") != "" {
		indexInfo.WriteString(mode1 + " " + oid1 + " 1\t" + relPath + "\x00")
	}
	if mode2 != "" && oid2 != "" && strings.Trim(oid2, "0") != "" {
		indexInfo.WriteString(mode2 + " " + oid2 + " 2\t" + relPath + "\x00")
	}
	if mode3 != "" && oid3 != "" && strings.Trim(oid3, "0") != "" {
		indexInfo.WriteString(mode3 + " " + oid3 + " 3\t" + relPath + "\x00")
	}
	_, err := gitexec.WithInput(ctx, path, nil, true, indexInfo.String(), "update-index", "-z", "--index-info")
	return err
}

func readGitBlob(ctx context.Context, path, oid string) ([]byte, error) {
	if oid == "" || strings.Trim(oid, "0") == "" {
		return nil, nil
	}
	out, err := gitexec.Run(ctx, path, "cat-file", "blob", oid)
	if err != nil {
		return nil, err
	}
	return []byte(out), nil
}

func effectiveWorktreeMode(fullPath, oldMode, newMode string) string {
	if oldMode != newMode || newMode == "120000" {
		return newMode
	}
	info, err := os.Lstat(fullPath)
	if err != nil || !info.Mode().IsRegular() {
		return newMode
	}
	if info.Mode().Perm()&0o111 != 0 {
		return "100755"
	}
	return "100644"
}

func writeWorktreeBlob(fullPath, mode string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return err
	}
	perm := os.FileMode(0o644)
	if mode == "100755" {
		perm = 0o755
	}
	if err := os.Remove(fullPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.WriteFile(fullPath, data, perm)
}

func writeWorktreeSymlink(fullPath, target string) error {
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return err
	}
	if err := os.Remove(fullPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Symlink(target, fullPath)
}

func isBinaryBlob(data []byte) bool {
	return bytes.IndexByte(data, 0) >= 0
}

func mergeFileThreeWay(ctx context.Context, path string, ours, base, theirs []byte) (merged []byte, conflicted, binary bool, err error) {
	if bytes.Equal(ours, theirs) {
		return ours, false, false, nil
	}
	if base != nil && bytes.Equal(ours, base) {
		return theirs, false, false, nil
	}
	if base != nil && bytes.Equal(theirs, base) {
		return ours, false, false, nil
	}
	if isBinaryBlob(ours) || isBinaryBlob(base) || isBinaryBlob(theirs) {
		return ours, true, true, nil
	}
	tmpDir, err := os.MkdirTemp("", "detent-rework-merge-*")
	if err != nil {
		return nil, false, false, err
	}
	defer func() {
		if removeErr := os.RemoveAll(tmpDir); removeErr != nil {
			err = errors.Join(err, removeErr)
		}
	}()
	oursPath := filepath.Join(tmpDir, "ours")
	basePath := filepath.Join(tmpDir, "base")
	theirsPath := filepath.Join(tmpDir, "theirs")
	if err := os.WriteFile(oursPath, ours, 0o600); err != nil {
		return nil, false, false, err
	}
	if err := os.WriteFile(basePath, base, 0o600); err != nil {
		return nil, false, false, err
	}
	if err := os.WriteFile(theirsPath, theirs, 0o600); err != nil {
		return nil, false, false, err
	}
	_, mergeErr := gitexec.Run(ctx, path, "merge-file", "-L", "HEAD", "-L", "base", "-L", "saved work", oursPath, basePath, theirsPath)
	if mergeErr != nil {
		var commandErr *gitexec.CommandError
		if errors.As(mergeErr, &commandErr) && commandErr.ExitCode == 255 && strings.Contains(commandErr.Output, "Cannot merge binary files") {
			return ours, true, true, nil
		}
		if !errors.As(mergeErr, &commandErr) || commandErr.ExitCode <= 0 || commandErr.ExitCode >= 128 {
			return nil, false, false, mergeErr
		}
		conflicted = true
	}
	merged, readErr := os.ReadFile(oursPath)
	if readErr != nil {
		return nil, false, false, readErr
	}
	return merged, conflicted, false, nil
}
