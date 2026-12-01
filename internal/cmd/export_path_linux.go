package cmd

import (
	"fmt"
	"os"
	"syscall"
)

func protectExportDirectory(root *os.Root) (*os.File, error) {
	info, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("cannot verify directory owner and mode")
	}
	return nil, checkExportDirectoryMode(stat.Uid, uint32(stat.Mode))
}
