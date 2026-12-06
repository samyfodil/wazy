package wasip3

import (
	"context"
	"fmt"
	"io"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/component"
	"github.com/samyfodil/wazy/internal/sysfs"
	"github.com/samyfodil/wazy/internal/wasifs"
	"github.com/samyfodil/wazy/sys"
)

// mount is one preopened directory: its filesystem and the absolute guest
// path get-directories names it by.
type mount struct {
	fs    sys.FS
	guest string
}

// mountsOf is cfg's mounts, in the order they were configured.
func mountsOf(cfg wazy.FSConfig) []mount {
	p, ok := cfg.(interface {
		Preopens() ([]sys.FS, []string)
	})
	if !ok {
		return nil
	}
	fss, paths := p.Preopens()
	out := make([]mount, len(fss))
	for i, f := range fss {
		g := paths[i]
		if g == "" || g[0] != '/' {
			g = "/" + g
		}
		out[i] = mount{fs: f, guest: g}
	}
	return out
}

// descriptor is a wasi:filesystem descriptor: a path in a mount, opened as a
// file or a directory with flags. It holds no open file; each operation
// opens what it acts on, so a descriptor a guest drops leaks nothing.
type descriptor struct {
	fs    sys.FS
	mount int
	path  string
	isDir bool
	flags uint32
}

func (d *descriptor) readable() bool { return d.flags&flagRead != 0 }
func (d *descriptor) writable() bool { return d.flags&flagWrite != 0 }

type fsHost struct {
	h      *host
	mounts []mount
	descs  table[*descriptor]
}

func (x *fsHost) desc(v component.Value) (*descriptor, error) {
	rep, _ := v.(uint32)
	d, ok := x.descs.get(rep)
	if !ok {
		return nil, fmt.Errorf("wasi:filesystem: descriptor %d is not live", rep)
	}
	return d, nil
}

// dir is the directory descriptor v names and path resolved under it, or the
// error-code result for why not.
func (x *fsHost) dir(v, path component.Value) (*descriptor, string, component.Value, error) {
	d, err := x.desc(v)
	if err != nil {
		return nil, "", nil, err
	}
	if !d.isDir {
		return nil, "", errResult(codeNotDirectory), nil
	}
	p, _ := path.(string)
	full, errno := wasifs.Resolve(d.fs, d.path, p)
	if errno != 0 {
		return nil, "", errResult(errnoCode(errno)), nil
	}
	return d, full, nil, nil
}

func okResult(v component.Value) []component.Value {
	return []component.Value{component.ResultValue{Payload: v}}
}

func errnoResult(errno sys.Errno) []component.Value {
	if errno != 0 {
		return []component.Value{errResult(errnoCode(errno))}
	}
	return okResult(nil)
}

// now is fn as an async import that completes at once: these calls do their
// I/O while the guest waits, as a sync call would.
func now(fn component.HostFunc) component.AsyncHostFunc {
	return func(ctx context.Context, args []component.Value, call *component.AsyncCall) error {
		out, err := fn(ctx, args)
		if err != nil {
			return err
		}
		call.Resolve(out)
		return nil
	}
}

