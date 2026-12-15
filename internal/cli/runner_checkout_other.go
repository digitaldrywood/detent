//go:build !unix

package cli

func tightenPrivateDetentTree(string, string) error {
	return nil
}
