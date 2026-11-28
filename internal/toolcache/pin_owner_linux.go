package toolcache

import (
	"bytes"
	"os"
	"strconv"
	"strings"
)

func processInvocation(pid int) (int, []string) {
	dir := "/proc/" + strconv.Itoa(pid)
	stat, err := os.ReadFile(dir + "/stat")
	if err != nil {
		return 0, nil
	}
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, nil
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 2 {
		return 0, nil
	}
	parent, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, nil
	}
	data, err := os.ReadFile(dir + "/cmdline")
	if err != nil {
		return 0, nil
	}
	return parent, strings.SplitN(string(data), "\x00", 5)
}
