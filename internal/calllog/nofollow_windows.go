//go:build windows

package calllog

// openNoFollow is zero on Windows, where syscall has no O_NOFOLLOW. openLog's
// Lstat still refuses a link that is already there; only a link swapped in
// after it goes unguarded.
const openNoFollow = 0
