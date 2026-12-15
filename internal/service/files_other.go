//go:build !unix && !windows

package service

import "os"

func SingleLink(info os.FileInfo) bool {
	return info != nil
}

func SingleLinkFile(_ *os.File, info os.FileInfo) bool {
	return info != nil
}

func SingleLinkInRoot(_ *os.Root, _ string, info os.FileInfo) bool {
	return info != nil
}
