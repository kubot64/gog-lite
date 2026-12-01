package cmd

import (
	"encoding/binary"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

func protectExportDirectory(root *os.Root) (*os.File, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return nil, checkDarwinExportDirectory(dir)
}

func checkDarwinExportDirectory(dir *os.File) error {
	// Read ownership, mode and ACL in one fgetattrlist call on the opened
	// directory. POSIX bits alone do not expose ACL rights like delete_child.
	const (
		ownerID          = 0x00008000 // ATTR_CMN_OWNERID
		accessMask       = 0x00020000 // ATTR_CMN_ACCESSMASK
		extendedSecurity = 0x00400000 // ATTR_CMN_EXTENDED_SECURITY
	)
	attrs := struct {
		bitmapCount, reserved                 uint16
		common, volume, directory, file, fork uint32
	}{bitmapCount: 5, common: ownerID | accessMask | extendedSecurity}
	var buf [4096]byte
	_, _, errno := syscall.Syscall6(syscall.SYS_FGETATTRLIST, dir.Fd(), uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0)
	if errno != 0 {
		return fmt.Errorf("read directory ACL: %w", errno)
	}

	// Size, owner, mode, and then an attrreference. The offset is relative
	// to the reference itself. A zero-length reference means no ACL.
	read := binary.NativeEndian.Uint32
	size, length := int(read(buf[0:4])), int(read(buf[16:20]))
	if size < 20 || size > len(buf) {
		return fmt.Errorf("invalid directory ACL attributes")
	}
	if err := checkExportDirectoryMode(read(buf[4:8]), read(buf[8:12])); err != nil {
		return err
	}
	if length == 0 {
		return nil
	}
	start := 12 + int(int32(read(buf[12:16])))
	if start < 20 || start > size || length > size-start {
		return fmt.Errorf("invalid directory ACL reference")
	}

	const (
		filesecMagic = 0x012cc16d
		filesecSize  = 44
		entrySize    = 24
		// The other allow bits can mutate an object or its children.
		readOnlyRights = (1 << 1) | (1 << 3) | (1 << 7) | (1 << 9) | (1 << 11) | (1 << 20) | (1 << 22) | (1 << 24)
	)
	data := buf[start : start+length]
	if len(data) < filesecSize || read(data[:4]) != filesecMagic {
		return fmt.Errorf("invalid directory ACL metadata")
	}
	count := read(data[36:40])
	if count == ^uint32(0) {
		return nil // KAUTH_FILESEC_NOACL
	}
	if int(count) > (len(data)-filesecSize)/entrySize {
		return fmt.Errorf("incomplete directory ACL metadata")
	}
	for i := 0; i < int(count); i++ {
		entry := data[filesecSize+i*entrySize:]
		kind, rights := read(entry[16:20])&0xf, read(entry[20:24])
		if kind == 2 || (kind == 1 && rights & ^uint32(readOnlyRights) == 0) {
			continue // Deny-only entries and read-only grants do not permit renames.
		}
		return fmt.Errorf("allowed output path crosses a directory with a mutable ACL")
	}
	return nil
}
