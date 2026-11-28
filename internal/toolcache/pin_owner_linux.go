package toolcache

import (
	"os"
	"strconv"
	"strings"
)

func processInvocation(pid int) []string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return nil
	}
	return strings.SplitN(string(data), "\x00", 5)
}
