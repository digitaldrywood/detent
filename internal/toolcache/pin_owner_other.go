//go:build !darwin && !linux

package toolcache

func processInvocation(int) (int, []string) { return 0, nil }
