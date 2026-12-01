//go:build unix && !darwin

package toolcache

func CheckCacheDirectoryACL(string, CacheDirectoryACLPolicy) error { return nil }

func checkCacheDirectoryACLAt(int, string, CacheDirectoryACLPolicy) error { return nil }
