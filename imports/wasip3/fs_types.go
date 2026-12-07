package wasip3

import (
	"errors"
	iofs "io/fs"
	"sync"

	"github.com/samyfodil/wazy/component"
	"github.com/samyfodil/wazy/sys"
)

// descriptorTag is the tag wasi:filesystem's descriptors are minted under.
const descriptorTag uint32 = 6

// descriptor-flags, path-flags and open-flags bits.
const (
	flagRead            uint32 = 1 << 0
	flagWrite           uint32 = 1 << 1
	flagMutateDirectory uint32 = 1 << 5

	pathSymlinkFollow uint32 = 1 << 0

	openCreate    uint32 = 1 << 0
	openDirectory uint32 = 1 << 1
	openExclusive uint32 = 1 << 2
	openTruncate  uint32 = 1 << 3
)

// The descriptor-type cases.
const (
	typeBlockDevice uint32 = iota
	typeCharacterDevice
	typeDirectory
	typeFIFO
	typeSymbolicLink
	typeRegularFile
	typeSocket
	typeOther
)

// fsErrorCases are wasi:filesystem/types' error-code cases, in order.
var fsErrorCases = []string{
	"access", "already", "bad-descriptor", "busy", "deadlock", "quota", "exist",
	"file-too-large", "illegal-byte-sequence", "in-progress", "interrupted", "invalid",
	"io", "is-directory", "loop", "too-many-links", "message-size", "name-too-long",
	"no-device", "no-entry", "no-lock", "insufficient-memory", "insufficient-space",
	"not-directory", "not-empty", "not-recoverable", "unsupported", "no-tty",
	"no-such-device", "overflow", "not-permitted", "pipe", "read-only", "invalid-seek",
	"text-file-busy", "cross-device", "other",
}

// fsCode is the error-code case named name.
func fsCode(name string) component.VariantValue {
	for i, c := range fsErrorCases {
		if c == name {
			return variant(uint32(i), nil)
		}
	}
	panic("wasip3: no error-code " + name)
}

var (
	codeBadDescriptor = fsCode("bad-descriptor")
	codeIsDirectory   = fsCode("is-directory")
	codeNotDirectory  = fsCode("not-directory")
	codeCrossDevice   = fsCode("cross-device")
	codeIO            = fsCode("io")
)

// errnoCodes maps what a mount reports to the error-code a guest gets. An
// errno with no counterpart is io: the filesystem failed.
var errnoCodes = map[sys.Errno]component.VariantValue{
	sys.EACCES:       fsCode("access"),
	sys.EBADF:        codeBadDescriptor,
	sys.EEXIST:       fsCode("exist"),
	sys.EFAULT:       fsCode("invalid"),
	sys.EINVAL:       fsCode("invalid"),
	sys.EINTR:        fsCode("interrupted"),
	sys.EIO:          codeIO,
	sys.EISDIR:       codeIsDirectory,
	sys.ELOOP:        fsCode("loop"),
	sys.ENAMETOOLONG: fsCode("name-too-long"),
	sys.ENOENT:       fsCode("no-entry"),
	sys.ENOSYS:       fsCode("unsupported"),
	sys.ENOTDIR:      codeNotDirectory,
	sys.ENOTEMPTY:    fsCode("not-empty"),
	sys.ENOTSOCK:     fsCode("unsupported"),
	sys.ENOTSUP:      fsCode("unsupported"),
	sys.EPERM:        fsCode("not-permitted"),
	sys.EROFS:        fsCode("read-only"),
	sys.ERANGE:       fsCode("overflow"),
}

// errnoCode is the error-code for err, an Errno or an error wrapping one.
func errnoCode(err error) component.VariantValue {
	var errno sys.Errno
	if errors.As(err, &errno) {
		if c, ok := errnoCodes[errno]; ok {
			return c
		}
	}
	return codeIO
}

// fsTypes is wasi:filesystem's signatures, built once.
type fsTypes struct {
	tbl *component.TypeTable

	str, u64, boolean, u8Elem       component.TypeRef
	desc, borrow                    component.TypeRef
	pathFlags, openFlags, descFlags component.TypeRef
	newTimestamp, advice            component.TypeRef
	errorCode, descType, entry      component.TypeRef
	outcome, outcomeFuture, ok      component.TypeRef // result<_, error-code>
	bytes, entries                  component.TypeRef // stream<u8>, stream<directory-entry>
	readResult, entriesResult       component.TypeRef // tuple<stream, future>
	flagsResult, typeResult         component.TypeRef
	stat, statResult, openResult    component.TypeRef
	stringResult, hash, hashResult  component.TypeRef
	preopens                        component.TypeRef
}

