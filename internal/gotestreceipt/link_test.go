package gotestreceipt

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func writeTestExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInstallRetiresObsoleteWrapperLinks(t *testing.T) {
	dir := t.TempDir()
	binDir := t.TempDir()

	gen1 := writeTestExecutable(t, binDir, "worker-gen1")
	gen2 := writeTestExecutable(t, binDir, "worker-gen2")
	retired := writeTestExecutable(t, binDir, "worker-retired")

	retiredLink, err := Install(dir, retired)
	if err != nil {
		t.Fatalf("Install(retired) error = %v", err)
	}
	gen1Link, err := Install(dir, gen1)
	if err != nil {
		t.Fatalf("Install(gen1) error = %v", err)
	}

	if err := os.Remove(retired); err != nil {
		t.Fatal(err)
	}

	gen2Link, err := Install(dir, gen2)
	if err != nil {
		t.Fatalf("Install(gen2) error = %v", err)
	}

	if _, err := os.Lstat(retiredLink); !os.IsNotExist(err) {
		t.Fatalf("retired wrapper link %s still present after update (err=%v)", retiredLink, err)
	}
	if target, err := os.Readlink(gen1Link); err != nil || target != gen1 {
		t.Fatalf("gen1 wrapper link = (%q, %v), want (%q, nil)", target, err, gen1)
	}
	if target, err := os.Readlink(gen2Link); err != nil || target != gen2 {
		t.Fatalf("gen2 wrapper link = (%q, %v), want (%q, nil)", target, err, gen2)
	}

	retiredDir := filepath.Dir(retiredLink)
	if err := os.MkdirAll(retiredDir, 0o700); err != nil {
		t.Fatal(err)
	}
	interruptedRetired := stagedWrapperPath(retiredLink)
	if !isStagedWrapper(filepath.Base(interruptedRetired), wrapperFileName()) {
		t.Fatalf("stagedWrapperPath(%q) = %q not recognized as staged wrapper", retiredLink, interruptedRetired)
	}
	if err := os.Symlink(retired, interruptedRetired); err != nil {
		t.Fatal(err)
	}

	if _, err := Install(dir, gen2); err != nil {
		t.Fatalf("Install(gen2) restart error = %v", err)
	}
	if _, err := os.Lstat(interruptedRetired); !os.IsNotExist(err) {
		t.Fatalf("interrupted retired wrapper link %s still present after restart (err=%v)", interruptedRetired, err)
	}

	interruptedLive := stagedWrapperPath(gen2Link)
	if err := os.Symlink(gen2, interruptedLive); err != nil {
		t.Fatal(err)
	}
	stagedInfo, err := os.Lstat(interruptedLive)
	if err != nil {
		t.Fatal(err)
	}
	baseTime := stagedInfo.ModTime()

	var retirer wrapperRetirer
	defer retirer.Close()

	if _, err := retirer.install(dir, gen2, func() time.Time { return baseTime }, defaultRetireBudget, maxEntryDirEntries); err != nil {
		t.Fatalf("install(gen2, fresh) error = %v", err)
	}
	if _, err := os.Lstat(interruptedLive); err != nil {
		t.Fatalf("fresh in-flight staged symlink removed too early: %v", err)
	}

	agedTime := baseTime.Add(stagedGrace + time.Second)
	if _, err := retirer.install(dir, gen2, func() time.Time { return agedTime }, defaultRetireBudget, maxEntryDirEntries); err != nil {
		t.Fatalf("install(gen2, aged) error = %v", err)
	}
	if _, err := os.Lstat(interruptedLive); !os.IsNotExist(err) {
		t.Fatalf("aged interrupted staged symlink %s still present (err=%v)", interruptedLive, err)
	}
	if target, err := os.Readlink(gen1Link); err != nil || target != gen1 {
		t.Fatalf("gen1 wrapper link after restart = (%q, %v), want (%q, nil)", target, err, gen1)
	}
	if target, err := os.Readlink(gen2Link); err != nil || target != gen2 {
		t.Fatalf("gen2 wrapper link after restart = (%q, %v), want (%q, nil)", target, err, gen2)
	}
}

