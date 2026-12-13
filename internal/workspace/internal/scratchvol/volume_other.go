//go:build !darwin

package scratchvol

import "context"

func Prepare(_ context.Context, _, scratch string, _ uint64) (string, error) { return scratch, nil }
func Cleanup(context.Context, string) error                                  { return nil }
func Detach(context.Context, string) error                                   { return nil }
func HasVolume(string) (bool, error)                                         { return false, nil }
