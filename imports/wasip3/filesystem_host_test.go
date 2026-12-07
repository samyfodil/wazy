package wasip3

import (
	"context"
	"errors"
	iofs "io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/component"
	"github.com/samyfodil/wazy/internal/sysfs"
	"github.com/samyfodil/wazy/sys"
)

// failFS is a directory whose operations fail with errno once fail is set:
// stat, opens, or the file an open returns.
type failFS struct {
	sys.FS
	stat, open, file sys.Errno
}

func (f *failFS) Stat(p string) (sys.Stat_t, sys.Errno) {
	if f.stat != 0 {
		return sys.Stat_t{}, f.stat
	}
	return f.FS.Stat(p)
}

func (f *failFS) Lstat(p string) (sys.Stat_t, sys.Errno) {
	if f.stat != 0 {
		return sys.Stat_t{}, f.stat
	}
	return f.FS.Lstat(p)
}

func (f *failFS) Readlink(string) (string, sys.Errno) { return "", sys.EIO }

func (f *failFS) OpenFile(p string, flag sys.Oflag, perm iofs.FileMode) (sys.File, sys.Errno) {
	if f.open != 0 {
		return nil, f.open
	}
	file, errno := f.FS.OpenFile(p, flag, perm)
	if errno != 0 || f.file == 0 {
		return file, errno
	}
	return &failFile{File: file, errno: f.file}, 0
}

type failFile struct {
	sys.File
	errno sys.Errno
}

func (f *failFile) Pread([]byte, int64) (int, sys.Errno)  { return 0, f.errno }
func (f *failFile) Pwrite([]byte, int64) (int, sys.Errno) { return 0, f.errno }
func (f *failFile) Write([]byte) (int, sys.Errno)         { return 0, f.errno }
func (f *failFile) Truncate(int64) sys.Errno              { return f.errno }
func (f *failFile) Sync() sys.Errno                       { return f.errno }
func (f *failFile) Utimens(int64, int64) sys.Errno        { return f.errno }
func (f *failFile) IsDir() (bool, sys.Errno)              { return false, f.errno }

// fsFixture is an fsHost bound to a live instance, over dir mounted
// writable at "/" through a failFS, read-only at "/ro" and writable as it is
// at "/rw".
type fsFixture struct {
	t    *testing.T
	x    *fsHost
	fail *failFS
	dir  string
}

func newFSFixture(t *testing.T) *fsFixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	fail := &failFS{FS: sysfs.DirFS(dir)}
	h := newHost(Config{FS: wazy.NewFSConfig().WithSysFSMount(fail, "/").WithReadOnlyDirMount(dir, "/ro").WithDirMount(dir, "/rw")})
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	t.Cleanup(func() { r.Close(ctx) })
	inst, err := component.Instantiate(ctx, r, fs3Wasm, h.options()...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inst.Close(ctx) })
	return &fsFixture{t: t, x: h.fs, fail: fail, dir: dir}
}

// open is a descriptor for path in mount m, with flags.
func (f *fsFixture) open(m int, path string, isDir bool, flags uint32) uint32 {
	return f.x.descs.add(&descriptor{fs: f.x.mounts[m].fs, mount: m, path: path, isDir: isDir, flags: flags})
}

func (f *fsFixture) root() uint32 { return f.open(0, ".", true, flagRead|flagMutateDirectory) }

func (f *fsFixture) call(fn component.HostFunc, args ...component.Value) component.Value {
	f.t.Helper()
	out, err := fn(context.Background(), args)
	if err != nil {
		f.t.Fatalf("host func: %v", err)
	}
	return out[0]
}

// code is the error-code name a result holds, or "" for ok.
func code(v component.Value) string {
	rv, _ := v.(component.ResultValue)
	if !rv.IsErr {
		return ""
	}
	return fsErrorCases[rv.Payload.(component.VariantValue).Disc]
}

