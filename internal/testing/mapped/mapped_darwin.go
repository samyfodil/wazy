package mapped

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// mappedFiles lists the files lsof reports as mapped (FD "txt"): naming a
// mapping's file takes proc_info, which Go reaches only through cgo.
func mappedFiles(t testing.TB) ([]string, bool) {
	out, err := exec.Command("lsof", "-n", "-P", "-w", "-F", "fn", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		t.Logf("lsof: %v", err)
		return nil, false
	}
	var files []string
	txt := false
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "f"):
			txt = line == "ftxt"
		case strings.HasPrefix(line, "n") && txt:
			files = append(files, line[1:])
		}
	}
	return files, true
}
