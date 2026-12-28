//go:build !windows

package calllog

import "syscall"

// openNoFollow makes an open fail (ELOOP) when the final path component is a
// symlink, so a link swapped in after openLog's Lstat is refused, not followed.
const openNoFollow = syscall.O_NOFOLLOW