// settled drives the instance until fr settles, and returns its error-code.
func (f *fsFixture) settled(fr *component.FutureReader) string {
	f.t.Helper()
	var got component.Value
	done := false
	fr.Get(func(_ component.CopyResult, v component.Value) {
		got, done = v, true
		fr.Close()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := f.x.h.inst.Drive(ctx, func() bool { return done }); err != nil {
		f.t.Fatalf("Drive: %v", err)
	}
	return code(got)
}

// streamed is the future of a (stream, future) pair, with the stream
// dropped.
func streamed(v component.Value) *component.FutureReader {
	pair := v.([]component.Value)
	switch s := pair[0].(type) {
	case *component.StreamReader:
		s.Close()
	}
	return pair[1].(*component.FutureReader)
}

func TestFS_Mounts(t *testing.T) {
	if got := mountsOf(nil); got != nil {
		t.Errorf("mountsOf(nil) = %v", got)
	}
	got := mountsOf(wazy.NewFSConfig().WithDirMount(t.TempDir(), "data").WithDirMount(t.TempDir(), "/abs"))
	if len(got) != 2 || got[0].guest != "/data" || got[1].guest != "/abs" {
		t.Errorf("mountsOf = %+v, want /data and /abs", got)
	}
}

// A descriptor the guest does not hold is a bug in the call, not an
// error-code: every method refuses it.
func TestFS_NotLive(t *testing.T) {
	f := newFSFixture(t)
	x, root := f.x, f.root()
	for name, fn := range map[string]component.HostFunc{
		"read-via-stream": x.readViaStream, "write-via-stream": x.writeViaStream(false),
		"read-directory": x.readDirectory, "advise": x.advise, "sync": x.sync(sys.File.Sync),
		"get-flags": x.getFlags, "get-type": x.getType, "set-size": x.setSize, "set-times": x.setTimes,
		"stat": x.stat, "stat-at": x.statAt, "metadata-hash": x.metadataHash, "open-at": x.openAt,
		"create-directory-at": x.atPath(sys.FS.Rmdir), "set-times-at": x.setTimesAt,
	} {
		if _, err := fn(context.Background(), []component.Value{uint32(999), nil, nil, nil, nil}); err == nil || !strings.Contains(err.Error(), "not live") {
			t.Errorf("%s on a dead descriptor = %v", name, err)
		}
	}
	for name, args := range map[string][]component.Value{
		"is-same-object a": {uint32(999), root}, "is-same-object b": {root, uint32(999)},
	} {
		if _, err := x.isSameObject(context.Background(), args); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	for name, args := range map[string][]component.Value{
		"rename-at from": {uint32(999), "a", root, "b"}, "rename-at to": {root, "a", uint32(999), "b"},
	} {
		if _, err := x.renameAt(context.Background(), args); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := x.writeViaStream(false)(context.Background(), []component.Value{root, "not a stream", uint64(0)}); err == nil || !strings.Contains(err.Error(), "not a stream") {
		t.Errorf("write-via-stream of a string = %v", err)
	}
}

// A path method on a file, or a path that leaves the mount, fails with the
// error-code a guest can act on.
func TestFS_PathErrors(t *testing.T) {
	f := newFSFixture(t)
	x, root := f.x, f.root()
	file := f.open(0, "f.txt", false, flagRead)
	for name, fn := range map[string]func(dir uint32, path string) component.Value{
		"stat-at":          func(d uint32, p string) component.Value { return f.call(x.statAt, d, uint32(0), p) },
		"metadata-hash-at": func(d uint32, p string) component.Value { return f.call(x.metadataHashAt, d, uint32(0), p) },
		"open-at": func(d uint32, p string) component.Value {
			return f.call(x.openAt, d, uint32(0), p, uint32(0), flagRead)
		},
		"set-times-at": func(d uint32, p string) component.Value {
			return f.call(x.setTimesAt, d, uint32(0), p, variant(0, nil), variant(0, nil))
		},
		"unlink-file-at":      func(d uint32, p string) component.Value { return f.call(x.atPath(sys.FS.Unlink), d, p) },
		"readlink-at":         func(d uint32, p string) component.Value { return f.call(x.readlinkAt, d, p) },
		"symlink-at":          func(d uint32, p string) component.Value { return f.call(x.symlinkAt, d, "t", p) },
		"link-at":             func(d uint32, p string) component.Value { return f.call(x.linkAt, d, uint32(0), p, root, "n") },
		"link-at to":          func(d uint32, p string) component.Value { return f.call(x.linkAt, root, uint32(0), "f.txt", d, p) },
		"rename-at":           func(d uint32, p string) component.Value { return f.call(x.renameAt, d, p, root, "n") },
		"rename-at to":        func(d uint32, p string) component.Value { return f.call(x.renameAt, root, "f.txt", d, p) },
		"remove-directory-at": func(d uint32, p string) component.Value { return f.call(x.atPath(sys.FS.Rmdir), d, p) },
	} {
		if got := code(fn(file, "x")); got != "not-directory" {
			t.Errorf("%s on a file = %q, want not-directory", name, got)
		}
		if got := code(fn(root, "../x")); got != "not-permitted" {
			t.Errorf("%s out of the mount = %q, want not-permitted", name, got)
		}
	}
	ro := f.open(1, ".", true, flagRead|flagMutateDirectory)
	if got := code(f.call(x.renameAt, root, "f.txt", ro, "g.txt")); got != "cross-device" {
		t.Errorf("rename-at across mounts = %q", got)
	}
	if got := code(f.call(x.linkAt, root, uint32(0), "f.txt", ro, "g.txt")); got != "cross-device" {
		t.Errorf("link-at across mounts = %q", got)
	}
	if got := code(f.call(x.readlinkAt, root, "f.txt")); got != "io" {
		t.Errorf("readlink-at through a failing mount = %q, want io", got)
	}
	if got := code(f.call(x.statAt, root, uint32(0), "nope")); got != "no-entry" {
		t.Errorf("stat-at of nothing = %q", got)
	}
}

// What a mount reports comes back as the matching error-code.
func TestFS_MountErrors(t *testing.T) {
	f := newFSFixture(t)
	x, root := f.x, f.root()
	file := f.open(0, "f.txt", false, flagRead|flagWrite)
	readOnly := f.open(0, "f.txt", false, flagRead)
	writeOnly := f.open(0, "f.txt", false, flagWrite)

	f.fail.stat = sys.EACCES
	for name, fn := range map[string]component.HostFunc{"get-type": x.getType, "stat": x.stat, "metadata-hash": x.metadataHash} {
		if got := code(f.call(fn, file)); got != "access" {
			t.Errorf("%s with stat failing = %q", name, got)
		}
	}
	if got := code(f.call(x.metadataHashAt, root, uint32(0), "f.txt")); got != "access" {
		t.Errorf("metadata-hash-at with stat failing = %q", got)
	}
	if f.call(x.isSameObject, file, root) != false {
		t.Error("is-same-object with stat failing is true")
	}
	f.fail.stat = 0
	if f.call(x.isSameObject, file, readOnly) != true {
		t.Error("is-same-object of two descriptors of one file is false")
	}
	other := f.open(1, ".", true, flagRead)
	f.fail.stat = sys.EIO
	if f.call(x.isSameObject, other, file) != false {
		t.Error("is-same-object with the second stat failing is true")
	}
	f.fail.stat = 0

	f.fail.open = sys.ENOENT
	for name, fn := range map[string]component.HostFunc{"set-size": x.setSize, "sync": x.sync(sys.File.Sync)} {
		if got := code(f.call(fn, file, uint64(1))); got != "no-entry" {
			t.Errorf("%s with open failing = %q", name, got)
		}
	}
	if got := code(f.call(x.openAt, root, uint32(0), "f.txt", uint32(0), flagRead)); got != "no-entry" {
		t.Errorf("open-at with open failing = %q", got)
	}
	if got := code(f.call(x.setTimesAt, root, uint32(0), "f.txt", variant(1, nil), variant(0, nil))); got != "no-entry" {
		t.Errorf("set-times-at, not following, with open failing = %q", got)
	}
	if got := f.settled(streamed(f.call(x.readViaStream, file, uint64(0)))); got != "no-entry" {
		t.Errorf("read-via-stream with open failing = %q", got)
	}
	if got := f.settled(streamed(f.call(x.readDirectory, root))); got != "no-entry" {
		t.Errorf("read-directory with open failing = %q", got)
	}
	_, sr := newStream(x.h.inst, &fsTypesOnce().u8Elem, nil)
	if got := f.settled(f.call(x.writeViaStream(true), file, sr).(*component.FutureReader)); got != "no-entry" {
		t.Errorf("append-via-stream with open failing = %q", got)
	}
	f.fail.open = 0

	f.fail.file = sys.EIO
	for name, v := range map[string]component.Value{
		"set-size":     f.call(x.setSize, file, uint64(1)),
		"sync":         f.call(x.sync(sys.File.Sync), file),
		"set-times-at": f.call(x.setTimesAt, root, uint32(0), "f.txt", variant(1, nil), variant(0, nil)),
		"open-at":      f.call(x.openAt, root, uint32(0), "f.txt", uint32(0), flagRead),
	} {
		if got := code(v); got != "io" {
			t.Errorf("%s with the file failing = %q", name, got)
		}
	}
	if got := f.settled(streamed(f.call(x.readViaStream, file, uint64(0)))); got != "io" {
		t.Errorf("read-via-stream with Pread failing = %q", got)
	}
	for _, appending := range []bool{false, true} {
		sw, sr := newStream(x.h.inst, &fsTypesOnce().u8Elem, nil)
		args := []component.Value{file, sr, uint64(0)}
		fr := f.call(x.writeViaStream(appending), args...).(*component.FutureReader)
		sw.WriteBytes([]byte("x"), func(component.CopyResult, uint32) { sw.Close() })
		if got := f.settled(fr); got != "io" {
			t.Errorf("write-via-stream (appending %v) with the write failing = %q", appending, got)
		}
	}
	f.fail.file = 0

	if got := code(f.call(x.setSize, root, uint64(1))); got != "is-directory" {
		t.Errorf("set-size of a directory = %q", got)
	}
	if got := code(f.call(x.setSize, readOnly, uint64(1))); got != "bad-descriptor" {
		t.Errorf("set-size of a read-only file = %q", got)
	}
	if got := code(f.call(x.sync(sys.File.Sync), readOnly)); got != "" {
		t.Errorf("sync of a read-only file = %q, want ok", got)
	}
	if got := code(f.call(x.sync(sys.File.Datasync), root)); got != "" {
		t.Errorf("sync-data of a directory = %q, want ok", got)
	}
	if got := f.settled(streamed(f.call(x.readViaStream, writeOnly, uint64(0)))); got != "bad-descriptor" {
		t.Errorf("read-via-stream of a write-only file = %q", got)
	}
	for name, desc := range map[string]uint32{"directory": root, "read-only file": readOnly} {
		_, sr := newStream(x.h.inst, &fsTypesOnce().u8Elem, nil)
		want := map[string]string{"directory": "is-directory", "read-only file": "bad-descriptor"}[name]
		if got := f.settled(f.call(x.writeViaStream(false), desc, sr, uint64(0)).(*component.FutureReader)); got != want {
			t.Errorf("write-via-stream to a %s = %q, want %s", name, got, want)
		}
	}
	if got := code(f.call(x.advise, file, uint64(0), uint64(0), uint32(0))); got != "" {
		t.Errorf("advise = %q", got)
	}
}

// A guest that drops the stream it reads ends the operation as a success.
func TestFS_ReaderDropped(t *testing.T) {
	f := newFSFixture(t)
	if got := f.settled(streamed(f.call(f.x.readDirectory, f.root()))); got != "" {
		t.Errorf("read-directory, dropped = %q, want ok", got)
	}
	if got := f.settled(streamed(f.call(f.x.readViaStream, f.open(0, "f.txt", false, flagRead), uint64(0)))); got != "" {
		t.Errorf("read-via-stream, dropped = %q, want ok", got)
	}
	if got := f.settled(streamed(f.call(f.x.readDirectory, f.open(0, "f.txt", false, flagRead)))); got != "not-directory" {
		t.Errorf("read-directory of a file = %q", got)
	}
}

// An empty write is no write: the stream goes on to the next.
func TestFS_WriteEmptyChunk(t *testing.T) {
	f := newFSFixture(t)
	sw, sr := newStream(f.x.h.inst, &fsTypesOnce().u8Elem, nil)
	fr := f.call(f.x.writeViaStream(false), f.open(0, "f.txt", false, flagWrite), sr, uint64(1)).(*component.FutureReader)
	sw.WriteBytes(nil, func(component.CopyResult, uint32) {
		sw.WriteBytes([]byte("ELL"), func(component.CopyResult, uint32) { sw.Close() })
	})
	if got := f.settled(fr); got != "" {
		t.Fatalf("write-via-stream = %q", got)
	}
	if b, err := os.ReadFile(filepath.Join(f.dir, "f.txt")); err != nil || string(b) != "hELLo" {
		t.Fatalf("f.txt = %q, %v", b, err)
	}
}

// A directory opened under one that may mutate keeps mutate-directory if it
// asks; one that does not ask, or is opened under one that may not, lacks it.
func TestFS_OpenDirectoryFlags(t *testing.T) {
	f := newFSFixture(t)
	x := f.x
	flagsOf := func(parent uint32, asked uint32) uint32 {
		res := f.call(x.openAt, parent, uint32(0), "d", openDirectory, asked).(component.ResultValue)
		if res.IsErr {
			t.Fatalf("open-at d: %v", res.Payload)
		}
		rep, err := x.h.inst.Resources().TakeOwn(descriptorTag, res.Payload.(uint32))
		if err != nil {
			t.Fatal(err)
		}
		got := f.call(x.getFlags, rep).(component.ResultValue)
		return got.Payload.(uint32)
	}
	if got := flagsOf(f.root(), flagRead|flagMutateDirectory); got != flagRead|flagMutateDirectory {
		t.Errorf("asked for mutate under a mutable root: %b", got)
	}
	if got := flagsOf(f.root(), flagRead); got != flagRead {
		t.Errorf("did not ask: %b", got)
	}
	if got := flagsOf(f.open(0, ".", true, flagRead), flagRead|flagMutateDirectory); got != flagRead {
		t.Errorf("asked under a root that may not: %b", got)
	}
}

func TestFS_SetTimes(t *testing.T) {
	f := newFSFixture(t)
	x, root := f.x, f.root()
	at := func(sec int64) component.Value { return variant(2, []component.Value{sec, uint32(0)}) }
	mtime := func() int64 {
		st, err := os.Lstat(filepath.Join(f.dir, "f.txt"))
		if err != nil {
			t.Fatal(err)
		}
		return st.ModTime().Unix()
	}
	if got := code(f.call(x.setTimes, f.open(0, "f.txt", false, flagWrite), variant(0, nil), at(1000))); got != "" || mtime() != 1000 {
		t.Errorf("set-times = %q, mtime %d", got, mtime())
	}
	if got := code(f.call(x.setTimesAt, root, pathSymlinkFollow, "f.txt", variant(0, nil), at(2000))); got != "" || mtime() != 2000 {
		t.Errorf("set-times-at, following = %q, mtime %d", got, mtime())
	}
	if got := code(f.call(x.setTimesAt, root, uint32(0), "f.txt", variant(0, nil), at(3000))); got != "" || mtime() != 3000 {
		t.Errorf("set-times-at = %q, mtime %d", got, mtime())
	}
	rw := f.open(2, ".", true, flagRead)
	if got := code(f.call(x.setTimesAt, rw, uint32(0), "f.txt", variant(0, nil), at(3500))); got != "" || mtime() != 3500 {
		t.Errorf("set-times-at on a mount that sets a link's own times = %q, mtime %d", got, mtime())
	}
	ro := f.open(1, ".", true, flagRead)
	if got := code(f.call(x.setTimesAt, ro, uint32(0), "f.txt", variant(0, nil), at(4000))); got != "read-only" || mtime() != 3500 {
		t.Errorf("set-times-at on a read-only mount = %q, mtime %d", got, mtime())
	}
	x.h.cfg.WallClock = func() time.Time { return time.Unix(5000, 0) }
	if got := code(f.call(x.setTimes, f.open(0, "f.txt", false, flagWrite), variant(0, nil), variant(1, nil))); got != "" || mtime() != 5000 {
		t.Errorf("set-times now = %q, mtime %d", got, mtime())
	}
	if got := x.timestamp(variant(2, "not a record")); got != sys.UTIME_OMIT {
		t.Errorf("timestamp of a malformed instant = %d", got)
	}
}

func TestFS_Types(t *testing.T) {
	for mode, want := range map[iofs.FileMode]uint32{
		iofs.ModeDir: typeDirectory, iofs.ModeSymlink: typeSymbolicLink, iofs.ModeNamedPipe: typeFIFO,
		iofs.ModeSocket: typeSocket, iofs.ModeDevice | iofs.ModeCharDevice: typeCharacterDevice,
		iofs.ModeDevice: typeBlockDevice, iofs.ModeIrregular: typeOther, 0: typeRegularFile,
	} {
		if got := descType(mode).Disc; got != want {
			t.Errorf("descType(%v) = %d, want %d", mode, got, want)
		}
	}
	if instantOf(0) != nil {
		t.Error("instantOf(0) is a time")
	}
	if got := errnoCode(errors.New("not an errno")); got.Disc != codeIO.Disc {
		t.Errorf("errnoCode of a plain error = %v", got)
	}
	if got := errnoCode(sys.EAGAIN); got.Disc != codeIO.Disc {
		t.Errorf("errnoCode of an unmapped errno = %v", got)
	}
	defer func() {
		if recover() == nil {
			t.Error("fsCode of no case did not panic")
		}
	}()
	fsCode("no-such-case")
}

func TestNewStreamOfABadType(t *testing.T) {
	f := newFSFixture(t)
	for name, mk := range map[string]func(){
		"stream": func() { newStream(f.x.h.inst, &component.TypeRef{TypeIndex: new(uint32)}, nil) },
		"future": func() { newFuture(f.x.h.inst, &component.TypeRef{TypeIndex: new(uint32)}, nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s of an unresolvable type did not panic", name)
				}
			}()
			mk()
		}()
	}
}

func TestNowFails(t *testing.T) {
	boom := errors.New("boom")
	if err := now(func(context.Context, []component.Value) ([]component.Value, error) { return nil, boom })(context.Background(), nil, nil); !errors.Is(err, boom) {
		t.Errorf("now = %v", err)
	}
}
