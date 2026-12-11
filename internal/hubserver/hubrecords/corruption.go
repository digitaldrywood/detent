package hubrecords

import (
	"context"
	"errors"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
)

func IsPermanentArtifactCorruption(err error) bool {
	if err == nil || errors.Is(err, artifact.ErrStorage) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return errors.Is(err, artifact.ErrIntegrity) || errors.Is(err, artifact.ErrMissing) || errors.Is(err, attachment.ErrInvalid)
}