func (h *host) fsOptions(v string) []component.Option {
	x := h.fs
	t := fsTypesOnce()
	types := iface("filesystem", "types", v)
	reg := func(name string, fn component.HostFunc, params []component.TypeRef, result component.TypeRef) component.Option {
		return component.WithImportCustom(types, name, fn, t.tbl.Func(params, result), t.tbl.Resolver())
	}
	async := func(name string, fn component.HostFunc, params []component.TypeRef, result component.TypeRef) component.Option {
		return component.WithAsyncImportCustom(types, name, now(fn), t.tbl.Func(params, result), t.tbl.Resolver())
	}
	b := t.borrow
	return []component.Option{
		component.WithResourceTag(types, "descriptor", descriptorTag),
		component.WithImportCustom(iface("filesystem", "preopens", v), "get-directories", x.getDirectories, t.tbl.Func(nil, t.preopens), t.tbl.Resolver()),
		reg("[method]descriptor.read-via-stream", x.readViaStream, refs(b, t.u64), t.readResult),
		reg("[method]descriptor.write-via-stream", x.writeViaStream(false), refs(b, t.bytes, t.u64), t.outcomeFuture),
		reg("[method]descriptor.append-via-stream", x.writeViaStream(true), refs(b, t.bytes), t.outcomeFuture),
		reg("[method]descriptor.read-directory", x.readDirectory, refs(b), t.entriesResult),
		async("[method]descriptor.advise", x.advise, refs(b, t.u64, t.u64, t.advice), t.ok),
		async("[method]descriptor.sync-data", x.sync(sys.File.Datasync), refs(b), t.ok),
		async("[method]descriptor.sync", x.sync(sys.File.Sync), refs(b), t.ok),
		async("[method]descriptor.get-flags", x.getFlags, refs(b), t.flagsResult),
		async("[method]descriptor.get-type", x.getType, refs(b), t.typeResult),
		async("[method]descriptor.set-size", x.setSize, refs(b, t.u64), t.ok),
		async("[method]descriptor.set-times", x.setTimes, refs(b, t.newTimestamp, t.newTimestamp), t.ok),
		async("[method]descriptor.create-directory-at", x.atPath(func(fs sys.FS, p string) sys.Errno { return fs.Mkdir(p, 0o755) }), refs(b, t.str), t.ok),
		async("[method]descriptor.remove-directory-at", x.atPath(sys.FS.Rmdir), refs(b, t.str), t.ok),
		async("[method]descriptor.unlink-file-at", x.atPath(sys.FS.Unlink), refs(b, t.str), t.ok),
		async("[method]descriptor.stat", x.stat, refs(b), t.statResult),
		async("[method]descriptor.stat-at", x.statAt, refs(b, t.pathFlags, t.str), t.statResult),
		async("[method]descriptor.set-times-at", x.setTimesAt, refs(b, t.pathFlags, t.str, t.newTimestamp, t.newTimestamp), t.ok),
		async("[method]descriptor.link-at", x.linkAt, refs(b, t.pathFlags, t.str, b, t.str), t.ok),
		async("[method]descriptor.open-at", x.openAt, refs(b, t.pathFlags, t.str, t.openFlags, t.descFlags), t.openResult),
		async("[method]descriptor.readlink-at", x.readlinkAt, refs(b, t.str), t.stringResult),
		async("[method]descriptor.rename-at", x.renameAt, refs(b, t.str, b, t.str), t.ok),
		async("[method]descriptor.symlink-at", x.symlinkAt, refs(b, t.str, t.str), t.ok),
		async("[method]descriptor.is-same-object", x.isSameObject, refs(b, b), t.boolean),
		async("[method]descriptor.metadata-hash", x.metadataHash, refs(b), t.hashResult),
		async("[method]descriptor.metadata-hash-at", x.metadataHashAt, refs(b, t.pathFlags, t.str), t.hashResult),
	}
}

func (x *fsHost) dtor() component.Option {
	return component.WithHostResourceDtor(descriptorTag, func(_ context.Context, rep uint32) error {
		x.descs.remove(rep)
		return nil
	})
}

// getDirectories mints a descriptor for each mount, every call.
func (x *fsHost) getDirectories(context.Context, []component.Value) ([]component.Value, error) {
	out := make([]component.Value, len(x.mounts))
	for i, m := range x.mounts {
		rep := x.descs.add(&descriptor{fs: m.fs, mount: i, path: ".", isDir: true, flags: flagRead | flagMutateDirectory})
		out[i] = []component.Value{x.h.inst.Resources().NewOwn(descriptorTag, rep), m.guest}
	}
	return []component.Value{out}, nil
}

// failedStream is a stream that has ended and a future of code: what an
// operation that cannot start returns.
func (x *fsHost) failedStream(elem *component.TypeRef, code component.VariantValue) []component.Value {
	t := fsTypesOnce()
	w, r := newStream(x.h.inst, elem, t.tbl.Resolver())
	w.Close()
	fw, fr := newFuture(x.h.inst, &t.outcome, t.tbl.Resolver())
	settle(fw, errResult(code))
	return []component.Value{[]component.Value{r, fr}}
}

