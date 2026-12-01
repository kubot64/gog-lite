package cmd

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

func protectExportDirectory(root *os.Root) (*os.File, error) {
	expected, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	name := root.Name()
	if !strings.HasPrefix(name, `\\?\`) {
		if strings.HasPrefix(name, `\\`) {
			name = `\\?\UNC\` + name[2:]
		} else {
			name = `\\?\` + name
		}
	}
	path, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	// Hold every ancestor without FILE_SHARE_DELETE until publication. The
	// parent name is stable by the time its child is checked and pinned.
	handle, err := syscall.CreateFile(path, syscall.GENERIC_READ, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(handle), root.Name())
	info, err := file.Stat()
	if err != nil || !info.IsDir() || !os.SameFile(expected, info) {
		_ = file.Close()
		return nil, fmt.Errorf("output directory changed while pinning it")
	}
	return file, nil
}
