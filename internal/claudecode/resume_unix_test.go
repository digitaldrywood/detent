//go:build unix

package claudecode

import (
	"io"
	"os"
	"syscall"
	"testing"
)

func holdPipeWriter(t *testing.T, w io.Writer) {
	t.Helper()
	file, ok := w.(*os.File)
	if !ok {
		t.Fatalf("pipe writer type = %T, want *os.File", w)
	}
	dupFD, err := syscall.Dup(int(file.Fd()))
	if err != nil {
		t.Fatalf("dup pipe writer fd: %v", err)
	}
	held := os.NewFile(uintptr(dupFD), "held-pipe-writer")
	t.Cleanup(func() {
		_ = held.Close()
	})
}
