//go:build !windows

package calltrace

import "syscall"

// openGuard makes an open fail (ELOOP) when the final path component is a
// symlink, and keeps the open of a FIFO from waiting for a writer.
const openGuard = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
