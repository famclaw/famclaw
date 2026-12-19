//go:build !windows

package emulator

import (
	"fmt"
	"os"
	"syscall"
)

// checkDirOwner fails closed when dir is owned by another local user, even
// if its mode bits look private (a planted 0700 dir in a shared location
// would otherwise receive the emulator log).
func checkDirOwner(dir string) error {
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("stat emulator log dir: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("emulator log dir %q is owned by uid %d, not the current user; remove it and retry", dir, st.Uid)
	}
	return nil
}
