//go:build unix

package rework

import "syscall"

const regularFileOpenFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
