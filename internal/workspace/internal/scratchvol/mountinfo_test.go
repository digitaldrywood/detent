package scratchvol

import (
	"strings"
	"testing"
)

func TestMountinfoHasMount(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		mountinfo   string
		root        string
		wantMounted bool
		wantErr     bool
	}{
		{
			name:        "detects mount at exact root",
			mountinfo:   "36 35 0:31 / /home/runner/.detent-worker-scratch/execution/attempt-a rw,relatime - tmpfs tmpfs rw\n",
			root:        "/home/runner/.detent-worker-scratch/execution/attempt-a",
			wantMounted: true,
		},
		{
			name:        "detects mount under root",
			mountinfo:   "36 35 0:31 / /home/runner/.detent-worker-scratch/execution/attempt-a/worker-1/v rw,relatime - tmpfs tmpfs rw\n",
			root:        "/home/runner/.detent-worker-scratch/execution/attempt-a",
			wantMounted: true,
		},
		{
			name:        "detects mount with escaped space",
			mountinfo:   "36 35 0:31 / /home/runner/my\\040dir/attempt-a/v rw,relatime - tmpfs tmpfs rw\n",
			root:        "/home/runner/my dir/attempt-a",
			wantMounted: true,
		},
		{
			name:        "ignores sibling prefix mount",
			mountinfo:   "36 35 0:31 / /home/runner/.detent-worker-scratch/execution/attempt-ab/v rw,relatime - tmpfs tmpfs rw\n",
			root:        "/home/runner/.detent-worker-scratch/execution/attempt-a",
			wantMounted: false,
		},
		{
			name:        "ignores ancestor mount",
			mountinfo:   "22 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw\n",
			root:        "/home/runner/.detent-worker-scratch/execution/attempt-a",
			wantMounted: false,
		},
		{
			name:        "fails closed on malformed mountinfo line",
			mountinfo:   "36 35 0:31\n",
			root:        "/home/runner/.detent-worker-scratch/execution/attempt-a",
			wantMounted: true,
			wantErr:     true,
		},
		{
			name:        "fails closed on empty mountinfo",
			mountinfo:   " \n\t\n",
			root:        "/home/runner/.detent-worker-scratch/execution/attempt-a",
			wantMounted: true,
			wantErr:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := mountinfoHasMount(strings.NewReader(tc.mountinfo), tc.root)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %t", err, tc.wantErr)
			}
			if got != tc.wantMounted {
				t.Fatalf("mountinfoHasMount() = %t, want %t", got, tc.wantMounted)
			}
		})
	}
}
