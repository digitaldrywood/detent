package procgroup

import "testing"

func TestDarwinProcessExited(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		stat int8
		flag int32
		want bool
	}{
		{name: "running process", stat: 2, flag: 0x4006, want: false},
		{name: "zombie process", stat: darwinProcStatZombie, flag: 0x4006, want: true},
		{name: "exiting process with P_WEXIT before SZOMB", stat: 2, flag: 0x4006 | darwinProcFlagWExit, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := darwinProcessExited(tt.stat, tt.flag); got != tt.want {
				t.Fatalf("darwinProcessExited(%d, 0x%x) = %v, want %v", tt.stat, tt.flag, got, tt.want)
			}
		})
	}
}
