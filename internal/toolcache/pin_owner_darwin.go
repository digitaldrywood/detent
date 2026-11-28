package toolcache

import (
	"bytes"
	"encoding/binary"

	"golang.org/x/sys/unix"
)

func processInvocation(pid int) (int, []string) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(info.Proc.P_pid) != pid {
		return 0, nil
	}
	data, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(data) < 4 {
		return 0, nil
	}
	argc := binary.LittleEndian.Uint32(data[:4])
	_, data, ok := bytes.Cut(data[4:], []byte{0})
	if !ok {
		return 0, nil
	}
	data = bytes.TrimLeft(data, "\x00")
	var args []string
	for range min(argc, 4) {
		var arg []byte
		arg, data, ok = bytes.Cut(data, []byte{0})
		if !ok {
			return 0, nil
		}
		args = append(args, string(arg))
	}
	return int(info.Eproc.Ppid), args
}
