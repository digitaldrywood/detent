//go:build unix && !darwin && !linux

package service

import "os"

func FileIdentity(_ *os.File, _ os.FileInfo) (string, bool) {
	return "", false
}

func FileIdentityInRoot(_ *os.Root, _ string, _ os.FileInfo) (string, bool) {
	return "", false
}