func TestInstallPreservesLiveRelativeSymlinkTargetAcrossDotDot(t *testing.T) {
	dir := t.TempDir()
	binDir := t.TempDir()
	otherDir := t.TempDir()
	childDir := filepath.Join(otherDir, "child")
	if err := os.MkdirAll(childDir, 0o700); err != nil {
		t.Fatal(err)
	}
	worker := writeTestExecutable(t, otherDir, "worker")
	workerInfo, err := os.Stat(worker)
	if err != nil {
		t.Fatal(err)
	}
	gen2 := writeTestExecutable(t, binDir, "worker-gen2")

	sep := string(os.PathSeparator)
	relTarget := "alias" + sep + ".." + sep + "worker"
	gen1Link, err := Install(dir, relTarget)
	if err != nil {
		t.Fatalf("Install(relTarget) error = %v", err)
	}
	aliasPath := filepath.Join(filepath.Dir(gen1Link), "alias")
	if err := os.Symlink(childDir, aliasPath); err != nil {
		t.Fatal(err)
	}

	beforeInfo, err := os.Stat(gen1Link)
	if err != nil {
		t.Fatalf("os.Stat(gen1Link) before update error = %v", err)
	}
	if !os.SameFile(workerInfo, beforeInfo) {
		t.Fatalf("gen1Link before update does not resolve to %s", worker)
	}

	gen2Link, err := Install(dir, gen2)
	if err != nil {
		t.Fatalf("Install(gen2) error = %v", err)
	}
	if target, err := os.Readlink(gen1Link); err != nil || target != relTarget {
		t.Fatalf("gen1 relative wrapper link after update = (%q, %v), want (%q, nil)", target, err, relTarget)
	}
	afterInfo, err := os.Stat(gen1Link)
	if err != nil {
		t.Fatalf("os.Stat(gen1Link) after update error = %v", err)
	}
	if !os.SameFile(workerInfo, afterInfo) {
		t.Fatalf("gen1Link after update does not resolve to %s", worker)
	}
	if target, err := os.Readlink(gen2Link); err != nil || target != gen2 {
		t.Fatalf("gen2 wrapper link = (%q, %v), want (%q, nil)", target, err, gen2)
	}

	if err := os.Remove(worker); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(dir, gen2); err != nil {
		t.Fatalf("Install(gen2) after retiring relative target error = %v", err)
	}
	if _, err := os.Lstat(gen1Link); !os.IsNotExist(err) {
		t.Fatalf("dangling relative wrapper link %s still present after target removal (err=%v)", gen1Link, err)
	}
	if _, err := os.Lstat(aliasPath); err != nil {
		t.Fatalf("unrelated alias symlink %s was removed: %v", aliasPath, err)
	}
}

