package mapped

import (
	"os"
	"strings"
	"testing"
)

func mappedFiles(t testing.TB) ([]string, bool) {
	maps, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	// The path is everything after the fifth field, spaces included.
	for _, line := range strings.Split(string(maps), "\n") {
		rest := line
		for range 5 {
			_, rest, _ = strings.Cut(strings.TrimLeft(rest, " "), " ")
		}
		if name := strings.TrimLeft(rest, " "); name != "" {
			files = append(files, name)
		}
	}
	return files, true
}
