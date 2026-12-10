package gotestreceipt

import (
	"fmt"
	"os"
	"path/filepath"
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

	if _, err := os.Lstat(filepath.Dir(retiredLink)); !os.IsNotExist(err) {
		t.Fatalf("retired wrapper directory %s still present after update (err=%v)", filepath.Dir(retiredLink), err)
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
	interruptedRetired := retiredLink + ".INTERRUPTED"
	if err := os.Symlink(retired, interruptedRetired); err != nil {
		t.Fatal(err)
	}

	if _, err := Install(dir, gen2); err != nil {
		t.Fatalf("Install(gen2) restart error = %v", err)
	}
	if _, err := os.Lstat(retiredDir); !os.IsNotExist(err) {
		t.Fatalf("interrupted retired wrapper directory %s still present after restart (err=%v)", retiredDir, err)
	}

	interruptedLive := gen2Link + ".INFLIGHT"
	if err := os.Symlink(gen2, interruptedLive); err != nil {
		t.Fatal(err)
	}
	emptyDir := filepath.Join(dir, sum([]byte("interrupted-before-symlink"))[:16])
	if err := os.MkdirAll(emptyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stagedInfo, err := os.Lstat(interruptedLive)
	if err != nil {
		t.Fatal(err)
	}
	emptyInfo, err := os.Lstat(emptyDir)
	if err != nil {
		t.Fatal(err)
	}
	baseTime := stagedInfo.ModTime()
	if emptyInfo.ModTime().After(baseTime) {
		baseTime = emptyInfo.ModTime()
	}

	if _, err := install(dir, gen2, func() time.Time { return baseTime }, defaultRetireBudget); err != nil {
		t.Fatalf("install(gen2, fresh) error = %v", err)
	}
	if _, err := os.Lstat(interruptedLive); err != nil {
		t.Fatalf("fresh in-flight staged symlink removed too early: %v", err)
	}
	if _, err := os.Lstat(emptyDir); err != nil {
		t.Fatalf("fresh empty wrapper directory removed too early: %v", err)
	}

	agedTime := baseTime.Add(stagedGrace + time.Second)
	if _, err := install(dir, gen2, func() time.Time { return agedTime }, defaultRetireBudget); err != nil {
		t.Fatalf("install(gen2, aged) error = %v", err)
	}
	if _, err := os.Lstat(interruptedLive); !os.IsNotExist(err) {
		t.Fatalf("aged interrupted staged symlink %s still present (err=%v)", interruptedLive, err)
	}
	if _, err := os.Lstat(emptyDir); !os.IsNotExist(err) {
		t.Fatalf("aged empty wrapper directory %s still present (err=%v)", emptyDir, err)
	}
	if target, err := os.Readlink(gen1Link); err != nil || target != gen1 {
		t.Fatalf("gen1 wrapper link after restart = (%q, %v), want (%q, nil)", target, err, gen1)
	}
	if target, err := os.Readlink(gen2Link); err != nil || target != gen2 {
		t.Fatalf("gen2 wrapper link after restart = (%q, %v), want (%q, nil)", target, err, gen2)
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
	mixedUnrelated := filepath.Join(mixedDir, "notes.txt")
	if err := os.WriteFile(mixedUnrelated, []byte("keep"), 0o600); err != nil {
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

	if _, err := Install(dir, live); err != nil {
		t.Fatalf("Install(live) error = %v", err)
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
		{name: "unrelated file in mixed dir preserved", path: mixedUnrelated, wantExist: true},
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

func TestInstallBoundsPerPassRetirementBudget(t *testing.T) {
	dir := t.TempDir()
	binDir := t.TempDir()
	live := writeTestExecutable(t, binDir, "worker-live")
	name := wrapperFileName()

	const totalDangling = 10
	const budget = 3
	danglingDirs := make([]string, 0, totalDangling)
	for i := range totalDangling {
		target := filepath.Join(binDir, fmt.Sprintf("retired-%d", i))
		entryDir := filepath.Join(dir, sum([]byte(target))[:16])
		if err := os.MkdirAll(entryDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(entryDir, name)); err != nil {
			t.Fatal(err)
		}
		danglingDirs = append(danglingDirs, entryDir)
	}

	countRemaining := func() int {
		remaining := 0
		for _, entryDir := range danglingDirs {
			if _, err := os.Lstat(entryDir); err == nil {
				remaining++
			}
		}
		return remaining
	}

	liveLink, err := install(dir, live, time.Now, budget)
	if err != nil {
		t.Fatalf("install(budget=%d) error = %v", budget, err)
	}
	remaining := countRemaining()
	removed := totalDangling - remaining
	if removed == 0 || removed > budget {
		t.Fatalf("first pass removed %d dangling entries, want between 1 and %d", removed, budget)
	}

	for pass := 0; pass < totalDangling && remaining > 0; pass++ {
		if _, err := install(dir, live, time.Now, budget); err != nil {
			t.Fatalf("install pass %d error = %v", pass+2, err)
		}
		remaining = countRemaining()
	}
	if remaining != 0 {
		t.Fatalf("remaining dangling entries = %d, want 0", remaining)
	}
	if target, err := os.Readlink(liveLink); err != nil || target != live {
		t.Fatalf("live wrapper link = (%q, %v), want (%q, nil)", target, err, live)
	}
}
