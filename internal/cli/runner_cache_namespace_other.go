//go:build !unix

package cli

const managedProjectCacheSupported = false

func prepareProjectCacheDirectories(string, string) error { return errNativeBuildCache }