// outcome is a future of how an operation went, completed by the returned
// func with err: nil for ok.
func (x *fsHost) outcome() (*component.FutureReader, func(err error)) {
	t := fsTypesOnce()
	fw, fr := newFuture(x.h.inst, &t.outcome, t.tbl.Resolver())
	return fr, func(err error) {
		if err != nil {
			settle(fw, errResult(errnoCode(err)))
			return
		}
		settle(fw, component.ResultValue{})
	}
}

func (x *fsHost) readViaStream(_ context.Context, args []component.Value) ([]component.Value, error) {
	t := fsTypesOnce()
	d, err := x.desc(args[0])
	if err != nil {
		return nil, err
	}
	switch {
	case d.isDir:
		return x.failedStream(&t.u8Elem, codeIsDirectory), nil
	case !d.readable():
		return x.failedStream(&t.u8Elem, codeBadDescriptor), nil
	}
	f, errno := d.fs.OpenFile(d.path, sys.O_RDONLY, 0)
	if errno != 0 {
		return x.failedStream(&t.u8Elem, errnoCode(errno)), nil
	}
	sw, sr := newStream(x.h.inst, &t.u8Elem, nil)
	fr, done := x.outcome()
	off, _ := args[1].(uint64)
	p := &pump{inst: x.h.inst, w: sw, read: func(b []byte) (int, error) {
		n, errno := f.Pread(b, int64(off))
		off += uint64(n)
		switch {
		case errno != 0:
			return n, errno
		case n == 0:
			return 0, io.EOF
		}
		return n, nil
	}, end: func(err error) {
		f.Close()
		done(err)
	}}
	p.start()
	return []component.Value{[]component.Value{sr, fr}}, nil
}

// writeViaStream is write-via-stream, or append-via-stream when appending:
// what the guest writes to the stream goes to the file, and the future
// says how that went once the guest drops the stream.
func (x *fsHost) writeViaStream(appending bool) component.HostFunc {
	return func(_ context.Context, args []component.Value) ([]component.Value, error) {
		d, err := x.desc(args[0])
		if err != nil {
			return nil, err
		}
		r, ok := args[1].(*component.StreamReader)
		if !ok {
			return nil, fmt.Errorf("wasi:filesystem: data is %T, not a stream", args[1])
		}
		fr, done := x.outcome()
		fail := func(err error) ([]component.Value, error) {
			r.Close()
			done(err)
			return []component.Value{fr}, nil
		}
		switch {
		case d.isDir:
			return fail(sys.EISDIR)
		case !d.writable():
			return fail(sys.EBADF)
		}
		flag := sys.O_WRONLY
		if appending {
			flag |= sys.O_APPEND
		}
		f, errno := d.fs.OpenFile(d.path, flag, 0)
		if errno != 0 {
			return fail(errno)
		}
		var off int64
		if !appending {
			o, _ := args[2].(uint64)
			off = int64(o)
		}
		drain(r, func(p []byte) error {
			for len(p) > 0 {
				var n int
				var errno sys.Errno
				if appending {
					n, errno = f.Write(p)
				} else {
					n, errno = f.Pwrite(p, off)
				}
				if errno != 0 {
					return errno
				}
				off += int64(n)
				p = p[n:]
			}
			return nil
		}, func(err error) {
			f.Close()
			done(err)
		})
		return []component.Value{fr}, nil
	}
}

// readDirectory streams the directory's entries as listed when it is
// called: readdir(3) promises nothing stronger against a directory changing.
func (x *fsHost) readDirectory(_ context.Context, args []component.Value) ([]component.Value, error) {
	t := fsTypesOnce()
	d, err := x.desc(args[0])
	if err != nil {
		return nil, err
	}
	if !d.isDir {
		return x.failedStream(&t.entry, codeNotDirectory), nil
	}
	ents, errno := wasifs.ReadDir(d.fs, d.path)
	if errno != 0 {
		return x.failedStream(&t.entry, errnoCode(errno)), nil
	}
	vals := make([]component.Value, len(ents))
	for i, e := range ents {
		vals[i] = []component.Value{descType(e.Type), e.Name}
	}
	sw, sr := newStream(x.h.inst, &t.entry, t.tbl.Resolver())
	fr, done := x.outcome()
	var offer func([]component.Value)
	offer = func(rest []component.Value) {
		if len(rest) == 0 {
			sw.Close()
			done(nil)
			return
		}
		sw.Write(rest, func(res component.CopyResult, n uint32) {
			if res == component.CopyDropped {
				sw.Close()
				done(nil)
				return
			}
			offer(rest[n:])
		})
	}
	offer(vals)
	return []component.Value{[]component.Value{sr, fr}}, nil
}

