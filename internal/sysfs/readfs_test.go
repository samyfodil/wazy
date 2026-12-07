package sysfs

import (
	"io/fs"
	"os"
	"runtime"
	"testing"

	"github.com/samyfodil/wazy/internal/fstest"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/sys"
)

func TestNewReadFS(t *testing.T) {
	tmpDir := t.TempDir()

	// Wraps a sys.FS because it allows access to Write
	adapted := &AdaptFS{FS: os.DirFS(tmpDir)}
	require.NotEqual(t, adapted, &ReadFS{FS: adapted})

	// Wraps a writeable file system
	writeable := DirFS(tmpDir)
	readFS := &ReadFS{FS: writeable}
	require.NotEqual(t, writeable, readFS)
}

func TestReadFS_Lstat(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, fstest.WriteTestFiles(tmpDir))

	writeable := DirFS(tmpDir)
	for _, path := range []string{"animals.txt", "sub", "sub-link"} {
		require.EqualErrno(t, 0, writeable.Symlink(path, path+"-link"))
	}

	testFS := &ReadFS{FS: writeable}

	testLstat(t, testFS)
}

func TestReadFS_MkDir(t *testing.T) {
	writeable := DirFS(t.TempDir())
	testFS := &ReadFS{FS: writeable}

	err := testFS.Mkdir("mkdir", fs.ModeDir)
	require.EqualErrno(t, sys.EROFS, err)
}

func TestReadFS_Chmod(t *testing.T) {
	writeable := DirFS(t.TempDir())
	testFS := &ReadFS{FS: writeable}

	err := testFS.Chmod("chmod", fs.ModeDir)
	require.EqualErrno(t, sys.EROFS, err)
}

func TestReadFS_Rename(t *testing.T) {
	tmpDir := t.TempDir()
	writeable := DirFS(tmpDir)
	testFS := &ReadFS{FS: writeable}

	file1 := "file1"
	file1Path := joinPath(tmpDir, file1)
	file1Contents := []byte{1}
	err := os.WriteFile(file1Path, file1Contents, 0o600)
	require.NoError(t, err)

	file2 := "file2"
	file2Path := joinPath(tmpDir, file2)
	file2Contents := []byte{2}
	err = os.WriteFile(file2Path, file2Contents, 0o600)
	require.NoError(t, err)

	err = testFS.Rename(file1, file2)
	require.EqualErrno(t, sys.EROFS, err)
}

func TestReadFS_Rmdir(t *testing.T) {
	tmpDir := t.TempDir()
	writeable := DirFS(tmpDir)
	testFS := &ReadFS{FS: writeable}

	path := "rmdir"
	realPath := joinPath(tmpDir, path)
	require.NoError(t, os.Mkdir(realPath, 0o700))

	err := testFS.Rmdir(path)
	require.EqualErrno(t, sys.EROFS, err)
}

func TestReadFS_Unlink(t *testing.T) {
	tmpDir := t.TempDir()
	writeable := DirFS(tmpDir)
	testFS := &ReadFS{FS: writeable}

	path := "unlink"
	realPath := joinPath(tmpDir, path)
	require.NoError(t, os.WriteFile(realPath, []byte{}, 0o600))

	err := testFS.Unlink(path)
	require.EqualErrno(t, sys.EROFS, err)
}

func TestReadFS_UtimesNano(t *testing.T) {
	tmpDir := t.TempDir()
	writeable := DirFS(tmpDir)
	testFS := &ReadFS{FS: writeable}

	path := "utimes"
	realPath := joinPath(tmpDir, path)
	require.NoError(t, os.WriteFile(realPath, []byte{}, 0o600))

	err := testFS.Utimens(path, sys.UTIME_OMIT, sys.UTIME_OMIT)
	require.EqualErrno(t, sys.EROFS, err)
}

