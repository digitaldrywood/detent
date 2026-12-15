//go:build !windows && !linux && !darwin

package update

func renameatNoReplace(int, string, string) error {
	return errAtomicRenameUnsupported
}