func (x *fsHost) advise(_ context.Context, args []component.Value) ([]component.Value, error) {
	if _, err := x.desc(args[0]); err != nil {
		return nil, err
	}
	return okResult(nil), nil
}

// sync is sync or sync-data. A directory syncs for real: it is what makes a
// create or rename durable. A file syncs if it was opened for writing; one
// that was not succeeds with no effect, as types.wit says.
func (x *fsHost) sync(syncFile func(sys.File) sys.Errno) component.HostFunc {
	return func(_ context.Context, args []component.Value) ([]component.Value, error) {
		d, err := x.desc(args[0])
		if err != nil {
			return nil, err
		}
		flag := sys.O_RDONLY | sys.O_DIRECTORY
		if !d.isDir {
			if !d.writable() {
				return okResult(nil), nil
			}
			flag = sys.O_WRONLY
		}
		f, errno := d.fs.OpenFile(d.path, flag, 0)
		if errno != 0 {
			return errnoResult(errno), nil
		}
		defer f.Close()
		return errnoResult(syncFile(f)), nil
	}
}

func (x *fsHost) getFlags(_ context.Context, args []component.Value) ([]component.Value, error) {
	d, err := x.desc(args[0])
	if err != nil {
		return nil, err
	}
	return okResult(d.flags), nil
}

func (x *fsHost) getType(_ context.Context, args []component.Value) ([]component.Value, error) {
	d, err := x.desc(args[0])
	if err != nil {
		return nil, err
	}
	st, errno := d.fs.Stat(d.path)
	if errno != 0 {
		return errnoResult(errno), nil
	}
	return okResult(descType(st.Mode)), nil
}

func (x *fsHost) setSize(_ context.Context, args []component.Value) ([]component.Value, error) {
	d, err := x.desc(args[0])
	if err != nil {
		return nil, err
	}
	switch {
	case d.isDir:
		return []component.Value{errResult(codeIsDirectory)}, nil
	case !d.writable():
		return []component.Value{errResult(codeBadDescriptor)}, nil
	}
	f, errno := d.fs.OpenFile(d.path, sys.O_WRONLY, 0)
	if errno != 0 {
		return errnoResult(errno), nil
	}
	defer f.Close()
	size, _ := args[1].(uint64)
	return errnoResult(f.Truncate(int64(size))), nil
}

// timestamp is a new-timestamp in epoch nanoseconds, or UTIME_OMIT for
// no-change.
func (x *fsHost) timestamp(v component.Value) int64 {
	nt, _ := v.(component.VariantValue)
	switch nt.Disc {
	case 0:
		return sys.UTIME_OMIT
	case 1:
		return x.h.cfg.WallClock().UnixNano()
	}
	rec, _ := nt.Payload.([]component.Value)
	if len(rec) != 2 {
		return sys.UTIME_OMIT
	}
	sec, _ := rec[0].(int64)
	nsec, _ := rec[1].(uint32)
	return sec*1e9 + int64(nsec)
}

func (x *fsHost) setTimes(_ context.Context, args []component.Value) ([]component.Value, error) {
	d, err := x.desc(args[0])
	if err != nil {
		return nil, err
	}
	return errnoResult(d.fs.Utimens(d.path, x.timestamp(args[1]), x.timestamp(args[2]))), nil
}

