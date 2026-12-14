//go:build unix

package landing

import "syscall"

const ConflictOpenFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
