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
	for _, line := range strings.Split(string(maps), "\n") {
		if fields := strings.Fields(line); len(fields) >= 6 {
			files = append(files, fields[5])
		}
	}
	return files, true
}
