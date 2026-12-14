package scratchvol

import (
	"bufio"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/workspace/internal/workpath"
)

func mountinfoHasMount(r io.Reader, root string) (bool, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	entries := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		entries++
		fields := strings.Fields(line)
		if len(fields) < 5 {
			return true, errors.New("malformed mountinfo entry")
		}
		mountPoint := filepath.Clean(unescapeMountinfoField(fields[4]))
		if workpath.PathWithin(root, mountPoint) {
			return true, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return true, err
	}
	if entries == 0 {
		return true, errors.New("empty mountinfo")
	}
	return false, nil
}

func unescapeMountinfoField(field string) string {
	if !strings.ContainsRune(field, '\\') {
		return field
	}
	var b strings.Builder
	b.Grow(len(field))
	for i := 0; i < len(field); i++ {
		if field[i] == '\\' && i+3 < len(field) {
			if val, err := strconv.ParseUint(field[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(val))
				i += 3
				continue
			}
		}
		b.WriteByte(field[i])
	}
	return b.String()
}