func TestReadFS_Open_Read(t *testing.T) {
	type test struct {
		name          string
		fs            func(tmpDir string) sys.FS
		expectFileIno bool
		expectDirIno  bool
	}

	tests := []test{
		{
			name: "DirFS",
			fs: func(tmpDir string) sys.FS {
				return DirFS(tmpDir)
			},
			expectFileIno: true,
			expectDirIno:  true,
		},
		{
			name: "fstest.MapFS",
			fs: func(tmpDir string) sys.FS {
				return &AdaptFS{FS: fstest.FS}
			},
			expectFileIno: false,
			expectDirIno:  false,
		},
		{
			name: "os.DirFS",
			fs: func(tmpDir string) sys.FS {
				return &AdaptFS{FS: os.DirFS(tmpDir)}
			},
			expectFileIno: true,
			expectDirIno:  runtime.GOOS != "windows",
		},
		{
			name: "mask(os.DirFS)",
			fs: func(tmpDir string) sys.FS {
				return &AdaptFS{FS: &MaskOsFS{Fs: os.DirFS(tmpDir)}}
			},
			expectFileIno: true,
			expectDirIno:  runtime.GOOS != "windows",
		},
		{
			name: "mask(os.DirFS) ZeroIno",
			fs: func(tmpDir string) sys.FS {
				return &AdaptFS{FS: &MaskOsFS{Fs: os.DirFS(tmpDir), ZeroIno: true}}
			},
			expectFileIno: false,
			expectDirIno:  false,
		},
	}

	for _, tc := range tests {
		tc := tc

		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Ensure tests don't conflict on the same directory
			tmpDir := t.TempDir()
			require.NoError(t, fstest.WriteTestFiles(tmpDir))

			testOpen_Read(t, &ReadFS{FS: tc.fs(tmpDir)}, tc.expectFileIno, tc.expectDirIno)
		})
	}
}

func TestReadFS_Stat(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, fstest.WriteTestFiles(tmpDir))

	writeable := DirFS(tmpDir)
	testFS := &ReadFS{FS: writeable}
	testStat(t, testFS)
}

func TestReadFS_Readlink(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, fstest.WriteTestFiles(tmpDir))

	writeable := DirFS(tmpDir)
	testFS := &ReadFS{FS: writeable}
	testReadlink(t, testFS, writeable)
}

// A read-only mount changes nothing on disk, whatever the open asks for: a
// read-mode open with O_CREAT or O_TRUNC is still a write.
func TestReadFS_OpenFileWrites(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.WriteFile(joinPath(tmpDir, "f"), []byte("data"), 0o600))
	testFS := &ReadFS{FS: DirFS(tmpDir)}

	for _, tc := range []struct {
		name  string
		path  string
		flag  sys.Oflag
		errno sys.Errno
	}{
		{"write", "f", sys.O_WRONLY, sys.EROFS},
		{"read-write", "f", sys.O_RDWR, sys.EROFS},
		{"append, read-only", "f", sys.O_RDONLY | sys.O_APPEND, 0},
		{"truncate", "f", sys.O_RDONLY | sys.O_TRUNC, sys.EROFS},
		{"create", "new", sys.O_RDONLY | sys.O_CREAT, sys.EROFS},
		{"create exclusive", "new", sys.O_RDONLY | sys.O_CREAT | sys.O_EXCL, sys.EROFS},
		{"create, exists", "f", sys.O_RDONLY | sys.O_CREAT, 0},
		{"create exclusive, exists", "f", sys.O_RDONLY | sys.O_CREAT | sys.O_EXCL, sys.EEXIST},
		{"create, no parent", "nodir/new", sys.O_RDONLY | sys.O_CREAT, sys.ENOENT},
		{"directory for write", ".", sys.O_WRONLY | sys.O_DIRECTORY, sys.EISDIR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, errno := testFS.OpenFile(tc.path, tc.flag, 0o600)
			require.EqualErrno(t, tc.errno, errno)
			if errno == 0 {
				require.EqualErrno(t, 0, f.Close())
			}
		})
	}
	b, err := os.ReadFile(joinPath(tmpDir, "f"))
	require.NoError(t, err)
	require.Equal(t, "data", string(b))
	_, err = os.Stat(joinPath(tmpDir, "new"))
	require.True(t, os.IsNotExist(err))
}
