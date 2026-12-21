package hostpressure

import (
	"context"
	"fmt"

	"golang.org/x/sys/unix"
)

func ReadMemory(ctx context.Context) (Sample, error) {
	if err := ctx.Err(); err != nil {
		return Sample{}, err
	}
	raw, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err != nil {
		return Sample{}, fmt.Errorf("read Darwin memory pressure: %w", err)
	}
	level := MemoryLevel(raw)
	switch level {
	case MemoryNormal, MemoryWarning, MemoryCritical:
		return Sample{Level: level}, nil
	default:
		return Sample{}, fmt.Errorf("unknown Darwin memory pressure level %d", raw)
	}
}
