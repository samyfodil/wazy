package wasifs

import (
	"testing"

	"github.com/samyfodil/wazy/internal/sysfs"
	"github.com/samyfodil/wazy/sys"
)

func TestJoinPath(t *testing.T) {
	tests := []struct {
		dir, rel string
		want     string
		wantOK   bool
	}{
		{".", "greeting.txt", "greeting.txt", true},
		{".", "sub/greeting.txt", "sub/greeting.txt", true},
		{"sub", "greeting.txt", "sub/greeting.txt", true},
		{".", ".", ".", true},    // "." names the directory itself
		{"sub", "", "sub", true}, // so does ""
		{"sub", "a/../b", "sub/b", true},
		{"sub", "./a", "sub/a", true},
		{"sub", "file/", "sub/file/", true}, // trailing slash survives

		// Escapes, all rejected -- see JoinPath's "# Escaping".
		{".", "/greeting.txt", "", false}, // rooted
		{".", "..", "", false},
		{".", "../escape", "", false},
		{"sub", "..", "", false},           // up out of the descriptor...
		{"sub", "../sibling", "", false},   // ...even when it stays on the mount
		{".", "a/../../escape", "", false}, // escapes only after cleaning
		{".", "sub/../../escape", "", false},
	}
	for _, tt := range tests {
		got, ok := JoinPath(tt.dir, tt.rel)
		if ok != tt.wantOK || (ok && got != tt.want) {
			t.Errorf("JoinPath(%q, %q) = (%q, %v), want (%q, %v)", tt.dir, tt.rel, got, ok, tt.want, tt.wantOK)
		}
	}
}

func TestResolveAndReadDir(t *testing.T) {
	dir := t.TempDir()
	fsys := sysfs.DirFS(dir)
	if errno := fsys.Mkdir("d", 0o755); errno != 0 {
		t.Fatal(errno)
	}
	f, errno := fsys.OpenFile("file", sys.O_CREAT|sys.O_WRONLY, 0o644)
	if errno != 0 {
		t.Fatal(errno)
	}
	f.Close()
	for _, tc := range []struct {
		rel   string
		want  string
		errno sys.Errno
	}{
		{"d/../file", "file", 0},
		{"missing/../file", "", sys.ENOENT},
		{"file/../d", "", sys.ENOTDIR},
		{"../x", "", sys.EPERM},
	} {
		got, errno := Resolve(fsys, ".", tc.rel)
		if got != tc.want || errno != tc.errno {
			t.Errorf("Resolve(%q) = %q, %v; want %q, %v", tc.rel, got, errno, tc.want, tc.errno)
		}
	}
	ents, errno := ReadDir(fsys, ".")
	if errno != 0 || len(ents) != 2 {
		t.Fatalf("ReadDir = %v, %v", ents, errno)
	}
	if _, errno := ReadDir(fsys, "file"); errno == 0 {
		t.Error("ReadDir of a file succeeded")
	}
}
