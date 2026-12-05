//go:build windows && go1.27

package platform

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileSupportsPosixUnlinkRename is FILE_SUPPORTS_POSIX_UNLINK_RENAME.
const fileSupportsPosixUnlinkRename = 0x400

var procReOpenFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile")

// mapCodeSegmentFromFile maps a PAGE_EXECUTE_READ view of f.
//
// A view keeps the file from being deleted or replaced unless the volume
// deletes and renames with POSIX semantics, which unlink a file from its
// directory while it is still open or mapped, so other volumes copy. Since Go
// 1.27, os.Remove, os.RemoveAll and os.Rename all use them where they can.
//
// An executable section needs a handle with execute access, which os.Open
// does not ask for, so f's handle is reopened with it: the same file, so
// nothing can replace it between the checksum read through f and the map.
func mapCodeSegmentFromFile(f *os.File, offset int64, size int) ([]byte, error) {
	var fsFlags uint32
	if err := windows.GetVolumeInformationByHandle(windows.Handle(f.Fd()), nil, 0, nil, nil, &fsFlags, nil, 0); err != nil {
		return nil, err
	}
	if fsFlags&fileSupportsPosixUnlinkRename == 0 {
		return nil, errors.ErrUnsupported
	}
	r, _, err := procReOpenFile.Call(f.Fd(), windows.GENERIC_READ|windows.GENERIC_EXECUTE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, 0)
	h := windows.Handle(r)
	if h == windows.InvalidHandle {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(h) }()

	end := uint64(offset) + uint64(size)
	section, err := windows.CreateFileMapping(h, nil, windows.PAGE_EXECUTE_READ, uint32(end>>32), uint32(end), nil)
	if err != nil {
		return nil, err
	}
	// The view keeps the section and the file alive, so neither handle is
	// needed past MapViewOfFile.
	defer func() { _ = windows.CloseHandle(section) }()
	addr, err := windows.MapViewOfFile(section, windows.FILE_MAP_READ|windows.FILE_MAP_EXECUTE,
		uint32(uint64(offset)>>32), uint32(offset), uintptr(size))
	if err != nil {
		return nil, err
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(addr)), size), nil
}
