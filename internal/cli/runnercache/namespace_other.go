//go:build !unix

package runnercache

const ManagedSupported = false

func prepareProjectCacheDirectories(string, string) error { return ErrNative }
