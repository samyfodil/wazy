package native_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/leb128"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// TestComparesWithWideConstants has a function compare its argument for equality with one constant after
// another, as a jump through a register in translated code compares the target with the ones it knows:
// constants near one another, which then share a base, and ones far apart or narrow, which do not. The
// function tells which it met first, for arguments at each constant and around it.
func TestComparesWithWideConstants(t *testing.T) {
	const k = 0xffff_8bc2_cfa0
	ks := []uint64{
		k, k + 0x6c, k - 0x10, k + 0xffff, k - 0xfff,
		k + 1<<16, k + 1<<16 + 4, k - 1<<12, k - 1<<12 - 8,
		1 << 32, 1<<32 + 1, 1<<32 - 1, 0x7fff_ffff, 0xffff_ffff_7fff_ffff, 0xffff_ffff_8000_0000,
		k + 1<<32, k + 1<<32 + 0xfff,
	}
	// f(x) is i+1 for the first i where x is ks[i], and 0 where it is none; g(x) is the same found by
	// inequalities, each in the else of the one before.
	var f, g []byte
	for i, c := range ks {
		f = append(f, wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Const)
		f = append(f, leb128.EncodeInt64(int64(c))...)
		f = append(f, wasm.OpcodeI64Eq, wasm.OpcodeIf, 0x40, wasm.OpcodeI32Const, byte(i+1), wasm.OpcodeReturn, wasm.OpcodeEnd)
		g = append(g, wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Const)
		g = append(g, leb128.EncodeInt64(int64(c))...)
		g = append(g, wasm.OpcodeI64Ne, wasm.OpcodeIf, 0x7f)
	}
	f = append(f, wasm.OpcodeI32Const, 0, wasm.OpcodeEnd)
	g = append(g, wasm.OpcodeI32Const, 0)
	for i := len(ks); i > 0; i-- {
		g = append(g, wasm.OpcodeElse, wasm.OpcodeI32Const, byte(i), wasm.OpcodeEnd)
	}
	g = append(g, wasm.OpcodeEnd)
	// h(x, y) compares x with the first two constants only where y is not zero, and then with the next
	// two: those come after comparisons that may not have run.
	var h []byte
	eq := func(i int) {
		h = append(h, wasm.OpcodeLocalGet, 0, wasm.OpcodeI64Const)
		h = append(h, leb128.EncodeInt64(int64(ks[i]))...)
		h = append(h, wasm.OpcodeI64Eq, wasm.OpcodeIf, 0x40, wasm.OpcodeI32Const, byte(i+1), wasm.OpcodeReturn, wasm.OpcodeEnd)
	}
	h = append(h, wasm.OpcodeLocalGet, 1, wasm.OpcodeIf, 0x40)
	eq(0)
	eq(1)
	h = append(h, wasm.OpcodeEnd)
	eq(2)
	eq(3)
	h = append(h, wasm.OpcodeI32Const, 0, wasm.OpcodeEnd)
	i64 := wasm.ValueTypeI64
	mod := binaryencoding.EncodeModule(&wasm.Module{
		TypeSection: []wasm.FunctionType{
			{Params: []wasm.ValueType{i64}, Results: []wasm.ValueType{wasm.ValueTypeI32}},
			{Params: []wasm.ValueType{i64, wasm.ValueTypeI32}, Results: []wasm.ValueType{wasm.ValueTypeI32}},
		},
		FunctionSection: []wasm.Index{0, 0, 1},
		CodeSection:     []wasm.Code{{Body: f}, {Body: g}, {Body: h}},
		ExportSection: []wasm.Export{
			{Name: "f", Type: wasm.ExternTypeFunc, Index: 0},
			{Name: "g", Type: wasm.ExternTypeFunc, Index: 1},
			{Name: "h", Type: wasm.ExternTypeFunc, Index: 2},
		},
	})
	want := func(x uint64) uint64 {
		for i, c := range ks {
			if x == c {
				return uint64(i + 1)
			}
		}
		return 0
	}
	for _, tiering := range []bool{false, true} {
		t.Run(fmt.Sprintf("tiering=%v", tiering), func(t *testing.T) {
			ctx := context.Background()
			r := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler().WithTiering(tiering))
			defer r.Close(ctx)
			m, err := r.Instantiate(ctx, mod)
			require.NoError(t, err)
			met := map[uint64]bool{}
			for _, c := range append(ks, 0, 1<<63, ^uint64(0)) {
				for _, d := range []uint64{0, 1, 0x10, 0x6c, 1 << 12, 1 << 16, 1 << 31, 1 << 32, 1 << 48} {
					for _, x := range []uint64{c + d, c - d} {
						for _, name := range []string{"f", "g"} {
							res, err := m.ExportedFunction(name).Call(ctx, x)
							require.NoError(t, err)
							require.Equal(t, want(x), res[0], "%s(%#x)", name, x)
						}
						met[want(x)] = true
					}
				}
			}
			require.Equal(t, len(ks)+1, len(met))

			for _, y := range []uint64{0, 1} {
				for i, c := range ks[:4] {
					for _, x := range []uint64{c, c + 1, c - 1} {
						res, err := m.ExportedFunction("h").Call(ctx, x, y)
						require.NoError(t, err)
						exp := want(x)
						if exp > 4 || y == 0 && exp <= 2 {
							exp = 0
						}
						require.Equal(t, exp, res[0], "h(%#x, %d), constant %d", x, y, i)
					}
				}
			}
		})
	}
}
