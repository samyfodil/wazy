// Package wasifs is what every WASI version's filesystem host shares: how a
// path a guest names resolves under a directory descriptor, and what a
// directory lists.
package wasifs

import (
	iofs "io/fs"
	"path"
	"strings"

	"github.com/samyfodil/wazy/sys"
)

// JoinPath joins a directory descriptor's mount-relative path (dir,
// "." for the mount root) with a guest-supplied relative path component
// (rel), the same way [method]descriptor.open-at resolves its `path`
// argument against `self`. The result is mount-relative too, ready to hand
// to a sys.FS method. Per wasi:filesystem/types' doc (see types.wit), a
// `rel` that itself starts with "/" is invalid -- it must be relative to
// dir, not another absolute path -- so that case returns ok=false rather
// than silently concatenating into a bogus path. rel of "." or "" names dir
// itself (discovered via std::fs::read_dir("/"), whose first host call is
// open-at(root, path=".", open-flags=directory) -- std re-opens the
// preopened directory it already holds by its own POSIX "." convention
// rather than special-casing "no rename needed").
//
// # Escaping
//
// rel may not escape the descriptor it is resolved against: it is cleaned
// first (so "a/../b", which ends up going nowhere, is fine here; see
// Resolve for the lookup that still requires "a") and then checked
// with io/fs.ValidPath, which rejects a rooted path and anything left
// starting with "..". This is the same two-line rule
// wasi_snapshot_preview1's atPath applies (imports/wasi_snapshot_preview1/
// fs.go), for the same reason: a descriptor is a capability, and a guest
// holding one for a subdirectory must not be able to walk up out of it --
// not to the preopen root, and certainly not off the mount and into the
// host filesystem. The WASI testsuite's interesting_paths cases are what
// pinned that behavior for preview1; the check here is deliberately
// identical so the two runtimes cannot disagree about what a guest may
// reach.
//
// This is unconditional: there is no mount option, config field, or build
// tag that turns it off, and adding one was considered and rejected. The
// component model never asks for it -- wasi:filesystem has no method or
// flag that means "leave this directory", and a descriptor obtained from
// preopens.get-directories is the only way a guest can name anything at
// all, so escape is not a capability being withheld, it is one that was
// never granted. Every guest this package runs (the conformance fixtures,
// all real rustc wasm32-wasip2 binaries) works without it. If a future
// guest genuinely needs to reach a second directory, the answer is a
// second mount, not a hole in this one.
//
// A trailing slash survives the clean (preview1 restores it the same way):
// it is what makes opening "file/" -- a regular file named as a directory --
// fail with ENOTDIR at the mount, rather than silently succeeding.
func JoinPath(dir, rel string) (joined string, ok bool) {
	if rel == "." || rel == "" {
		return dir, true
	}
	hasTrailingSlash := strings.HasSuffix(rel, "/")
	rel = path.Clean(rel)
	if !iofs.ValidPath(rel) {
		return "", false
	}
	joined = path.Join(dir, rel)
	if hasTrailingSlash {
		joined += "/" // path.Join cleans it off again, so restore it last
	}
	return joined, true
}

// Resolve resolves rel against the directory dir of fsys like JoinPath,
// failing EPERM where that does, and also where looking rel up one component
// at a time would: at a ".." after a component that is missing or not a
// directory, as in "a/.." with "a" a file. The clean erases that step. This
// is the same check wasi_snapshot_preview1's atPath makes.
func Resolve(fsys sys.FS, dir, rel string) (string, sys.Errno) {
	full, ok := JoinPath(dir, rel)
	if !ok {
		return "", sys.EPERM
	}
	if !strings.Contains(rel, "..") {
		return full, 0
	}
	var parts []string
	verified := 0 // leading parts known to be directories
	for _, c := range strings.Split(rel, "/") {
		switch c {
		case "", ".":
		case "..":
			if len(parts) > verified {
				st, errno := fsys.Stat(path.Join(dir, strings.Join(parts, "/")))
				if errno != 0 {
					return "", errno
				}
				if !st.Mode.IsDir() {
					return "", sys.ENOTDIR
				}
			}
			parts = parts[:len(parts)-1]
			verified = len(parts)
		default:
			parts = append(parts, c)
		}
	}
	return full, 0
}

// ReadDir is dir's entries, without "." and "..": wasi:filesystem's
// directory listings omit them, and a guest that saw them would recurse
// forever. Order is whatever the mount returns, as with readdir(3).
func ReadDir(fsys sys.FS, dir string) ([]sys.Dirent, sys.Errno) {
	f, errno := fsys.OpenFile(dir, sys.O_RDONLY|sys.O_DIRECTORY, 0)
	if errno != 0 {
		return nil, errno
	}
	defer f.Close()
	dirents, errno := f.Readdir(-1)
	if errno != 0 {
		return nil, errno
	}
	out := dirents[:0]
	for _, d := range dirents {
		if d.Name != "." && d.Name != ".." {
			out = append(out, d)
		}
	}
	return out, 0
}
