package sysfs

import (
	"io/fs"
	"path"

	"github.com/samyfodil/wazy/sys"
)

type ReadFS struct {
	sys.FS
}

// OpenFile implements the same method as documented on sys.FS. It refuses,
// as open(2) on a read-only file system does, any open that would write: a
// write mode, O_TRUNC, or O_CREAT of a file that does not exist.
func (r *ReadFS) OpenFile(name string, flag sys.Oflag, perm fs.FileMode) (sys.File, sys.Errno) {
	switch flag & (sys.O_RDONLY | sys.O_WRONLY | sys.O_RDWR) {
	case sys.O_WRONLY, sys.O_RDWR:
		if flag&sys.O_DIRECTORY != 0 {
			return nil, sys.EISDIR
		}
		return nil, sys.EROFS
	}
	if flag&sys.O_TRUNC != 0 {
		return nil, sys.EROFS
	}
	creat, excl := flag&sys.O_CREAT != 0, flag&sys.O_EXCL != 0
	f, errno := r.FS.OpenFile(name, flag&^(sys.O_CREAT|sys.O_EXCL), perm)
	switch {
	case errno == sys.ENOENT && creat:
		if _, errno := r.FS.Stat(path.Dir(name)); errno != 0 {
			return nil, errno
		}
		return nil, sys.EROFS
	case errno != 0:
		return nil, errno
	case creat && excl:
		f.Close()
		return nil, sys.EEXIST
	}
	return &readFile{f}, 0
}

// Mkdir implements the same method as documented on sys.FS
func (r *ReadFS) Mkdir(path string, perm fs.FileMode) sys.Errno {
	return sys.EROFS
}

// Chmod implements the same method as documented on sys.FS
func (r *ReadFS) Chmod(path string, perm fs.FileMode) sys.Errno {
	return sys.EROFS
}

// Rename implements the same method as documented on sys.FS
func (r *ReadFS) Rename(from, to string) sys.Errno {
	return sys.EROFS
}

// Rmdir implements the same method as documented on sys.FS
func (r *ReadFS) Rmdir(path string) sys.Errno {
	return sys.EROFS
}

// Link implements the same method as documented on sys.FS
func (r *ReadFS) Link(_, _ string) sys.Errno {
	return sys.EROFS
}

// Symlink implements the same method as documented on sys.FS
func (r *ReadFS) Symlink(_, _ string) sys.Errno {
	return sys.EROFS
}

// Unlink implements the same method as documented on sys.FS
func (r *ReadFS) Unlink(path string) sys.Errno {
	return sys.EROFS
}

// Utimens implements the same method as documented on sys.FS
func (r *ReadFS) Utimens(path string, atim, mtim int64) sys.Errno {
	return sys.EROFS
}

// compile-time check to ensure readFile implements api.File.
var _ sys.File = (*readFile)(nil)

// DirFS implements DirHandle, read-only like the directory itself.
func (r *readFile) DirFS() (sys.FS, sys.Errno) {
	h, ok := r.File.(DirHandle)
	if !ok {
		return nil, sys.ENOSYS
	}
	fs, errno := h.DirFS()
	if errno != 0 {
		return nil, errno
	}
	return &ReadFS{FS: fs}, 0
}

type readFile struct {
	sys.File
}

// Write implements the same method as documented on sys.File.
func (r *readFile) Write([]byte) (int, sys.Errno) {
	return 0, r.writeErr()
}

// Pwrite implements the same method as documented on sys.File.
func (r *readFile) Pwrite([]byte, int64) (n int, errno sys.Errno) {
	return 0, r.writeErr()
}

// Truncate implements the same method as documented on sys.File.
func (r *readFile) Truncate(int64) sys.Errno {
	return r.writeErr()
}

// Sync implements the same method as documented on sys.File.
func (r *readFile) Sync() sys.Errno {
	return sys.EBADF
}

// Datasync implements the same method as documented on sys.File.
func (r *readFile) Datasync() sys.Errno {
	return sys.EBADF
}

// Utimens implements the same method as documented on sys.File.
func (r *readFile) Utimens(int64, int64) sys.Errno {
	return sys.EBADF
}

func (r *readFile) writeErr() sys.Errno {
	if isDir, errno := r.IsDir(); errno != 0 {
		return errno
	} else if isDir {
		return sys.EISDIR
	}
	return sys.EBADF
}
