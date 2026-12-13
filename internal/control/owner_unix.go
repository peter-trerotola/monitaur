//go:build !windows

package control

import (
	"fmt"
	"os"
	"syscall"
)

// checkOwned refuses a path that is not the calling user's private file: it
// must exist, belong to the current uid, and grant nothing to group or other.
// The check runs before any connection or read, so a socket or state file
// planted by another user is never spoken to or acted on.
func checkOwned(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("no run found at %s: %w", path, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot determine the owner of %s", path)
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("refusing %s: it is owned by uid %d, not you (uid %d)", path, st.Uid, os.Geteuid())
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("refusing %s: permissions %04o are wider than 0600", path, fi.Mode().Perm())
	}
	return nil
}
