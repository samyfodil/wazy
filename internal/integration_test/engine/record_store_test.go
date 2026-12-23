package adhoc

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/samyfodil/wazy"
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
