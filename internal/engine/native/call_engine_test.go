package native

import (
	"reflect"
	"testing"
	"unsafe"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestCallEngine_init(t *testing.T) {
	// init() no longer eagerly allocates the wasm stack in the default
	// (StackGuardCheckEnabled == false) build -- that's now acquired from
	// the engine's stack pool by callWithStack itself, once per top-level
	// call (see stack_pool.go and callWithStack's doc comments) -- so a
	// bare callEngine{} (no parent chain to reach an *engine through) can
	// no longer be used to exercise that part. What init() still does
	// unconditionally is wire up execCtxPtr.
	c := &callEngine{}
	c.init()
	require.Equal(t, uintptr(unsafe.Pointer(&c.execCtx)), c.execCtxPtr)
}

func TestCallEngine_growStack(t *testing.T) {
	t.Run("stack overflow", func(t *testing.T) {
		c := &callEngine{stack: make([]byte, callStackCeiling+1)}
		_, _, err := c.growStack()
		require.Error(t, err)
	})

	t.Run("ok", func(t *testing.T) {
		s := make([]byte, 32)
		for i := range s {
			s[i] = byte(i)
		}
		c := &callEngine{
			stack:    s,
			eng:      &engine{}, // growStack now sources the new buffer from the pool
			stackTop: uintptr(unsafe.Pointer(&s[15])),
			execCtx: executionContext{
				// stackGrowRequiredSize is large enough here (rather than
				// the toy value this test used pre-H7-followup) so that
				// newLen comfortably exceeds
				// backend.StackBoundsCheckMarginBytes: growStack indexes
				// the new buffer at that offset when setting
				// stackBottomPtr (see production invariant that the real
				// stack buffer is always >= stackPoolBaseSize (10240) >>
				// MARGIN, so this indexing never goes out of range).
				stackGrowRequiredSize:    1000,
				stackPointerBeforeGoCall: (*uint64)(unsafe.Pointer(&s[10])),
				framePointerBeforeGoCall: uintptr(unsafe.Pointer(&s[14])),
			},
		}
		newSP, newFp, err := c.growStack()
		require.NoError(t, err)
		// growStack now acquires the new buffer from the shared stack pool
		// (stack_pool.go) rather than make()-ing it at exactly newLen, so it is
		// the smallest pool class >= newLen (here class 0 = stackPoolBaseSize) --
		// the extra headroom is harmless. Assert the invariant (>= newLen), not
		// an exact length.
		require.True(t, len(c.stack) >= 1000+32*2+16)

		require.True(t, c.stackTop%16 == 0)
		require.Equal(t, &c.stack[backend.StackBoundsCheckMarginBytes], c.execCtx.stackBottomPtr)

		var view []byte
		{
			//nolint:staticcheck
			sh := (*reflect.SliceHeader)(unsafe.Pointer(&view))
			sh.Data = newSP
			sh.Len = 5
			sh.Cap = 5
		}
		require.Equal(t, []byte{10, 11, 12, 13, 14}, view)
		require.True(t, newSP >= uintptr(unsafe.Pointer(c.execCtx.stackBottomPtr)))
		require.True(t, newSP <= c.stackTop)
		require.Equal(t, newFp-newSP, uintptr(4))
	})
}

func TestCallEngine_requiredInitialStackSize(t *testing.T) {
	c := &callEngine{}
	require.Equal(t, 10240, c.requiredInitialStackSize())
	c.sizeOfParamResultSlice = 10
	require.Equal(t, 10240, c.requiredInitialStackSize())
	c.sizeOfParamResultSlice = 1000
	require.Equal(t, 1000*16+32+16+backend.StackBoundsCheckMarginBytes+backend.StackCheckBiasBytes, c.requiredInitialStackSize())
}

// TestCallEngine_initialStackLeavesLeafMargin checks the stack a call from Go starts with: below the params, the
// results and the call frame there must be room for a leaf's frame, which skips its stack check on the margin a
// checked caller keeps. A pooled stack is rounded up to its class, which hides a shortfall everywhere but just
// below a class boundary, so every signature size across a few classes is tried.
func TestCallEngine_initialStackLeavesLeafMargin(t *testing.T) {
	e := &engine{}
	for n := 0; n <= 3000; n++ {
		c := &callEngine{sizeOfParamResultSlice: n}
		stack, boxed := e.acquireStack(c.requiredInitialStackSize())
		below := int(alignedStackTop(stack)-uintptr(unsafe.Pointer(&stack[0]))) - n*16 - 32
		require.True(t, below >= backend.StackBoundsCheckMarginBytes+backend.StackCheckBiasBytes,
			"%d params and results leave %d bytes below them", n, below)
		e.releaseStack(stack, boxed)
	}
}

// RetainedStackLenForTest reports the length of the wasm stack f is holding on to between calls, or
// 0 when it holds none because its last call handed the buffer back to the pool. Exported for the
// end-to-end tests in native_test, which is where a real, callable api.Function can be built; see
// callEngine.stackReleases for what the two cases mean.
func RetainedStackLenForTest(f api.Function) int {
	return len(f.(*callEngine).stack)
}

// StackReleasesBeforeKeepForTest is stackReleasesBeforeKeep, for the end-to-end tests in native_test.
const StackReleasesBeforeKeepForTest = stackReleasesBeforeKeep