func (x *fsHost) setTimesAt(_ context.Context, args []component.Value) ([]component.Value, error) {
	d, full, res, err := x.dir(args[0], args[2])
	if res != nil || err != nil {
		return []component.Value{res}, err
	}
	atim, mtim := x.timestamp(args[3]), x.timestamp(args[4])
	if follow(args[1]) {
		return errnoResult(d.fs.Utimens(full, atim, mtim)), nil
	}
	if l, ok := d.fs.(sysfs.LutimensFS); ok {
		return errnoResult(l.Lutimens(full, atim, mtim)), nil
	}
	f, errno := d.fs.OpenFile(full, sys.O_WRONLY|sys.O_NOFOLLOW, 0)
	if errno != 0 {
		return errnoResult(errno), nil
	}
	defer f.Close()
	return errnoResult(f.Utimens(atim, mtim)), nil
}

func follow(pathFlags component.Value) bool {
	f, _ := pathFlags.(uint32)
	return f&pathSymlinkFollow != 0
}

// atPath is an operation on a path under a directory descriptor.
func (x *fsHost) atPath(op func(fs sys.FS, path string) sys.Errno) component.HostFunc {
	return func(_ context.Context, args []component.Value) ([]component.Value, error) {
		d, full, res, err := x.dir(args[0], args[1])
		if res != nil || err != nil {
			return []component.Value{res}, err
		}
		return errnoResult(op(d.fs, full)), nil
	}
}

func (x *fsHost) stat(_ context.Context, args []component.Value) ([]component.Value, error) {
	d, err := x.desc(args[0])
	if err != nil {
		return nil, err
	}
	st, errno := d.fs.Stat(d.path)
	if errno != 0 {
		return errnoResult(errno), nil
	}
	return okResult(statRecord(st)), nil
}

func (x *fsHost) statPath(args []component.Value) (sys.Stat_t, component.Value, error) {
	d, full, res, err := x.dir(args[0], args[2])
	if res != nil || err != nil {
		return sys.Stat_t{}, res, err
	}
	stat := d.fs.Lstat
	if follow(args[1]) {
		stat = d.fs.Stat
	}
	st, errno := stat(full)
	if errno != 0 {
		return sys.Stat_t{}, errnoResult(errno)[0], nil
	}
	return st, nil, nil
}

func (x *fsHost) statAt(_ context.Context, args []component.Value) ([]component.Value, error) {
	st, res, err := x.statPath(args)
	if res != nil || err != nil {
		return []component.Value{res}, err
	}
	return okResult(statRecord(st)), nil
}

func (x *fsHost) metadataHash(_ context.Context, args []component.Value) ([]component.Value, error) {
	d, err := x.desc(args[0])
	if err != nil {
		return nil, err
	}
	st, errno := d.fs.Stat(d.path)
	if errno != 0 {
		return errnoResult(errno), nil
	}
	return okResult(hashOf(st)), nil
}

func (x *fsHost) metadataHashAt(_ context.Context, args []component.Value) ([]component.Value, error) {
	st, res, err := x.statPath(args)
	if res != nil || err != nil {
		return []component.Value{res}, err
	}
	return okResult(hashOf(st)), nil
}

// hashOf is a file's identity: equal for two descriptors exactly when they
// name the same file.
func hashOf(st sys.Stat_t) []component.Value {
	return []component.Value{uint64(st.Ino), st.Dev}
}

func (x *fsHost) isSameObject(_ context.Context, args []component.Value) ([]component.Value, error) {
	a, err := x.desc(args[0])
	if err != nil {
		return nil, err
	}
	b, err := x.desc(args[1])
	if err != nil {
		return nil, err
	}
	sa, errno := a.fs.Stat(a.path)
	if errno != 0 {
		return []component.Value{false}, nil
	}
	sb, errno := b.fs.Stat(b.path)
	if errno != 0 {
		return []component.Value{false}, nil
	}
	return []component.Value{a.mount == b.mount && sa.Dev == sb.Dev && sa.Ino == sb.Ino}, nil
}

