package mapped

import (
	"strings"
	"sync"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procGetMappedFileName = windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetMappedFileNameW")

const memMapped = 0x40000

// mappedFiles walks the address space, naming each file view with
// GetMappedFileName.
func mappedFiles(testing.TB) ([]string, bool) {
	var files []string
	var info windows.MemoryBasicInformation
	buf := make([]uint16, windows.MAX_LONG_PATH)
	for addr := uintptr(0); windows.VirtualQuery(addr, &info, unsafe.Sizeof(info)) == nil && info.RegionSize != 0; addr = info.BaseAddress + info.RegionSize {
		if info.Type != memMapped {
			continue
		}
		n, _, _ := procGetMappedFileName.Call(uintptr(windows.CurrentProcess()), info.BaseAddress,
			uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if n > 0 {
			files = append(files, drivePath(windows.UTF16ToString(buf[:n])))
		}
	}
	return files, true
}

// drivePath turns \Device\HarddiskVolumeN\rest into C:\rest. Dropping the
// device alone is not enough: GetLongPathName resolves a path with no drive
// against the current one, which need not be the file's.
func drivePath(p string) string {
	for drive, device := range driveDevices() {
		if rest, ok := strings.CutPrefix(p, device); ok && strings.HasPrefix(rest, `\`) {
			return drive + rest
		}
	}
	return p
}

var driveDevices = sync.OnceValue(func() map[string]string {
	devices := map[string]string{}
	mask, _ := windows.GetLogicalDrives()
	buf := make([]uint16, windows.MAX_PATH)
	for i := range 26 {
		if mask&(1<<i) == 0 {
			continue
		}
		drive := string(rune('A'+i)) + ":"
		name, _ := windows.UTF16PtrFromString(drive)
		if n, err := windows.QueryDosDevice(name, &buf[0], uint32(len(buf))); err == nil && n > 0 {
			devices[drive] = windows.UTF16ToString(buf[:n])
		}
	}
	return devices
})

func longPath(p string) string {
	u, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return p
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetLongPathName(u, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) > len(buf) {
		return p
	}
	return windows.UTF16ToString(buf[:n])
}
