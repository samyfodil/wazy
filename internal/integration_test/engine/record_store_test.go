package adhoc

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/leb128"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/binaryencoding"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// recordStoreModule has f(x), which stores 1, 2, ... to the fields of a record at x, at offsets fields,
// addressing each with an i32.add of x, as clang does. Its memory is one page, with a maximum of one page
// or none.
func recordStoreModule(withMax bool, fields []byte) []byte {
	var body []byte
	for i, field := range fields {
		body = append(body, wasm.OpcodeLocalGet, 0)
		if field != 0 {
			body = append(body, wasm.OpcodeI32Const, field, wasm.OpcodeI32Add)
		}
		body = append(body, wasm.OpcodeI32Const, byte(i+1), wasm.OpcodeI32Store, 2, 0)
	}
	body = append(body, wasm.OpcodeEnd)
	mem := wasm.Memory{Min: 1, Cap: 1, Max: 1, IsMaxEncoded: true}
	if !withMax {
		mem = wasm.Memory{Min: 1, Cap: 1, Max: uint64(wasm.MemoryLimitPages)}
	}
	return binaryencoding.EncodeModule(&wasm.Module{
		TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeI32}}},
		FunctionSection: []wasm.Index{0},
		CodeSection:     []wasm.Code{{Body: body}},
		MemorySection:   []wasm.Memory{mem},
		ExportSection: []wasm.Export{
			{Name: "f", Type: wasm.ExternTypeFunc, Index: 0},
			{Name: "memory", Type: wasm.ExternTypeMemory, Index: 0},
		},
	})
}

// TestRecordStores checks that the stores to a record's fields, whose bounds checks the compiler may
// merge into one, leave memory as wasm does: every field stored when the record is in bounds, and the
// fields before the first out of bounds one stored when it is not, before the trap.
func TestRecordStores(t *testing.T) {
	ctx := context.Background()
	configs := map[string]wazy.RuntimeConfig{"interpreter": wazy.NewRuntimeConfigInterpreter()}
	if platform.CompilerSupported() {
		configs["compiler"] = wazy.NewRuntimeConfigCompiler().WithTiering(false)
	}
	for name, cfg := range configs {
		for _, withMax := range []bool{true, false} {
			for _, fields := range [][]byte{{0, 4, 8}, {8, 20}} {
				for _, x := range []uint32{100, 65536 - 24, 65536 - 20, 65536 - 12, 65536 - 8, 65536 - 4, 65536} {
					r := wazy.NewRuntimeWithConfig(ctx, cfg)
					m, err := r.Instantiate(ctx, recordStoreModule(withMax, fields))
					require.NoError(t, err)
					_, err = m.ExportedFunction("f").Call(ctx, uint64(x))
					mem, ok := m.Memory().Read(0, 65536)
					require.True(t, ok)
					trap := false
					for i, field := range fields {
						at := uint64(x) + uint64(field)
						if trap || at+4 > 65536 {
							trap = true
							if at+4 <= 65536 {
								require.Equal(t, uint32(0), binary.LittleEndian.Uint32(mem[at:]), "%s max=%v fields=%v x=%d field %d", name, withMax, fields, x, i)
							}
							continue
						}
						require.Equal(t, uint32(i+1), binary.LittleEndian.Uint32(mem[at:]), "%s max=%v fields=%v x=%d field %d", name, withMax, fields, x, i)
					}
					if trap {
						require.Error(t, err, name)
						require.Contains(t, err.Error(), "out of bounds memory access")
					} else {
						require.NoError(t, err, name)
					}
					require.NoError(t, r.Close(ctx))
				}
			}
		}
	}
}

// wrapAccess loads or stores 4 bytes, or 8 when wide, at x + k (x itself when k is 0) and offset.
type wrapAccess struct {
	k, offset   uint32
	store, wide bool
}

// recordWrapModule has f(x), which makes accesses in order and returns a hash of what it loaded. Its
// memory is one page, with a maximum of maxPages, or none when maxPages is 0.
func recordWrapModule(maxPages uint64, accesses []wrapAccess) []byte {
	var body []byte
	for i, a := range accesses {
		if !a.store {
			body = append(body, wasm.OpcodeLocalGet, 1, wasm.OpcodeI32Const, 5, wasm.OpcodeI32Rotl)
		}
		body = append(body, wasm.OpcodeLocalGet, 0)
		if a.k != 0 {
			body = append(append(body, wasm.OpcodeI32Const), leb128.EncodeInt32(int32(a.k))...)
			body = append(body, wasm.OpcodeI32Add)
		}
		switch {
		case a.store && a.wide:
			body = append(body, wasm.OpcodeLocalGet, 0, wasm.OpcodeI64ExtendI32U, wasm.OpcodeI64Const)
			body = append(body, leb128.EncodeInt64(int64(i+1)*0x0101010101010101)...)
			body = append(body, wasm.OpcodeI64Xor, wasm.OpcodeI64Store, 3)
		case a.store:
			body = append(body, wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Const)
			body = append(body, leb128.EncodeInt32(int32(i+1)*0x01010101)...)
			body = append(body, wasm.OpcodeI32Xor, wasm.OpcodeI32Store, 2)
		case a.wide:
			body = append(body, wasm.OpcodeI64Load, 3)
		default:
			body = append(body, wasm.OpcodeI32Load, 2)
		}
		body = append(body, leb128.EncodeUint32(a.offset)...)
		if a.wide && !a.store {
			body = append(body, wasm.OpcodeI32WrapI64)
		}
		if !a.store {
			body = append(body, wasm.OpcodeI32Xor, wasm.OpcodeLocalSet, 1)
		}
	}
	body = append(body, wasm.OpcodeLocalGet, 1, wasm.OpcodeEnd)
	mem := wasm.Memory{Min: 1, Cap: 1, Max: maxPages, IsMaxEncoded: true}
	if maxPages == 0 {
		mem = wasm.Memory{Min: 1, Cap: 1, Max: uint64(wasm.MemoryLimitPages)}
	}
	return binaryencoding.EncodeModule(&wasm.Module{
		TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeI32}, Results: []wasm.ValueType{wasm.ValueTypeI32}}},
		FunctionSection: []wasm.Index{0},
		CodeSection:     []wasm.Code{{LocalTypes: []wasm.ValueType{wasm.ValueTypeI32}, Body: body}},
		MemorySection:   []wasm.Memory{mem},
		ExportSection: []wasm.Export{
			{Name: "f", Type: wasm.ExternTypeFunc, Index: 0},
			{Name: "memory", Type: wasm.ExternTypeMemory, Index: 0},
		},
	})
}