func TestInstallFailsClosedOnOwnershipMismatchAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	binDir := t.TempDir()
	live := writeTestExecutable(t, binDir, "worker-live")
	name := wrapperFileName()

	victim := filepath.Join(binDir, "victim-file")
	if err := os.WriteFile(victim, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}
	replacedLiveKey := sum([]byte("original-replaced-live"))[:16]
	replacedLiveDir := filepath.Join(dir, replacedLiveKey)
	if err := os.MkdirAll(replacedLiveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	replacedLiveLink := filepath.Join(replacedLiveDir, name)
	if err := os.Symlink(victim, replacedLiveLink); err != nil {
		t.Fatal(err)
	}

	replacedDanglingKey := sum([]byte("original-replaced-dangling"))[:16]
	replacedDanglingDir := filepath.Join(dir, replacedDanglingKey)
	if err := os.MkdirAll(replacedDanglingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	replacedDanglingLink := filepath.Join(replacedDanglingDir, name)
	if err := os.Symlink(filepath.Join(binDir, "unrelated-missing"), replacedDanglingLink); err != nil {
		t.Fatal(err)
	}

	externalDir := t.TempDir()
	externalFile := filepath.Join(externalDir, "preserve.txt")
	if err := os.WriteFile(externalFile, []byte("external"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkedKeyDir := filepath.Join(dir, sum([]byte("symlinked-dir"))[:16])
	if err := os.Symlink(externalDir, symlinkedKeyDir); err != nil {
		t.Fatal(err)
	}

	regularFileKeyDir := filepath.Join(dir, sum([]byte("regular-file-entry"))[:16])
	if err := os.MkdirAll(regularFileKeyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	regularFile := filepath.Join(regularFileKeyDir, name)
	if err := os.WriteFile(regularFile, []byte("not-a-symlink"), 0o600); err != nil {
		t.Fatal(err)
	}

	mixedTarget := filepath.Join(binDir, "retired-mixed")
	mixedDir := filepath.Join(dir, sum([]byte(mixedTarget))[:16])
	if err := os.MkdirAll(mixedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mixedDanglingLink := filepath.Join(mixedDir, name)
	if err := os.Symlink(mixedTarget, mixedDanglingLink); err != nil {
		t.Fatal(err)
	}
	mixedLookalikeDangling := mixedDanglingLink + ".backup"
	if err := os.Symlink(mixedTarget, mixedLookalikeDangling); err != nil {
		t.Fatal(err)
	}
	mixedUnrelated := filepath.Join(mixedDir, "notes.txt")
	if err := os.WriteFile(mixedUnrelated, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	liveKeyDir := filepath.Join(dir, sum([]byte(live))[:16])
	if err := os.MkdirAll(liveKeyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	liveLookalikeBackup := filepath.Join(liveKeyDir, name+".backup")
	if err := os.Symlink(live, liveLookalikeBackup); err != nil {
		t.Fatal(err)
	}
	liveLookalikeInvalidBase32 := filepath.Join(liveKeyDir, name+".01234567890123456789012345")
	if err := os.Symlink(live, liveLookalikeInvalidBase32); err != nil {
		t.Fatal(err)
	}

	emptyHexDir := filepath.Join(dir, sum([]byte("empty-lookalike-dir"))[:16])
	if err := os.MkdirAll(emptyHexDir, 0o700); err != nil {
		t.Fatal(err)
	}

	nonKeyDir := filepath.Join(dir, "custom-dir")
	if err := os.MkdirAll(nonKeyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	nonKeyFile := filepath.Join(nonKeyDir, "keep.txt")
	if err := os.WriteFile(nonKeyFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	var retirer wrapperRetirer
	defer retirer.Close()

	agedNow := func() time.Time { return time.Now().Add(stagedGrace + time.Minute) }
	if _, err := retirer.install(dir, live, agedNow, defaultRetireBudget, maxEntryDirEntries); err != nil {
		t.Fatalf("install(live, aged) error = %v", err)
	}

	cases := []struct {
		name      string
		path      string
		wantExist bool
	}{
		{name: "victim file untouched", path: victim, wantExist: true},
		{name: "replaced live symlink kept on ownership mismatch", path: replacedLiveLink, wantExist: true},
		{name: "replaced dangling symlink kept on ownership mismatch", path: replacedDanglingLink, wantExist: true},
		{name: "symlinked key dir not followed or removed", path: symlinkedKeyDir, wantExist: true},
		{name: "external dir file untouched", path: externalFile, wantExist: true},
		{name: "regular file wrapper not removed", path: regularFile, wantExist: true},
		{name: "owned dangling link in mixed dir removed", path: mixedDanglingLink, wantExist: false},
		{name: "dangling lookalike suffix symlink preserved", path: mixedLookalikeDangling, wantExist: true},
		{name: "unrelated file in mixed dir preserved", path: mixedUnrelated, wantExist: true},
		{name: "aged live lookalike backup symlink preserved", path: liveLookalikeBackup, wantExist: true},
		{name: "aged live non-base32 26-char suffix symlink preserved", path: liveLookalikeInvalidBase32, wantExist: true},
		{name: "aged empty 16-hex directory without ownership evidence preserved", path: emptyHexDir, wantExist: true},
		{name: "non-key dir file preserved", path: nonKeyFile, wantExist: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := os.Lstat(tc.path)
			if tc.wantExist && err != nil {
				t.Fatalf("expected %s to exist, got err=%v", tc.path, err)
			}
			if !tc.wantExist && !os.IsNotExist(err) {
				t.Fatalf("expected %s to be removed, got err=%v", tc.path, err)
			}
		})
	}
}

type recordingDirReader struct {
	t        *testing.T
	path     string
	rootDir  string
	budget   int
	childCap int
	file     *os.File
	onRead   func(path string, count int)
}

func (r *recordingDirReader) Readdirnames(n int) ([]string, error) {
	limit := r.childCap
	if r.path == r.rootDir {
		limit = r.budget
	}
	if n <= 0 || n > limit {
		r.t.Fatalf("unbounded Readdirnames(%d) on %s (limit=%d)", n, r.path, limit)
	}
	names, err := r.file.Readdirnames(n)
	r.onRead(r.path, len(names))
	return names, err
}

func (r *recordingDirReader) Stat() (os.FileInfo, error) {
	return r.file.Stat()
}

func (r *recordingDirReader) Close() error {
	return r.file.Close()
}

func TestInstallBoundsPerPassRetirementBudget(t *testing.T) {
	dir := t.TempDir()
	binDir := t.TempDir()
	live := writeTestExecutable(t, binDir, "worker-live")
	liveGen1 := writeTestExecutable(t, binDir, "worker-gen1")
	name := wrapperFileName()

	const (
		retainedRootCount = 10
		totalDangling     = 6
		budget            = 3
		childBudget       = 3
	)

	retainedRootDirs := make([]string, 0, retainedRootCount)
	for i := range retainedRootCount {
		entryDir := filepath.Join(dir, fmt.Sprintf("00-keep-%02d", i))
		if err := os.MkdirAll(entryDir, 0o700); err != nil {
			t.Fatal(err)
		}
		retainedRootDirs = append(retainedRootDirs, entryDir)
	}

	var setupRetirer wrapperRetirer
	defer setupRetirer.Close()
	gen1Link, err := setupRetirer.install(dir, liveGen1, time.Now, budget, childBudget)
	if err != nil {
		t.Fatalf("install(liveGen1) error = %v", err)
	}

	danglingLinks := make([]string, 0, totalDangling)
	for i := range totalDangling {
		target := filepath.Join(binDir, fmt.Sprintf("retired-%d", i))
		entryDir := filepath.Join(dir, sum([]byte(target))[:16])
		if err := os.MkdirAll(entryDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(entryDir, name)
		if err := os.Symlink(target, linkPath); err != nil {
			t.Fatal(err)
		}
		danglingLinks = append(danglingLinks, linkPath)
	}

	liveDir := filepath.Join(dir, sum([]byte(live))[:16])
	if err := os.MkdirAll(liveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	retainedLiveChildren := make([]string, 0, childBudget+2)
	for i := range childBudget + 2 {
		keepFile := filepath.Join(liveDir, fmt.Sprintf("00-keep-%02d", i))
		if err := os.WriteFile(keepFile, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		retainedLiveChildren = append(retainedLiveChildren, keepFile)
	}
	liveStaged := stagedWrapperPath(filepath.Join(liveDir, name))
	if err := os.Symlink(live, liveStaged); err != nil {
		t.Fatal(err)
	}

	mixedTarget := filepath.Join(binDir, "retired-behind-children")
	mixedDir := filepath.Join(dir, sum([]byte(mixedTarget))[:16])
	if err := os.MkdirAll(mixedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	retainedMixedChildren := make([]string, 0, childBudget+2)
	for i := range childBudget + 2 {
		keepFile := filepath.Join(mixedDir, fmt.Sprintf("00-keep-%02d", i))
		if err := os.WriteFile(keepFile, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		retainedMixedChildren = append(retainedMixedChildren, keepFile)
	}
	mixedDanglingLink := filepath.Join(mixedDir, name)
	if err := os.Symlink(mixedTarget, mixedDanglingLink); err != nil {
		t.Fatal(err)
	}
	mixedStagedLink := stagedWrapperPath(mixedDanglingLink)
	if err := os.Symlink(mixedTarget, mixedStagedLink); err != nil {
		t.Fatal(err)
	}

	multiTarget := filepath.Join(binDir, "retired-multi-child")
	multiDir := filepath.Join(dir, sum([]byte(multiTarget))[:16])
	if err := os.MkdirAll(multiDir, 0o700); err != nil {
		t.Fatal(err)
	}
	multiLink := filepath.Join(multiDir, name)
	if err := os.Symlink(multiTarget, multiLink); err != nil {
		t.Fatal(err)
	}
	multiLinks := make([]string, 0, childBudget+2)
	multiLinks = append(multiLinks, multiLink)
	for range childBudget + 1 {
		staged := stagedWrapperPath(multiLink)
		if err := os.Symlink(multiTarget, staged); err != nil {
			t.Fatal(err)
		}
		multiLinks = append(multiLinks, staged)
	}

	countRemaining := func() int {
		remaining := 0
		for _, linkPath := range danglingLinks {
			if _, err := os.Lstat(linkPath); err == nil {
				remaining++
			}
		}
		return remaining
	}

	var (
		passRootReads  int
		passChildReads map[string]int
		totalRootReads int
		maxRootReads   int
		maxChildReads  int
	)
	retirer := wrapperRetirer{
		openDir: func(root *os.Root, path string) (dirReader, error) {
			f, err := root.Open(".")
			if err != nil {
				return nil, err
			}
			return &recordingDirReader{
				t:        t,
				path:     path,
				rootDir:  dir,
				budget:   budget,
				childCap: childBudget,
				file:     f,
				onRead: func(readPath string, count int) {
					if readPath == dir {
						passRootReads += count
						return
					}
					passChildReads[readPath] += count
				},
			}, nil
		},
	}
	defer retirer.Close()

	agedNow := func() time.Time { return time.Now().Add(stagedGrace + time.Minute) }

	var liveLink string
	prev := countRemaining()
	for pass := range 30 {
		passRootReads = 0
		passChildReads = make(map[string]int)
		link, err := retirer.install(dir, live, agedNow, budget, childBudget)
		if err != nil {
			t.Fatalf("install(pass=%d) error = %v", pass, err)
		}
		liveLink = link
		if passRootReads > budget {
			t.Fatalf("pass %d read %d root entries, exceeds budget %d", pass, passRootReads, budget)
		}
		totalRootReads += passRootReads
		if passRootReads > maxRootReads {
			maxRootReads = passRootReads
		}
		for readPath, count := range passChildReads {
			if count > childBudget {
				t.Fatalf("pass %d read %d child entries from %s, exceeds childBudget %d", pass, count, readPath, childBudget)
			}
			if count > maxChildReads {
				maxChildReads = count
			}
		}
		curr := countRemaining()
		if removed := prev - curr; removed > budget {
			t.Fatalf("pass %d removed %d dangling links, exceeds budget %d", pass, removed, budget)
		}
		if pass == 0 && curr == 0 {
			t.Fatalf("pass 0 retired all %d dangling links in a single pass with budget %d", totalDangling, budget)
		}
		prev = curr
	}

	if maxRootReads == 0 || totalRootReads <= budget {
		t.Fatalf("root directory reads = (max=%d, total=%d), want bounded multi-pass reads > %d", maxRootReads, totalRootReads, budget)
	}
	if maxChildReads == 0 || maxChildReads > childBudget {
		t.Fatalf("max child directory reads = %d, want in (0, %d]", maxChildReads, childBudget)
	}
	if got := countRemaining(); got != 0 {
		t.Fatalf("remaining dangling links after bounded passes = %d, want 0", got)
	}
	for _, retiredLink := range multiLinks {
		if _, err := os.Lstat(retiredLink); !os.IsNotExist(err) {
			t.Fatalf("multi-child retired link %s still present (err=%v)", retiredLink, err)
		}
	}
	if _, err := os.Lstat(liveStaged); !os.IsNotExist(err) {
		t.Fatalf("aged staged link behind retained children %s still present (err=%v)", liveStaged, err)
	}
	if _, err := os.Lstat(mixedDanglingLink); !os.IsNotExist(err) {
		t.Fatalf("dangling link behind retained children %s still present (err=%v)", mixedDanglingLink, err)
	}
	if _, err := os.Lstat(mixedStagedLink); !os.IsNotExist(err) {
		t.Fatalf("staged link behind retained children %s still present (err=%v)", mixedStagedLink, err)
	}

	for _, keep := range retainedRootDirs {
		if _, err := os.Lstat(keep); err != nil {
			t.Fatalf("retained root dir %s missing: %v", keep, err)
		}
	}
	for _, keep := range retainedLiveChildren {
		if _, err := os.Lstat(keep); err != nil {
			t.Fatalf("retained live child %s missing: %v", keep, err)
		}
	}
	for _, keep := range retainedMixedChildren {
		if _, err := os.Lstat(keep); err != nil {
			t.Fatalf("retained mixed child %s missing: %v", keep, err)
		}
	}
	if target, err := os.Readlink(gen1Link); err != nil || target != liveGen1 {
		t.Fatalf("gen1 wrapper link = (%q, %v), want (%q, nil)", target, err, liveGen1)
	}
	if target, err := os.Readlink(liveLink); err != nil || target != live {
		t.Fatalf("live wrapper link = (%q, %v), want (%q, nil)", target, err, live)
	}
}

type hookDirReader struct {
	file   *os.File
	onRead func()
}

func (h *hookDirReader) Readdirnames(n int) ([]string, error) {
	names, err := h.file.Readdirnames(n)
	if h.onRead != nil {
		h.onRead()
		h.onRead = nil
	}
	return names, err
}

func (h *hookDirReader) Stat() (os.FileInfo, error) {
	return h.file.Stat()
}

func (h *hookDirReader) Close() error {
	return h.file.Close()
}

func TestInstallPreservesReplacementEntriesOnDirectorySwap(t *testing.T) {
	name := wrapperFileName()

	t.Run("replacement directory and child before child deletion survive", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows prevents renaming an open directory handle")
		}
		dir := t.TempDir()
		binDir := t.TempDir()
		movedDir := filepath.Join(t.TempDir(), "moved-original")
		live := writeTestExecutable(t, binDir, "worker-live")

		retired := filepath.Join(binDir, "worker-retired")
		retiredKey := sum([]byte(retired))[:16]
		retiredDir := filepath.Join(dir, retiredKey)
		if err := os.MkdirAll(retiredDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(retired, filepath.Join(retiredDir, name)); err != nil {
			t.Fatal(err)
		}
		origInfo, err := os.Lstat(retiredDir)
		if err != nil {
			t.Fatal(err)
		}

		var (
			swapped         bool
			replacementInfo os.FileInfo
		)
		retirer := wrapperRetirer{
			openDir: func(root *os.Root, path string) (dirReader, error) {
				f, err := root.Open(".")
				if err != nil {
					return nil, err
				}
				if path != retiredDir || swapped {
					return f, nil
				}
				return &hookDirReader{
					file: f,
					onRead: func() {
						if err := os.Rename(retiredDir, movedDir); err != nil {
							t.Fatalf("rename original dir: %v", err)
						}
						if err := os.Mkdir(retiredDir, 0o700); err != nil {
							t.Fatalf("create replacement dir: %v", err)
						}
						if err := os.Symlink(retired, filepath.Join(retiredDir, name)); err != nil {
							t.Fatalf("create replacement child link: %v", err)
						}
						info, err := os.Lstat(retiredDir)
						if err != nil {
							t.Fatalf("lstat replacement dir: %v", err)
						}
						if os.SameFile(origInfo, info) {
							t.Fatalf("replacement dir unexpectedly reused original identity")
						}
						replacementInfo = info
						swapped = true
					},
				}, nil
			},
		}
		defer retirer.Close()

		if _, err := retirer.install(dir, live, time.Now, defaultRetireBudget, maxEntryDirEntries); err != nil {
			t.Fatalf("install(live) error = %v", err)
		}
		if !swapped {
			t.Fatal("expected directory swap during Readdirnames")
		}
		afterInfo, err := os.Lstat(retiredDir)
		if err != nil {
			t.Fatalf("replacement dir was deleted: %v", err)
		}
		if !os.SameFile(replacementInfo, afterInfo) {
			t.Fatal("directory at retired path does not match replacement identity")
		}
		if _, err := os.Lstat(filepath.Join(retiredDir, name)); err != nil {
			t.Fatalf("replacement child link was deleted: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(movedDir, name)); !os.IsNotExist(err) {
			t.Fatalf("expected original dir link in %s to be retired via pinned root, err=%v", movedDir, err)
		}
	})

	t.Run("replacement symlinked directory before child deletion survives", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows prevents renaming an open directory handle")
		}
		dir := t.TempDir()
		binDir := t.TempDir()
		movedDir := filepath.Join(t.TempDir(), "moved-original")
		externalDir := t.TempDir()
		live := writeTestExecutable(t, binDir, "worker-live")

		retired := filepath.Join(binDir, "worker-retired")
		retiredKey := sum([]byte(retired))[:16]
		retiredDir := filepath.Join(dir, retiredKey)
		if err := os.MkdirAll(retiredDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(retired, filepath.Join(retiredDir, name)); err != nil {
			t.Fatal(err)
		}
		externalLink := filepath.Join(externalDir, name)
		if err := os.Symlink(retired, externalLink); err != nil {
			t.Fatal(err)
		}

		var swapped bool
		retirer := wrapperRetirer{
			openDir: func(root *os.Root, path string) (dirReader, error) {
				f, err := root.Open(".")
				if err != nil {
					return nil, err
				}
				if path != retiredDir || swapped {
					return f, nil
				}
				return &hookDirReader{
					file: f,
					onRead: func() {
						if err := os.Rename(retiredDir, movedDir); err != nil {
							t.Fatalf("rename original dir: %v", err)
						}
						if err := os.Symlink(externalDir, retiredDir); err != nil {
							t.Fatalf("create replacement symlink: %v", err)
						}
						swapped = true
					},
				}, nil
			},
		}
		defer retirer.Close()

		if _, err := retirer.install(dir, live, time.Now, defaultRetireBudget, maxEntryDirEntries); err != nil {
			t.Fatalf("install(live) error = %v", err)
		}
		if !swapped {
			t.Fatal("expected symlink swap during Readdirnames")
		}
		if info, err := os.Lstat(retiredDir); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("replacement symlink %s was modified or removed (info=%v, err=%v)", retiredDir, info, err)
		}
		if _, err := os.Lstat(externalLink); err != nil {
			t.Fatalf("external target link %s was deleted through replacement symlink: %v", externalLink, err)
		}
	})

	t.Run("multi-pass replacement empty directory between passes survives", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows prevents renaming an open directory handle")
		}
		dir := t.TempDir()
		binDir := t.TempDir()
		movedDir := filepath.Join(t.TempDir(), "moved-original")
		live := writeTestExecutable(t, binDir, "worker-live")

		retired := filepath.Join(binDir, "worker-retired-multipass")
		retiredKey := sum([]byte(retired))[:16]
		retiredDir := filepath.Join(dir, retiredKey)
		if err := os.MkdirAll(retiredDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(retired, filepath.Join(retiredDir, name)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(retired, stagedWrapperPath(filepath.Join(retiredDir, name))); err != nil {
			t.Fatal(err)
		}
		origInfo, err := os.Lstat(retiredDir)
		if err != nil {
			t.Fatal(err)
		}

		var retirer wrapperRetirer
		defer retirer.Close()

		if _, err := retirer.install(dir, live, time.Now, defaultRetireBudget, 1); err != nil {
			t.Fatalf("pass 1 install(live) error = %v", err)
		}
		if retirer.entryScan.key != retiredKey {
			t.Fatalf("expected active multi-pass entryScan on %s, got %q", retiredKey, retirer.entryScan.key)
		}

		if err := os.Rename(retiredDir, movedDir); err != nil {
			t.Fatalf("rename original dir between passes: %v", err)
		}
		if err := os.Mkdir(retiredDir, 0o700); err != nil {
			t.Fatalf("create replacement empty dir: %v", err)
		}
		replacementInfo, err := os.Lstat(retiredDir)
		if err != nil {
			t.Fatalf("lstat replacement dir: %v", err)
		}
		if os.SameFile(origInfo, replacementInfo) {
			t.Fatal("replacement dir unexpectedly reused original identity")
		}

		if _, err := retirer.install(dir, live, time.Now, defaultRetireBudget, 1); err != nil {
			t.Fatalf("pass 2 install(live) error = %v", err)
		}
		afterInfo, err := os.Lstat(retiredDir)
		if err != nil {
			t.Fatalf("replacement empty dir was deleted on pass 2: %v", err)
		}
		if !os.SameFile(replacementInfo, afterInfo) {
			t.Fatal("directory at retired path does not match replacement identity")
		}
	})

	t.Run("replacement empty directory after final identity check survives", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows prevents renaming an open directory handle")
		}
		dir := t.TempDir()
		binDir := t.TempDir()
		movedDir := filepath.Join(t.TempDir(), "moved-original")
		live := writeTestExecutable(t, binDir, "worker-live")

		retired := filepath.Join(binDir, "worker-retired")
		retiredKey := sum([]byte(retired))[:16]
		retiredDir := filepath.Join(dir, retiredKey)
		if err := os.MkdirAll(retiredDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(retired, filepath.Join(retiredDir, name)); err != nil {
			t.Fatal(err)
		}
		origInfo, err := os.Lstat(retiredDir)
		if err != nil {
			t.Fatal(err)
		}

		var (
			swapped         bool
			replacementInfo os.FileInfo
		)
		retirer := wrapperRetirer{
			afterIdentityCheck: func(key string) {
				if key != retiredKey || swapped {
					return
				}
				if err := os.Rename(retiredDir, movedDir); err != nil {
					t.Fatalf("rename original dir: %v", err)
				}
				if err := os.Mkdir(retiredDir, 0o700); err != nil {
					t.Fatalf("create replacement empty dir: %v", err)
				}
				info, err := os.Lstat(retiredDir)
				if err != nil {
					t.Fatalf("lstat replacement dir: %v", err)
				}
				if os.SameFile(origInfo, info) {
					t.Fatalf("replacement dir unexpectedly reused original identity")
				}
				replacementInfo = info
				swapped = true
			},
		}
		defer retirer.Close()

		if _, err := retirer.install(dir, live, time.Now, defaultRetireBudget, maxEntryDirEntries); err != nil {
			t.Fatalf("install(live) error = %v", err)
		}
		if !swapped {
			t.Fatal("expected afterIdentityCheck hook to run")
		}
		afterInfo, err := os.Lstat(retiredDir)
		if err != nil {
			t.Fatalf("replacement empty dir was deleted: %v", err)
		}
		if !os.SameFile(replacementInfo, afterInfo) {
			t.Fatal("directory at retired path does not match replacement identity")
		}
		if _, err := os.Lstat(filepath.Join(movedDir, name)); !os.IsNotExist(err) {
			t.Fatalf("expected original dir link in %s to be retired via pinned root, err=%v", movedDir, err)
		}
	})

	t.Run("replacement symlink after final identity check survives", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows prevents renaming an open directory handle")
		}
		dir := t.TempDir()
		binDir := t.TempDir()
		movedDir := filepath.Join(t.TempDir(), "moved-original")
		externalDir := t.TempDir()
		externalFile := filepath.Join(externalDir, "keep")
		if err := os.WriteFile(externalFile, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		live := writeTestExecutable(t, binDir, "worker-live")

		retired := filepath.Join(binDir, "worker-retired")
		retiredKey := sum([]byte(retired))[:16]
		retiredDir := filepath.Join(dir, retiredKey)
		if err := os.MkdirAll(retiredDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(retired, filepath.Join(retiredDir, name)); err != nil {
			t.Fatal(err)
		}

		var swapped bool
		retirer := wrapperRetirer{
			afterIdentityCheck: func(key string) {
				if key != retiredKey || swapped {
					return
				}
				if err := os.Rename(retiredDir, movedDir); err != nil {
					t.Fatalf("rename original dir: %v", err)
				}
				if err := os.Symlink(externalDir, retiredDir); err != nil {
					t.Fatalf("create replacement symlink: %v", err)
				}
				swapped = true
			},
		}
		defer retirer.Close()

		if _, err := retirer.install(dir, live, time.Now, defaultRetireBudget, maxEntryDirEntries); err != nil {
			t.Fatalf("install(live) error = %v", err)
		}
		if !swapped {
			t.Fatal("expected afterIdentityCheck hook to run")
		}
		info, err := os.Lstat(retiredDir)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("replacement symlink %s was removed or modified (info=%v, err=%v)", retiredDir, info, err)
		}
		if _, err := os.Lstat(externalFile); err != nil {
			t.Fatalf("external target file %s was removed: %v", externalFile, err)
		}
	})

	t.Run("replacement regular file after final identity check survives", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows prevents renaming an open directory handle")
		}
		dir := t.TempDir()
		binDir := t.TempDir()
		movedDir := filepath.Join(t.TempDir(), "moved-original")
		live := writeTestExecutable(t, binDir, "worker-live")

		retired := filepath.Join(binDir, "worker-retired")
		retiredKey := sum([]byte(retired))[:16]
		retiredDir := filepath.Join(dir, retiredKey)
		if err := os.MkdirAll(retiredDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(retired, filepath.Join(retiredDir, name)); err != nil {
			t.Fatal(err)
		}

		var swapped bool
		retirer := wrapperRetirer{
			afterIdentityCheck: func(key string) {
				if key != retiredKey || swapped {
					return
				}
				if err := os.Rename(retiredDir, movedDir); err != nil {
					t.Fatalf("rename original dir: %v", err)
				}
				if err := os.WriteFile(retiredDir, []byte("keep"), 0o600); err != nil {
					t.Fatalf("create replacement file: %v", err)
				}
				swapped = true
			},
		}
		defer retirer.Close()

		if _, err := retirer.install(dir, live, time.Now, defaultRetireBudget, maxEntryDirEntries); err != nil {
			t.Fatalf("install(live) error = %v", err)
		}
		if !swapped {
			t.Fatal("expected afterIdentityCheck hook to run")
		}
		info, err := os.Lstat(retiredDir)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("replacement regular file %s was removed or modified (info=%v, err=%v)", retiredDir, info, err)
		}
	})

	t.Run("replacement non-empty directory after final identity check survives", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows prevents renaming an open directory handle")
		}
		dir := t.TempDir()
		binDir := t.TempDir()
		movedDir := filepath.Join(t.TempDir(), "moved-original")
		live := writeTestExecutable(t, binDir, "worker-live")

		retired := filepath.Join(binDir, "worker-retired")
		retiredKey := sum([]byte(retired))[:16]
		retiredDir := filepath.Join(dir, retiredKey)
		if err := os.MkdirAll(retiredDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(retired, filepath.Join(retiredDir, name)); err != nil {
			t.Fatal(err)
		}

		var (
			swapped         bool
			replacementInfo os.FileInfo
		)
		replacementChild := filepath.Join(retiredDir, "keep")
		retirer := wrapperRetirer{
			afterIdentityCheck: func(key string) {
				if key != retiredKey || swapped {
					return
				}
				if err := os.Rename(retiredDir, movedDir); err != nil {
					t.Fatalf("rename original dir: %v", err)
				}
				if err := os.Mkdir(retiredDir, 0o700); err != nil {
					t.Fatalf("create replacement dir: %v", err)
				}
				if err := os.WriteFile(replacementChild, []byte("keep"), 0o600); err != nil {
					t.Fatalf("create replacement child: %v", err)
				}
				info, err := os.Lstat(retiredDir)
				if err != nil {
					t.Fatalf("lstat replacement dir: %v", err)
				}
				replacementInfo = info
				swapped = true
			},
		}
		defer retirer.Close()

		if _, err := retirer.install(dir, live, time.Now, defaultRetireBudget, maxEntryDirEntries); err != nil {
			t.Fatalf("install(live) error = %v", err)
		}
		if !swapped {
			t.Fatal("expected afterIdentityCheck hook to run")
		}
		afterInfo, err := os.Lstat(retiredDir)
		if err != nil {
			t.Fatalf("replacement non-empty dir was deleted: %v", err)
		}
		if !os.SameFile(replacementInfo, afterInfo) {
			t.Fatal("directory at retired path does not match replacement identity")
		}
		if _, err := os.Lstat(replacementChild); err != nil {
			t.Fatalf("replacement child %s was removed: %v", replacementChild, err)
		}
	})

	t.Run("replacement regular file child after target stat survives", func(t *testing.T) {
		dir := t.TempDir()
		binDir := t.TempDir()
		live := writeTestExecutable(t, binDir, "worker-live")

		retired := filepath.Join(binDir, "worker-retired")
		retiredKey := sum([]byte(retired))[:16]
		retiredDir := filepath.Join(dir, retiredKey)
		if err := os.MkdirAll(retiredDir, 0o700); err != nil {
			t.Fatal(err)
		}
		childPath := filepath.Join(retiredDir, name)
		if err := os.Symlink(retired, childPath); err != nil {
			t.Fatal(err)
		}

		const wantContent = "keep-replacement-child"
		var (
			swapped         bool
			replacementInfo os.FileInfo
		)
		retirer := wrapperRetirer{
			beforeRemoveChild: func(key, childName string) {
				if key != retiredKey || childName != name || swapped {
					return
				}
				if err := os.Remove(childPath); err != nil {
					t.Fatalf("remove original child link: %v", err)
				}
				if err := os.WriteFile(childPath, []byte(wantContent), 0o600); err != nil {
					t.Fatalf("write replacement child file: %v", err)
				}
				info, err := os.Lstat(childPath)
				if err != nil {
					t.Fatalf("lstat replacement child file: %v", err)
				}
				replacementInfo = info
				swapped = true
			},
		}
		defer retirer.Close()

		if _, err := retirer.install(dir, live, time.Now, defaultRetireBudget, maxEntryDirEntries); err != nil {
			t.Fatalf("install(live) error = %v", err)
		}
		if !swapped {
			t.Fatal("expected beforeRemoveChild hook to run")
		}
		afterInfo, err := os.Lstat(childPath)
		if err != nil {
			t.Fatalf("replacement regular file child %s was removed: %v", childPath, err)
		}
		if !afterInfo.Mode().IsRegular() {
			t.Fatalf("replacement child mode = %v, want regular file", afterInfo.Mode())
		}
		if !os.SameFile(replacementInfo, afterInfo) {
			t.Fatal("replacement regular file child identity changed")
		}
		gotContent, err := os.ReadFile(childPath)
		if err != nil {
			t.Fatalf("read replacement regular file child: %v", err)
		}
		if string(gotContent) != wantContent {
			t.Fatalf("replacement child content = %q, want %q", gotContent, wantContent)
		}
	})

	t.Run("replacement live symlink child after target stat survives", func(t *testing.T) {
		dir := t.TempDir()
		binDir := t.TempDir()
		live := writeTestExecutable(t, binDir, "worker-live")

		retired := filepath.Join(binDir, "worker-retired")
		retiredKey := sum([]byte(retired))[:16]
		retiredDir := filepath.Join(dir, retiredKey)
		if err := os.MkdirAll(retiredDir, 0o700); err != nil {
			t.Fatal(err)
		}
		childPath := filepath.Join(retiredDir, name)
		if err := os.Symlink(retired, childPath); err != nil {
			t.Fatal(err)
		}

		var (
			swapped         bool
			replacementInfo os.FileInfo
		)
		retirer := wrapperRetirer{
			beforeRemoveChild: func(key, childName string) {
				if key != retiredKey || childName != name || swapped {
					return
				}
				if err := os.Remove(childPath); err != nil {
					t.Fatalf("remove original child link: %v", err)
				}
				if err := os.Symlink(live, childPath); err != nil {
					t.Fatalf("create replacement symlink: %v", err)
				}
				info, err := os.Lstat(childPath)
				if err != nil {
					t.Fatalf("lstat replacement symlink: %v", err)
				}
				replacementInfo = info
				swapped = true
			},
		}
		defer retirer.Close()

		if _, err := retirer.install(dir, live, time.Now, defaultRetireBudget, maxEntryDirEntries); err != nil {
			t.Fatalf("install(live) error = %v", err)
		}
		if !swapped {
			t.Fatal("expected beforeRemoveChild hook to run")
		}
		afterInfo, err := os.Lstat(childPath)
		if err != nil {
			t.Fatalf("replacement symlink child %s was removed: %v", childPath, err)
		}
		if afterInfo.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("replacement child mode = %v, want symlink", afterInfo.Mode())
		}
		if !os.SameFile(replacementInfo, afterInfo) {
			t.Fatal("replacement symlink child identity changed")
		}
		gotTarget, err := os.Readlink(childPath)
		if err != nil || gotTarget != live {
			t.Fatalf("replacement symlink target = (%q, %v), want (%q, nil)", gotTarget, err, live)
		}
	})
}
