package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/testing/upstream"
)

// The guest runs a shell loop and a sort long enough for its emulator to compile blocks of them, and
// checks nothing on the way: the test checks what they print.
const script = `uname -sm
i=0; s=0; while [ $i -lt 20000 ]; do i=$((i+1)); s=$((s+i*i%7)); done; echo sum=$s
seq 100000 | sort -r | md5sum
poweroff
`

func TestBoot(t *testing.T) {
	kernel := upstream.ReadFile(t, os.DirFS("testdata"), "unkernel.wasm", "build.unkernel")
	for _, jit := range []bool{true, false} {
		t.Run(fmt.Sprintf("jit=%v", jit), func(t *testing.T) {
			var stdout, log bytes.Buffer
			k, err := boot(context.Background(), config{
				kernel:    kernel,
				memoryMiB: 512,
				jit:       jit,
				stdin:     strings.NewReader(script),
				stdout:    &stdout,
				log:       &log,
			})
			require.NoError(t, err)
			code := k.wait()
			k.close(context.Background())

			require.Equal(t, 0, code, log.String())
			require.Equal(t, "", log.String())
			out := stdout.String()
			require.Contains(t, out, "Linux aarch64")
			require.Contains(t, out, "sum=39999")
			require.Contains(t, out, "16e9bddca1cd9b49e68a3dbfc627d734") // md5sum of seq 100000 | sort -r
			if jit {
				require.True(t, k.jit.compiled > 0)
				require.Zero(t, k.jit.failed)
			}
		})
	}
}

func TestBootTakesTheKernelsMemory(t *testing.T) {
	kernel := upstream.ReadFile(t, os.DirFS("testdata"), "unkernel.wasm", "build.unkernel")
	_, err := boot(context.Background(), config{kernel: kernel, memoryMiB: 8, stdin: strings.NewReader("")})
	require.Error(t, err)
	require.Contains(t, err.Error(), "MiB of memory, not 8")
}
