//go:build !linux

package validationcmd

import "context"

func ReserveValidationScratch(ctx context.Context, _ string) (context.Context, func() error, error) {
	return ctx, func() error { return nil }, nil
}
