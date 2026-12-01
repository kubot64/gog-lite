package cmd

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

type pinnedExportTemp struct {
	*os.File
	published bool
}

func openPinnedExportTemp(dir *os.File, name string) (exportTemp, error) {
	objectName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(dir.Fd()),
		ObjectName:    objectName,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var handle windows.Handle
	// Keep one exclusive handle from file creation through publication. The
	// DELETE access is for renaming or discarding this very handle's file.
	// The name is one component. FILE_CREATE refuses an existing entry, and
	// FILE_OPEN_REPARSE_POINT prevents following a final reparse point.
	err = windows.NtCreateFile(&handle, windows.FILE_GENERIC_WRITE|windows.DELETE,
		&attrs, &windows.IO_STATUS_BLOCK{}, nil, windows.FILE_ATTRIBUTE_NORMAL, 0,
		windows.FILE_CREATE, windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_REPARSE_POINT,
		0, 0)
	if err != nil {
		return nil, exportWindowsError(err)
	}
	return &pinnedExportTemp{File: os.NewFile(uintptr(handle), name)}, nil
}

func (t *pinnedExportTemp) publish(name string, overwrite bool) error {
	// FILE_RENAME_INFORMATION with a simple name and no RootDirectory
	// renames the file within its pinned parent. The source is the open handle.
	var rename struct {
		Flags          uint32 // Also holds the ReplaceIfExists byte in the older format.
		RootDirectory  windows.Handle
		FileNameLength uint32
		FileName       [windows.MAX_PATH]uint16
	}
	fileName, err := windows.UTF16FromString(name)
	if err != nil {
		return err
	}
	if len(fileName) > len(rename.FileName) {
		return windows.ERROR_FILENAME_EXCED_RANGE
	}
	rename.FileNameLength = uint32(2 * (len(fileName) - 1))
	copy(rename.FileName[:], fileName)
	if overwrite {
		const fileRenameInformationEx = 65
		rename.Flags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS
		err = windows.NtSetInformationFile(windows.Handle(t.Fd()), &windows.IO_STATUS_BLOCK{},
			(*byte)(unsafe.Pointer(&rename)), uint32(unsafe.Sizeof(rename)), fileRenameInformationEx)
		if err == nil {
			t.published = true
			return nil
		}
		// Preserve overwrite on systems without extended rename support.
		rename.Flags = windows.FILE_RENAME_REPLACE_IF_EXISTS
	}
	err = windows.NtSetInformationFile(windows.Handle(t.Fd()), &windows.IO_STATUS_BLOCK{},
		(*byte)(unsafe.Pointer(&rename)), uint32(unsafe.Sizeof(rename)), windows.FileRenameInformation)
	if err != nil {
		return exportWindowsError(err)
	}
	t.published = true
	return nil
}

func (t *pinnedExportTemp) cleanup() {
	if !t.published {
		// FILE_DISPOSITION_INFORMATION marks the open file for deletion on close.
		deleteOnClose := byte(1)
		_ = windows.NtSetInformationFile(windows.Handle(t.Fd()), &windows.IO_STATUS_BLOCK{},
			&deleteOnClose, 1, windows.FileDispositionInformation)
	}
	_ = t.Close()
}

func exportWindowsError(err error) error {
	if status, ok := err.(windows.NTStatus); ok {
		return status.Errno()
	}
	return err
}
