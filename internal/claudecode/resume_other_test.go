//go:build !unix

package claudecode

import (
	"io"
	"testing"
)

func holdPipeWriter(_ *testing.T, _ io.Writer) {}
