//go:build !unix

package cli

import (
	"errors"
	"io"
	"os"

	"github.com/digitaldrywood/detent/internal/service"
)

func ensureAppendMode(*os.File) error {
	return nil
}

func truncateActiveLogInRoot(dirRoot *os.Root, base string, stream *os.File, streamInfo os.FileInfo) (retErr error) {
	if err := stream.Truncate(0); err == nil {
		_, err = stream.Seek(0, io.SeekStart)
		return err
	}
	writer, err := dirRoot.OpenFile(base, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer func() {
		retErr = errors.Join(retErr, writer.Close())
	}()
	info, err := writer.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !service.SingleLinkFile(writer, info) || !os.SameFile(info, streamInfo) {
		return nil
	}
	if err := writer.Truncate(0); err != nil {
		return err
	}
	_, err = stream.Seek(0, io.SeekStart)
	return err
}
