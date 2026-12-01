//go:build darwin || linux

package cmd

import (
	"fmt"
	"os"
	"syscall"
)

func checkExportDirectoryMode(uid, mode uint32) error {
	if uid != 0 && uid != uint32(os.Geteuid()) {
		return fmt.Errorf("allowed output path requires directories owned by the current user or root")
	}
	// A trusted sticky directory, such as /tmp, protects entries owned by
	// the current user or root. The next component is checked in turn.
	if mode&0o022 != 0 && mode&syscall.S_ISVTX == 0 {
		return fmt.Errorf("allowed output path crosses a directory writable by other users")
	}
	return nil
}
