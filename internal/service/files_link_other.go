//go:build !unix && !windows

package service

import "os"

func SingleLinkFileInfo(_ os.FileInfo) bool {
	return false
}

func SingleLinkFile(_ *os.File, _ os.FileInfo) bool {
	return false
}
