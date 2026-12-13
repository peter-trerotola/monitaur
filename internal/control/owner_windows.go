//go:build windows

package control

import (
	"fmt"
	"os"
)

// checkOwned on Windows can only confirm the file exists: POSIX ownership and
// permission bits do not translate, and the state directory itself lives under
// the user's profile, which is private by default.
func checkOwned(path string) error {
	if _, err := os.Lstat(path); err != nil {
		return fmt.Errorf("no run found at %s: %w", path, err)
	}
	return nil
}
