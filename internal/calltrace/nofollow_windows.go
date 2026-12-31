//go:build windows

package calltrace

// openGuard is zero on Windows, where syscall has no O_NOFOLLOW and a path
// names no FIFO. A link is followed there; openLog's check of the opened file
// is the only guard.
const openGuard = 0
