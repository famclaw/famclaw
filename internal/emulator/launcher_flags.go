//go:build !windows

package emulator

import "syscall"

// openNoFollow makes OpenFile refuse the log path when its final component
// is a symlink. Unix only; see launcher_flags_windows.go.
const openNoFollow = syscall.O_NOFOLLOW
