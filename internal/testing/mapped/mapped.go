// Package mapped tells a test whether a file is mapped into its own address
// space, so it can check that code was mapped from a cache file rather than
// copied.
package mapped

import (
	"path/filepath"
	"strings"
	"testing"
)

// Has reports whether the file at path is mapped. ok is false where the
// platform can't tell, and the caller should skip the check.
func Has(t testing.TB, path string) (has, ok bool) {
	files, ok := mappedFiles(t)
	if !ok {
		return false, false
	}
	want := canonical(path)
	for _, f := range files {
		if canonical(f) == want {
			return true, true
		}
	}
	return false, true
}

// Matching lists the mapped files whose name contains substr, spelled as Has
// compares them, for a failure message to show what was mapped instead.
func Matching(t testing.TB, substr string) []string {
	files, _ := mappedFiles(t)
	var out []string
	for _, f := range files {
		if c := canonical(f); strings.Contains(c, strings.ToLower(substr)) {
			out = append(out, c)
		}
	}
	return out
}

// canonical spells a path the way every listing can be compared with: macOS
// lists /tmp as /private/tmp, and Windows a device path in place of the drive
// and long names in place of 8.3 short ones.
func canonical(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	p = longPath(p)
	return strings.ToLower(filepath.ToSlash(strings.TrimPrefix(p, filepath.VolumeName(p))))
}