var fsTypesOnce = sync.OnceValue(func() *fsTypes {
	t := component.NewTypeTable()
	f := &fsTypes{tbl: t, str: component.Prim("string"), u64: component.Prim("u64"), boolean: component.Prim("bool"), u8Elem: component.Prim("u8")}
	f.desc, f.borrow = t.Own(descriptorTag), t.Borrow(descriptorTag)
	f.descFlags = t.Flags("read", "write", "file-integrity-sync", "data-integrity-sync", "requested-write-sync", "mutate-directory")
	f.pathFlags = t.Flags("symlink-follow")
	f.openFlags = t.Flags("create", "directory", "exclusive", "truncate")
	instant := t.Record("seconds", component.Prim("s64"), "nanoseconds", component.Prim("u32"))
	optInstant := t.Option(instant)
	f.newTimestamp = t.Variant(
		component.VariantCaseSpec{Name: "no-change"},
		component.VariantCaseSpec{Name: "now"},
		component.VariantCaseSpec{Name: "timestamp", Type: instant},
	)
	f.advice = t.Enum("normal", "sequential", "random", "will-need", "dont-need", "no-reuse")
	optStr := t.Option(f.str)
	var cases []component.VariantCaseSpec
	for _, c := range fsErrorCases {
		cs := component.VariantCaseSpec{Name: c}
		if c == "other" {
			cs.Type = optStr
		}
		cases = append(cases, cs)
	}
	f.errorCode = t.Variant(cases...)
	f.descType = t.Variant(
		component.VariantCaseSpec{Name: "block-device"},
		component.VariantCaseSpec{Name: "character-device"},
		component.VariantCaseSpec{Name: "directory"},
		component.VariantCaseSpec{Name: "fifo"},
		component.VariantCaseSpec{Name: "symbolic-link"},
		component.VariantCaseSpec{Name: "regular-file"},
		component.VariantCaseSpec{Name: "socket"},
		component.VariantCaseSpec{Name: "other", Type: optStr},
	)
	f.entry = t.Record("type", f.descType, "name", f.str)
	f.outcome = t.Result(component.TypeRef{}, f.errorCode)
	f.outcomeFuture = t.Future(f.outcome)
	f.ok = f.outcome
	f.bytes = t.Stream(component.Prim("u8"))
	f.entries = t.Stream(f.entry)
	f.readResult = t.Tuple(f.bytes, f.outcomeFuture)
	f.entriesResult = t.Tuple(f.entries, f.outcomeFuture)
	f.flagsResult = t.Result(f.descFlags, f.errorCode)
	f.typeResult = t.Result(f.descType, f.errorCode)
	f.stat = t.Record("type", f.descType, "link-count", f.u64, "size", f.u64,
		"data-access-timestamp", optInstant, "data-modification-timestamp", optInstant, "status-change-timestamp", optInstant)
	f.statResult = t.Result(f.stat, f.errorCode)
	f.openResult = t.Result(f.desc, f.errorCode)
	f.stringResult = t.Result(f.str, f.errorCode)
	f.hash = t.Record("lower", f.u64, "upper", f.u64)
	f.hashResult = t.Result(f.hash, f.errorCode)
	f.preopens = t.List(t.Tuple(f.desc, f.str))
	return f
})

// descType is the descriptor-type of mode.
func descType(mode iofs.FileMode) component.VariantValue {
	switch {
	case mode.IsDir():
		return variant(typeDirectory, nil)
	case mode&iofs.ModeSymlink != 0:
		return variant(typeSymbolicLink, nil)
	case mode&iofs.ModeNamedPipe != 0:
		return variant(typeFIFO, nil)
	case mode&iofs.ModeSocket != 0:
		return variant(typeSocket, nil)
	case mode&iofs.ModeCharDevice != 0:
		return variant(typeCharacterDevice, nil)
	case mode&iofs.ModeDevice != 0:
		return variant(typeBlockDevice, nil)
	case mode&iofs.ModeIrregular != 0:
		return variant(typeOther, nil)
	}
	return variant(typeRegularFile, nil)
}

// instantOf is an option<instant> of epoch nanoseconds: none for a time the
// mount does not keep.
func instantOf(nanos int64) component.Value {
	if nanos <= 0 {
		return nil
	}
	return []component.Value{nanos / 1e9, uint32(nanos % 1e9)}
}

func statRecord(st sys.Stat_t) []component.Value {
	return []component.Value{descType(st.Mode), st.Nlink, uint64(st.Size), instantOf(st.Atim), instantOf(st.Mtim), instantOf(st.Ctim)}
}
