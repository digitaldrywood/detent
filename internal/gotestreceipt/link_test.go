package gotestreceipt

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestInstallRetiresObsoleteWrappersAcrossUpdateInterruptionAndRestart(t *testing.T) {
	dir := t.TempDir()
	binDir := t.TempDir()

	gen1 := filepath.Join(binDir, "detent-v1")
	gen2 := filepath.Join(binDir, "detent-v2")
	retired := filepath.Join(binDir, "detent-v0")
	for _, bin := range []string{gen1, gen2, retired} {
		if err := os.WriteFile(bin, []byte("binary"), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	linkRetired, err := Install(dir, retired)
	if err != nil {
		t.Fatalf("Install(retired) error = %v", err)
	}
	linkGen1, err := Install(dir, gen1)
	if err != nil {
		t.Fatalf("Install(gen1) error = %v", err)
	}

	interruptedRetired := linkRetired + ".INTERRUPTEDRETIRED"
	if err := os.Symlink(retired, interruptedRetired); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(retired); err != nil {
		t.Fatal(err)
	}

	linkGen2, err := Install(dir, gen2)
	if err != nil {
		t.Fatalf("Install(gen2) error = %v", err)
	}

	if _, err := os.Lstat(filepath.Dir(linkRetired)); !os.IsNotExist(err) {
		t.Fatalf("retired wrapper directory %s still exists after update: err=%v", filepath.Dir(linkRetired), err)
	}
	for name, want := range map[string]string{
		linkGen1: gen1,
		linkGen2: gen2,
	} {
		got, err := os.Readlink(name)
		if err != nil {
			t.Fatalf("live wrapper %s missing: %v", name, err)
		}
		if got != want {
			t.Fatalf("live wrapper %s -> %q, want %q", name, got, want)
		}
	}

	interruptedActive := linkGen2 + ".INTERRUPTEDACTIVE"
	if err := os.Symlink(gen2, interruptedActive); err != nil {
		t.Fatal(err)
	}
	emptyInterrupted := filepath.Join(dir, sum([]byte(filepath.Join(binDir, "detent-empty")))[:16])
	if err := os.MkdirAll(emptyInterrupted, 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	opts := defaultRetireOptions()
	opts.now = func() time.Time { return now }
	opts.entryCursor = new(atomic.Int64)
	opts.childCursor = new(childScanCursor)

	if _, err := installWithOptions(dir, gen2, opts); err != nil {
		t.Fatalf("installWithOptions(within grace) error = %v", err)
	}
	if _, err := os.Lstat(interruptedActive); err != nil {
		t.Fatalf("in-flight staged symlink removed before grace period: %v", err)
	}
	if _, err := os.Lstat(emptyInterrupted); err != nil {
		t.Fatalf("fresh empty wrapper directory removed before grace period: %v", err)
	}

	now = now.Add(stagedLinkGracePeriod + time.Second)
	if err := os.Remove(gen1); err != nil {
		t.Fatal(err)
	}
	restarted, err := installWithOptions(dir, gen2, opts)
	if err != nil {
		t.Fatalf("installWithOptions(restart) error = %v", err)
	}
	if restarted != linkGen2 {
		t.Fatalf("installWithOptions(restart) = %q, want %q", restarted, linkGen2)
	}
	for _, wantGone := range []string{filepath.Dir(linkGen1), interruptedActive, emptyInterrupted} {
		if _, err := os.Lstat(wantGone); !os.IsNotExist(err) {
			t.Fatalf("obsolete wrapper artifact %s still exists after restart: err=%v", wantGone, err)
		}
	}
	if got, err := os.Readlink(linkGen2); err != nil || got != gen2 {
		t.Fatalf("active gen2 wrapper = %q, err=%v, want %q", got, err, gen2)
	}
}

func TestInstallNeverFollowsSymlinksOrRemovesForeignEntries(t *testing.T) {
	dir := t.TempDir()
	binDir := t.TempDir()
	outsideDir := t.TempDir()

	activeBin := filepath.Join(binDir, "detent-active")
	if err := os.WriteFile(activeBin, []byte("binary"), 0o700); err != nil {
		t.Fatal(err)
	}

	outsideSentinel := filepath.Join(outsideDir, "sentinel.txt")
	if err := os.WriteFile(outsideSentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideDangling := filepath.Join(outsideDir, wrapperFileName())
	if err := os.Symlink(filepath.Join(binDir, "gone-outside"), outsideDangling); err != nil {
		t.Fatal(err)
	}

	symlinkedKeyDir := filepath.Join(dir, sum([]byte("symlinked-key-dir"))[:16])
	if err := os.Symlink(outsideDir, symlinkedKeyDir); err != nil {
		t.Fatal(err)
	}

	replacedLiveDir := filepath.Join(dir, sum([]byte("replaced-live-key"))[:16])
	if err := os.MkdirAll(replacedLiveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	replacedLiveLink := filepath.Join(replacedLiveDir, wrapperFileName())
	if err := os.Symlink(outsideSentinel, replacedLiveLink); err != nil {
		t.Fatal(err)
	}

	replacedDanglingDir := filepath.Join(dir, sum([]byte("replaced-dangling-key"))[:16])
	if err := os.MkdirAll(replacedDanglingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	replacedDanglingLink := filepath.Join(replacedDanglingDir, wrapperFileName())
	if err := os.Symlink(filepath.Join(outsideDir, "does-not-exist"), replacedDanglingLink); err != nil {
		t.Fatal(err)
	}

	foreignDir := filepath.Join(dir, "not-a-wrapper-key")
	if err := os.MkdirAll(foreignDir, 0o700); err != nil {
		t.Fatal(err)
	}
	foreignFile := filepath.Join(foreignDir, "keep.txt")
	if err := os.WriteFile(foreignFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	retiredWithForeignBin := filepath.Join(binDir, "detent-retired-with-extra")
	if err := os.WriteFile(retiredWithForeignBin, []byte("binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	retiredWithForeignLink, err := Install(dir, retiredWithForeignBin)
	if err != nil {
		t.Fatalf("Install(retiredWithForeignBin) error = %v", err)
	}
	extraFileInRetiredDir := filepath.Join(filepath.Dir(retiredWithForeignLink), "operator-note.txt")
	if err := os.WriteFile(extraFileInRetiredDir, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(retiredWithForeignBin); err != nil {
		t.Fatal(err)
	}

	opts := defaultRetireOptions()
	opts.now = func() time.Time { return time.Now().Add(2 * stagedLinkGracePeriod) }
	opts.entryCursor = new(atomic.Int64)
	opts.childCursor = new(childScanCursor)
	if _, err := installWithOptions(dir, activeBin, opts); err != nil {
		t.Fatalf("installWithOptions(activeBin) error = %v", err)
	}

	symlinkedRootTarget := t.TempDir()
	symlinkedRootRetiredBin := filepath.Join(binDir, "detent-root-symlink-retired")
	symlinkedRootKey := sum([]byte(symlinkedRootRetiredBin))[:16]
	symlinkedRootLink := filepath.Join(symlinkedRootTarget, symlinkedRootKey, wrapperFileName())
	if err := os.MkdirAll(filepath.Dir(symlinkedRootLink), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(symlinkedRootRetiredBin, symlinkedRootLink); err != nil {
		t.Fatal(err)
	}
	symlinkedCacheRoot := filepath.Join(t.TempDir(), "wrapper-cache-symlink")
	if err := os.Symlink(symlinkedRootTarget, symlinkedCacheRoot); err != nil {
		t.Fatal(err)
	}
	retireObsoleteWrappers(symlinkedCacheRoot, sum([]byte(activeBin))[:16], wrapperFileName(), opts)

	for _, mustExist := range []string{
		outsideSentinel,
		outsideDangling,
		symlinkedKeyDir,
		replacedLiveLink,
		replacedDanglingLink,
		foreignFile,
		extraFileInRetiredDir,
		symlinkedRootLink,
	} {
		if _, err := os.Lstat(mustExist); err != nil {
			t.Fatalf("expected %s to remain untouched: %v", mustExist, err)
		}
	}
	if _, err := os.Lstat(retiredWithForeignLink); !os.IsNotExist(err) {
		t.Fatalf("dangling runner-owned link %s was not removed: err=%v", retiredWithForeignLink, err)
	}
}

func TestInstallBoundsRetirementPerPass(t *testing.T) {
	dir := t.TempDir()
	binDir := t.TempDir()

	activeBin := filepath.Join(binDir, "detent-active")
	if err := os.WriteFile(activeBin, []byte("binary"), 0o700); err != nil {
		t.Fatal(err)
	}

	const totalRetired = 10
	retiredBins := make([]string, 0, totalRetired)
	retiredDirs := make([]string, 0, totalRetired)
	for i := range totalRetired {
		bin := filepath.Join(binDir, fmt.Sprintf("detent-retired-%02d", i))
		if err := os.WriteFile(bin, []byte("binary"), 0o700); err != nil {
			t.Fatal(err)
		}
		link, err := Install(dir, bin)
		if err != nil {
			t.Fatalf("Install(retired %d) error = %v", i, err)
		}
		retiredBins = append(retiredBins, bin)
		retiredDirs = append(retiredDirs, filepath.Dir(link))
	}
	for _, bin := range retiredBins {
		if err := os.Remove(bin); err != nil {
			t.Fatal(err)
		}
	}

	opts := retireOptions{
		now:         time.Now,
		maxEntries:  4,
		maxChildren: 4,
		maxScan:     maxRetireScanPerPass,
		stagedGrace: stagedLinkGracePeriod,
		entryCursor: new(atomic.Int64),
		childCursor: new(childScanCursor),
	}
	if _, err := installWithOptions(dir, activeBin, opts); err != nil {
		t.Fatalf("installWithOptions(pass 1) error = %v", err)
	}

	remainingAfterFirstPass := countExistingPaths(retiredDirs)
	if remainingAfterFirstPass < totalRetired-opts.maxEntries {
		t.Fatalf("first pass retired %d entries, exceeds maxEntries=%d", totalRetired-remainingAfterFirstPass, opts.maxEntries)
	}
	if remainingAfterFirstPass == totalRetired {
		t.Fatalf("first pass retired 0 entries, expected bounded progress")
	}

	for pass := 2; pass <= 6 && countExistingPaths(retiredDirs) > 0; pass++ {
		if _, err := installWithOptions(dir, activeBin, opts); err != nil {
			t.Fatalf("installWithOptions(pass %d) error = %v", pass, err)
		}
	}
	if got := countExistingPaths(retiredDirs); got != 0 {
		t.Fatalf("remaining retired dirs after bounded passes = %d, want 0", got)
	}

	activeLink := filepath.Join(dir, sum([]byte(activeBin))[:16], wrapperFileName())
	if got, err := os.Readlink(activeLink); err != nil || got != activeBin {
		t.Fatalf("active link = %q, err=%v, want %q", got, err, activeBin)
	}
}

func TestInstallRotatesPastRetainedPrefixWithoutStarvation(t *testing.T) {
	dir := t.TempDir()
	binDir := t.TempDir()

	activeBin := filepath.Join(binDir, "detent-active")
	if err := os.WriteFile(activeBin, []byte("binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		liveBin := filepath.Join(binDir, fmt.Sprintf("detent-live-%02d", i))
		if err := os.WriteFile(liveBin, []byte("binary"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := Install(dir, liveBin); err != nil {
			t.Fatal(err)
		}
	}
	retiredBins := make([]string, 0, 4)
	retiredDirs := make([]string, 0, 4)
	for i := range 4 {
		bin := filepath.Join(binDir, fmt.Sprintf("detent-stale-%02d", i))
		if err := os.WriteFile(bin, []byte("binary"), 0o700); err != nil {
			t.Fatal(err)
		}
		link, err := Install(dir, bin)
		if err != nil {
			t.Fatal(err)
		}
		retiredBins = append(retiredBins, bin)
		retiredDirs = append(retiredDirs, filepath.Dir(link))
	}
	for _, bin := range retiredBins {
		if err := os.Remove(bin); err != nil {
			t.Fatal(err)
		}
	}

	opts := retireOptions{
		now:         time.Now,
		maxEntries:  3,
		maxChildren: 3,
		maxScan:     maxRetireScanPerPass,
		stagedGrace: stagedLinkGracePeriod,
		entryCursor: new(atomic.Int64),
		childCursor: new(childScanCursor),
	}
	for range 8 {
		if _, err := installWithOptions(dir, activeBin, opts); err != nil {
			t.Fatal(err)
		}
		if countExistingPaths(retiredDirs) == 0 {
			break
		}
	}
	if got := countExistingPaths(retiredDirs); got != 0 {
		t.Fatalf("retained prefix starved retirement: remaining=%d, want 0", got)
	}
}

func TestInstallConcurrentSameHostRunners(t *testing.T) {
	dir := t.TempDir()
	binDir := t.TempDir()

	gen1 := filepath.Join(binDir, "detent-gen1")
	gen2 := filepath.Join(binDir, "detent-gen2")
	for _, bin := range []string{gen1, gen2} {
		if err := os.WriteFile(bin, []byte("binary"), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	retiredDirs := make([]string, 0, 8)
	for i := range 8 {
		bin := filepath.Join(binDir, fmt.Sprintf("detent-old-%d", i))
		if err := os.WriteFile(bin, []byte("binary"), 0o700); err != nil {
			t.Fatal(err)
		}
		link, err := Install(dir, bin)
		if err != nil {
			t.Fatal(err)
		}
		retiredDirs = append(retiredDirs, filepath.Dir(link))
		if err := os.Remove(bin); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := Install(dir, gen1); err != nil {
				errs <- err
			}
		}()
		go func(idx int) {
			defer wg.Done()
			_ = idx
			if _, err := Install(dir, gen2); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Install error = %v", err)
	}

	if got := countExistingPaths(retiredDirs); got != 0 {
		t.Fatalf("remaining retired dirs = %d, want 0", got)
	}
	for _, bin := range []string{gen1, gen2} {
		link := filepath.Join(dir, sum([]byte(bin))[:16], wrapperFileName())
		if got, err := os.Readlink(link); err != nil || got != bin {
			t.Fatalf("live link %s = %q, err=%v, want %q", link, got, err, bin)
		}
	}
}

func countExistingPaths(paths []string) int {
	count := 0
	for _, p := range paths {
		if _, err := os.Lstat(p); err == nil {
			count++
		}
	}
	return count
}
