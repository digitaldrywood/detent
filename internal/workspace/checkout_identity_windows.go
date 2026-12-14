//go:build windows

package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

func checkoutDirIdentity(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	return checkoutDirIdentityFromFile(file)
}

func checkoutDirIdentityFromRoot(root *os.Root, relativePath string, _ fs.FileInfo) (string, error) {
	file, err := root.Open(relativePath)
	if err != nil {
		return "", err
	}
	return checkoutDirIdentityFromFile(file)
}

func checkoutDirIdentityFromFile(file *os.File) (string, error) {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info)
	closeErr := file.Close()
	if err != nil {
		return "", errors.Join(err, closeErr)
	}
	if closeErr != nil {
		return "", closeErr
	}
	return fmt.Sprintf("windows:%d:%d:%d", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow), nil
}

func pinCheckoutDirForGitRemove(*os.Root, string, fs.FileInfo) (func() error, error) {
	return func() error { return nil }, nil
}
