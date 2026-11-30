package mapped

import (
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
			files = append(files, deviceRelative(windows.UTF16ToString(buf[:n])))
		}
	}
	return files, true
}

// deviceRelative turns \Device\HarddiskVolumeN\rest into \rest, which compares
// equal to a path with its drive removed.
func deviceRelative(p string) string {
	const prefix = `\Device\`
	if len(p) <= len(prefix) || p[:len(prefix)] != prefix {
		return p
	}
	rest := p[len(prefix):]
	for i := 0; i < len(rest); i++ {
		if rest[i] == '\\' {
			return rest[i:]
		}
	}
	return p
}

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
