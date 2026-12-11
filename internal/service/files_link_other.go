//go:build !unix && !windows

package service

import "os"

func SingleLinkFileInfo(_ os.FileInfo) bool {
	return false
}

func SingleLinkFile(_ *os.File, _ os.FileInfo) bool {
	return false
}

func SingleLinkInRoot(_ *os.Root, _ string, _ os.FileInfo) bool {
	return false
}

func FileIdentity(_ *os.File, _ os.FileInfo) (string, bool) {
	return "", false
}

func FileIdentityInRoot(_ *os.Root, _ string, _ os.FileInfo) (string, bool) {
	return "", false
}
