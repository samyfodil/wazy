package wasip3

import (
	"bytes"
	"context"
	_ "embed"
	"os"
	"path/filepath"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/component"
)

// fs3.wasm is testdata/fs3/src/main.rs, built as cli3.wasm is.
//
//go:embed testdata/fs3.wasm
var fs3Wasm []byte

func runFS3(t *testing.T, mode string, fs wazy.FSConfig) string {
	t.Helper()
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)
	var out, errOut bytes.Buffer
	inst, err := component.Instantiate(ctx, r, fs3Wasm, With(Config{Args: []string{mode}, FS: fs, Stdout: &out, Stderr: &errOut})...)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close(ctx)
	if err := Run(ctx, inst); err != nil {
		t.Fatalf("Run: %v\nstdout: %s\nstderr: %s", err, out.String(), errOut.String())
	}
	return out.String()
}

func TestFS3_ReadOnly(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"greeting.txt": "hello\n", "sub/a.txt": "a", "sub/b.txt": "bb"} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := runFS3(t, "ro", wazy.NewFSConfig().WithReadOnlyDirMount(dir, "/"))
	want := `read="hello\n"
list=["a.txt", "b.txt"]
len=(2, true)
missing=err:NotFound
write=err:ReadOnlyFilesystem
mkdir=err:ReadOnlyFilesystem
remove=err:ReadOnlyFilesystem
escape=err:PermissionDenied
offset="llo\n"
dir-as-file=err:IsADirectory
file-as-dir=err:NotADirectory
`
	if got != want {
		t.Fatalf("read-only mount:\n%s\nwant:\n%s", got, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("the read-only mount gained new.txt: %v", err)
	}
}

func TestFS3_ReadWrite(t *testing.T) {
	dir := t.TempDir()
	got := runFS3(t, "rw", wazy.NewFSConfig().WithDirMount(dir, "/"))
	want := `write=()
append=()
read="onetwo"
set-len="0123"
mkdir=()
rename="onetwo"
old-gone=err:NotFound
link=6
symlink="d/f.txt"
through-link="onetwo"
is-link=true
set-times=1000000
exists=err:AlreadyExists
not-empty=err:DirectoryNotEmpty
cleanup=()
list=["g.txt"]
preopen=/
same=true false
hash=true true
flags=Ok(DescriptorFlags(READ)) Ok(DescriptorFlags(READ | WRITE)) Ok(DescriptorFlags(READ | MUTATE_DIRECTORY))
advise=Ok(()) type=Ok(DescriptorType::RegularFile)
read-only-write=Err(ErrorCode::BadDescriptor)
dir-open-write=Some(ErrorCode::IsDirectory)
`
	if got != want {
		t.Fatalf("writable mount:\n%s\nwant:\n%s", got, want)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "g.txt")); err != nil || string(b) != "0123" {
		t.Fatalf("g.txt on the host = %q, %v; want \"0123\"", b, err)
	}
}
