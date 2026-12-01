package scratchbudget

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScratchRejectsUnaccountedCgroupMemory(t *testing.T) {
	noMounts := func() (string, error) { return "", nil }
	for _, membership := range []string{"3:memory:/runner\n", "0::/\n3:cpu,memory:/runner\n"} {
		_, _, err := cgroupMemoryForMembership(membership, 8<<30, 4<<30, noMounts)
		if err == nil || !strings.Contains(err.Error(), "cgroup v2 memory controller") {
			t.Fatalf("legacy memory controller used host capacity: %v", err)
		}
	}
	total, available, err := cgroupMemoryForMembership("3:cpu:/runner\n", 8<<30, 4<<30, noMounts)
	if err != nil || total != 8<<30 || available != 4<<30 {
		t.Fatalf("scratch without a memory controller = %d, %d, %v", total, available, err)
	}
}

func TestValidationTaskLimitReservesAncestorHeadroom(t *testing.T) {
	for _, tc := range []struct {
		name, ancestor, service string
		want                    uint64
	}{
		{name: "unbounded", ancestor: "max", service: "max", want: 1024},
		{name: "ancestor quota", ancestor: "512", service: "max", want: 64},
		{name: "service quota", ancestor: "max", service: "128", want: 16},
		{name: "too little capacity", ancestor: "32", service: "max"},
		{name: "invalid limit", ancestor: "unknown", service: "max"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			ancestor := filepath.Join(root, "ancestor")
			service := filepath.Join(ancestor, "service")
			if err := os.MkdirAll(service, 0o700); err != nil {
				t.Fatal(err)
			}
			for dir, value := range map[string]string{ancestor: tc.ancestor, service: tc.service} {
				if err := os.WriteFile(filepath.Join(dir, "pids.max"), []byte(value+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := validationTaskLimit(service, root)
			if got != tc.want || (err != nil) != (tc.want == 0) {
				t.Fatalf("task limit = %d, %v; want %d", got, err, tc.want)
			}
		})
	}
}

func TestScratchMemoryUsesEntireMountedHierarchy(t *testing.T) {
	for _, test := range []struct {
		name, mountRoot, hidden string
		wantError               bool
	}{
		{name: "nonstandard mount with a tighter parent", mountRoot: "/"},
		{name: "missing memory limit", mountRoot: "/", hidden: "group/worker/memory.max", wantError: true},
		{name: "missing complete mount", mountRoot: "/group", wantError: true},
		{name: "private cgroup namespace", mountRoot: "/", hidden: "cgroup.type", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "memory mount")
			if err := os.MkdirAll(filepath.Join(root, "group", "worker"), 0o700); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{
				"cgroup.controllers":      "cpu memory\n",
				"group/memory.max":        "2147483648\n",
				"group/memory.current":    "536870912\n",
				"group/worker/memory.max": "max\n",
			}
			if test.hidden == "cgroup.type" {
				files["cgroup.type"] = "domain\n"
			} else {
				delete(files, test.hidden)
			}
			for name, contents := range files {
				if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			mounts := func() (string, error) {
				return "29 21 0:26 " + test.mountRoot + " " + strings.ReplaceAll(root, " ", `\040`) + " ro - cgroup2 cgroup rw\n", nil
			}
			total, available, err := cgroupMemoryForMembership("0::/group/worker\n", 32<<30, 10<<30, mounts)
			if test.wantError {
				if err == nil || total != 0 || available != 0 {
					t.Fatalf("unobservable cgroup used memory capacity: %d, %d, %v", total, available, err)
				}
			} else if err != nil || total != 2<<30 || available != 1280<<20 {
				t.Fatalf("cgroup capacity = %d, %d, %v", total, available, err)
			}
		})
	}
}

func TestWorkerAndValidationScratchShareAvailableMemory(t *testing.T) {
	const gib = 1 << 30
	for _, test := range []struct {
		name            string
		available       uint64
		workers, checks int
	}{
		{name: "two projects and their validations", available: 4 * gib, workers: 2, checks: 2},
		{name: "space remains reserved for validation", available: 8 * gib, workers: 4, checks: 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = root.Close() })
			observe := func() (uint64, uint64, error) {
				return 32 * gib, test.available, nil
			}
			var held []*os.File
			defer func() {
				for _, file := range held {
					if err := file.Close(); err != nil {
						t.Error(err)
					}
				}
			}()
			acquire := func(validation bool) {
				t.Helper()
				file, limit, err := reserve(root, validation, observe)
				if err != nil || limit != gib {
					t.Fatalf("scratch reservation = %d bytes, %v, want 1 GiB", limit, err)
				}
				held = append(held, file)
			}
			for range test.workers {
				acquire(false)
			}
			for range test.checks {
				acquire(true)
			}
			for _, validation := range []bool{false, true} {
				if file, _, err := reserve(root, validation, observe); !errors.Is(err, ErrCapacity) {
					if file != nil {
						_ = file.Close()
					}
					t.Fatalf("unexpected extra scratch reservation for validation=%t: %v", validation, err)
				}
			}
			if err := held[0].Close(); err != nil {
				t.Fatal(err)
			}
			held = held[1:]
			acquire(false)
		})
	}
}
