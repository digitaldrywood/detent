//go:build !darwin && !linux

package scratchvol

import (
	"context"
	"errors"
)

const ImageName = ".detent-scratch.dmg"

func Prepare(_ context.Context, _, scratch string, _ uint64) (string, error) { return scratch, nil }
func Cleanup(context.Context, string) error                                  { return nil }
func Detach(context.Context, string) error                                   { return nil }
func HasVolume(string) (bool, error)                                         { return false, nil }

func HasMountedVolume(string) (bool, error) {
	return true, errors.New("scratch volume mount detection is unsupported on this platform")
}
