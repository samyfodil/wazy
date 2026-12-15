// Package platform includes runtime-specific code needed for the compiler or otherwise.
package platform

import (
	"fmt"
	"os"
	"runtime"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/experimental"
)

// CompilerSupported includes constraints here and also the assembler.
func CompilerSupported() bool {
	return CompilerSupports(api.CoreFeaturesV2)
}

func CompilerSupports(features api.CoreFeatures) bool {
	if !nativeCompilerAvailable {
		return false
	}
	if !compilerPlatformSupports(features) {
		return false
	}
	// Won't panic
	return executableMmapSupported()
}

func compilerPlatformSupports(features api.CoreFeatures) bool {
	switch runtime.GOOS {
	// GOOS=android builds with the linux files, but reports itself as android. Where SELinux refuses
	// executable memory, executableMmapSupported says so.
	case "linux", "android", "darwin", "freebsd", "netbsd", "windows":
		if runtime.GOARCH == "arm64" {
			if features.IsEnabled(experimental.CoreFeaturesThreads) {
				return CpuFeatures.Has(CpuFeatureArm64Atomic)
			}
			return true
		}
		fallthrough
	// OpenBSD needs JIT code to run on MAP_STACK memory (see MakeStack), and
	// never enforces branch-target CFI on a Go process: the Go linker marks
	// every binary PT_OPENBSD_NOBTCFI, so JIT code needs no ENDBR64 or BTI
	// landing pads. Only amd64 runs in CI there.
	case "dragonfly", "solaris", "illumos", "openbsd":
		return runtime.GOARCH == "amd64" && amd64CompilerSupports(CpuFeatures)
	default:
		return false
	}
}

// amd64CompilerSupports reports whether flags has every extension the amd64 compiler emits unconditionally:
// SSE4.1, SSE4.2 (PCMPGTQ) and POPCNT. A CPU that has SSE4.1 but not the other two, such as Penryn, would
// otherwise run compiled code into SIGILL.
func amd64CompilerSupports(flags CpuFeatureFlags) bool {
	return flags.Has(CpuFeatureAmd64SSE4_1) && flags.Has(CpuFeatureAmd64SSE4_2) && flags.Has(CpuFeatureAmd64POPCNT)
}

// MmapCodeSegment allocates and returns a byte slice to copy executable code into.
//
// See https://man7.org/linux/man-pages/man2/mmap.2.html for mmap API and flags.
func MmapCodeSegment(size int) ([]byte, error) {
	if size == 0 {
		panic("BUG: MmapCodeSegment with zero length")
	}
	return mmapCodeSegment(size)
}

// CodeFileAlignment is the alignment MapCodeSegmentFromFile needs of a file
// offset: a multiple of the page size on every platform wazy runs on, and of
// the 64 KiB allocation granularity Windows requires of a view.
const CodeFileAlignment = 64 << 10

// MapCodeSegmentFromFile maps size bytes of f, starting at offset, as
// read-only executable memory, in place of MmapCodeSegment followed by a copy
// and MprotectCodeSegment. offset must be a multiple of CodeFileAlignment.
//
// Pages are read from the file on first use and shared, through the page
// cache, with every process mapping the same file, so code that never runs
// never becomes resident. The mapping outlives f: the caller may close f, and
// the file may be renamed over or unlinked, as long as it is not truncated
// or rewritten in place. Release it with MunmapCodeSegment.
//
// This fails, and the caller must copy the code instead, where a file can't
// be mapped executable: a noexec mount, a platform without mmap, or, on
// Windows, a build with Go before 1.27 or a volume without POSIX deletes (see
// mmap_file_unsupported.go and mmap_file_windows.go).
func MapCodeSegmentFromFile(f *os.File, offset int64, size int) ([]byte, error) {
	if size == 0 {
		panic("BUG: MapCodeSegmentFromFile with zero length")
	}
	if offset%CodeFileAlignment != 0 {
		return nil, fmt.Errorf("unaligned code offset %d", offset)
	}
	return mapCodeSegmentFromFile(f, offset, size)
}

// MunmapCodeSegment unmaps the given memory region.
func MunmapCodeSegment(code []byte) error {
	if len(code) == 0 {
		panic("BUG: MunmapCodeSegment with zero length")
	}
	return munmapCodeSegment(code)
}

func executableMmapSupported() bool {
	seg, err := MmapCodeSegment(1)
	if err != nil {
		return false
	}
	defer func() {
		_ = MunmapCodeSegment(seg)
	}()
	if err := MprotectCodeSegment(seg); err != nil {
		return false
	}
	return true
}
