//go:build !unix

package workspace

func tightenDetentWorkspaceRoot(string) error {
	return nil
}