// TestRecordFieldsWrap runs accesses through x + k, whose bounds checks the compiler may merge into a
// wider check of x, against the interpreter: a merged check must not trap where wasm does not, nor miss
// a trap, including for a negative k and when x + k wraps at 32 bits. Results, traps and memory must be
// the same.
func TestRecordFieldsWrap(t *testing.T) {
	if !platform.CompilerSupported() {
		t.Skip()
	}
	ctx := context.Background()
	shapes := map[string][]wrapAccess{
		"record":          {{store: true}, {k: 4, store: true}, {k: 8, store: true}},
		"x-4":             {{}, {k: 0xFFFFFFFC, store: true}},
		"x-8..x+4":        {{}, {k: 0xFFFFFFF8}, {k: 0xFFFFFFFC}, {k: 4}, {store: true}},
		"x+4 then x-4":    {{k: 4}, {k: 0xFFFFFFFC, store: true}},
		"x+65532":         {{}, {k: 65532}},
		"x+0x7FFFFFFF":    {{}, {k: 0x7FFFFFFF, store: true}},
		"x+0xFFFF0000":    {{}, {k: 0xFFFF0000}},
		"wrapped first":   {{k: 0xFFFF0000}, {k: 0xFFFF0004}, {store: true}},
		"offsets":         {{offset: 8}, {k: 4, offset: 4, store: true}, {k: 0xFFFFFFFC, offset: 16}, {k: 0xFFFFFFFC, offset: 4}},
		"far offset":      {{offset: 65528}, {k: 8, store: true}},
		"wide":            {{store: true, wide: true}, {k: 4}, {k: 0xFFFFFFF8, wide: true}, {k: 12, store: true}},
		"past then below": {{k: 0x7FFFFFFF}, {k: 0xFFFFFFFC}, {k: 8, store: true, wide: true}},
	}
	xs := []uint64{
		0, 4, 8, 100, 65536 - 16, 65536 - 12, 65536 - 8, 65536 - 4, 65536 - 1, 65536, 65536 + 4, 0x1FFF8,
		0x7FFFFFFF, 0x80000000, 0x80000001, 0xFFFF0000, 0xFFFFFFF0, 0xFFFFFFF4, 0xFFFFFFF8, 0xFFFFFFFC, 0xFFFFFFFF,
	}
	interpreter := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigInterpreter())
	compilers := map[string]wazy.Runtime{
		"optimizing": wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler().WithTiering(false)),
		"tiered":     wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigCompiler()),
	}
	for config, compiler := range compilers {
		for name, accesses := range shapes {
			for _, maxPages := range []uint64{1, 2, 65535, 65536, 0} {
				bin := recordWrapModule(maxPages, accesses)
				want, err := interpreter.Instantiate(ctx, bin)
				require.NoError(t, err)
				got, err := compiler.Instantiate(ctx, bin)
				require.NoError(t, err)
				for _, x := range xs {
					msg := fmt.Sprintf("%s %s max=%d x=%#x", config, name, maxPages, x)
					wantRes, wantErr := want.ExportedFunction("f").Call(ctx, x)
					gotRes, gotErr := got.ExportedFunction("f").Call(ctx, x)
					require.Equal(t, wantErr == nil, gotErr == nil, "%s: %v, %v", msg, wantErr, gotErr)
					if wantErr != nil {
						require.Equal(t, wantErr.Error(), gotErr.Error(), msg)
					}
					require.Equal(t, wantRes, gotRes, msg)
					wantMem, ok := want.Memory().Read(0, 65536)
					require.True(t, ok)
					gotMem, ok := got.Memory().Read(0, 65536)
					require.True(t, ok)
					require.True(t, bytes.Equal(wantMem, gotMem), "%s: memory differs", msg)
				}
				require.NoError(t, want.Close(ctx))
				require.NoError(t, got.Close(ctx))
			}
		}
		require.NoError(t, compiler.Close(ctx))
	}
	require.NoError(t, interpreter.Close(ctx))
}
