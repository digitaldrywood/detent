//go:build !darwin && !linux

package toolcache

func processInvocation(int) []string { return nil }