// twoPaths resolves an operation's two paths, under two directory
// descriptors of one mount.
func (x *fsHost) twoPaths(from, fromPath, to, toPath component.Value) (sys.FS, string, string, component.Value, error) {
	a, oldFull, res, err := x.dir(from, fromPath)
	if res != nil || err != nil {
		return nil, "", "", res, err
	}
	b, newFull, res, err := x.dir(to, toPath)
	if res != nil || err != nil {
		return nil, "", "", res, err
	}
	if a.mount != b.mount {
		return nil, "", "", errResult(codeCrossDevice), nil
	}
	return a.fs, oldFull, newFull, nil, nil
}

func (x *fsHost) linkAt(_ context.Context, args []component.Value) ([]component.Value, error) {
	fs, oldFull, newFull, res, err := x.twoPaths(args[0], args[2], args[3], args[4])
	if res != nil || err != nil {
		return []component.Value{res}, err
	}
	return errnoResult(fs.Link(oldFull, newFull)), nil
}

func (x *fsHost) renameAt(_ context.Context, args []component.Value) ([]component.Value, error) {
	fs, oldFull, newFull, res, err := x.twoPaths(args[0], args[1], args[2], args[3])
	if res != nil || err != nil {
		return []component.Value{res}, err
	}
	return errnoResult(fs.Rename(oldFull, newFull)), nil
}

// symlinkAt makes a link whose target is old-path as written: it is
// resolved when the link is followed, under the same confinement as any
// other path.
func (x *fsHost) symlinkAt(_ context.Context, args []component.Value) ([]component.Value, error) {
	d, full, res, err := x.dir(args[0], args[2])
	if res != nil || err != nil {
		return []component.Value{res}, err
	}
	target, _ := args[1].(string)
	return errnoResult(d.fs.Symlink(target, full)), nil
}

func (x *fsHost) readlinkAt(_ context.Context, args []component.Value) ([]component.Value, error) {
	d, full, res, err := x.dir(args[0], args[1])
	if res != nil || err != nil {
		return []component.Value{res}, err
	}
	target, errno := d.fs.Readlink(full)
	if errno != 0 {
		return errnoResult(errno), nil
	}
	return okResult(target), nil
}

// openAt opens path under a directory descriptor. The open is real -- it
// applies create, exclusive and truncate, and reports what is missing or
// refused -- and closed again at once: a descriptor holds a path, not a file.
func (x *fsHost) openAt(_ context.Context, args []component.Value) ([]component.Value, error) {
	d, full, res, err := x.dir(args[0], args[2])
	if res != nil || err != nil {
		return []component.Value{res}, err
	}
	oflags, _ := args[3].(uint32)
	asked, _ := args[4].(uint32)
	flags := asked & (flagRead | flagWrite)
	var flag sys.Oflag
	switch flags {
	case flagRead | flagWrite:
		flag = sys.O_RDWR
	case flagWrite:
		flag = sys.O_WRONLY
	default:
		// No mode below read-only exists, so a descriptor opened asking
		// for neither can read.
		flag, flags = sys.O_RDONLY, flagRead
	}
	if oflags&openDirectory != 0 {
		if flags&flagWrite != 0 {
			return []component.Value{errResult(codeIsDirectory)}, nil
		}
		flag |= sys.O_DIRECTORY
	}
	if oflags&openCreate != 0 {
		flag |= sys.O_CREAT
	}
	if oflags&openExclusive != 0 {
		flag |= sys.O_EXCL
	}
	// Truncating asks to write: a descriptor that may not, does not.
	if oflags&openTruncate != 0 && flags&flagWrite != 0 {
		flag |= sys.O_TRUNC
	}
	if !follow(args[1]) {
		flag |= sys.O_NOFOLLOW
	}
	f, errno := d.fs.OpenFile(full, flag, 0o644)
	if errno != 0 {
		return errnoResult(errno), nil
	}
	isDir, errno := f.IsDir()
	f.Close()
	if errno != 0 {
		return errnoResult(errno), nil
	}
	if isDir && asked&flagMutateDirectory != 0 && d.flags&flagMutateDirectory != 0 {
		flags |= flagMutateDirectory
	}
	rep := x.descs.add(&descriptor{fs: d.fs, mount: d.mount, path: full, isDir: isDir, flags: flags})
	return okResult(x.h.inst.Resources().NewOwn(descriptorTag, rep)), nil
}
