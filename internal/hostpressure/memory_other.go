//go:build !linux && !darwin

package hostpressure

import "context"

func ReadMemory(context.Context) (Sample, error) { return Sample{}, ErrUnsupported }
