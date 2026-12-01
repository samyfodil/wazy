package frontend

import (
	"fmt"
	"strings"
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// memoryBlocksModule is a function of one i32 that reads memory in an if and again after it, with its
// memory imported or its own.
func memoryBlocksModule(imported bool) *wasm.Module {
	body := []byte{
		wasm.OpcodeLocalGet, 0, wasm.OpcodeIf, 0x40,
		wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Load, 2, 0, wasm.OpcodeDrop,
		wasm.OpcodeEnd,
		wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Load, 2, 4, wasm.OpcodeDrop,
		wasm.OpcodeEnd,
	}
	m := &wasm.Module{
		TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeI32}, ParamNumInUint64: 1}},
		FunctionSection: []wasm.Index{0},
		CodeSection:     []wasm.Code{{Body: body}},
	}
	if imported {
		m.ImportMemoryCount = 1
		m.ImportSection = []wasm.Import{{Module: "env", Name: "mem", Type: wasm.ExternTypeMemory, DescMem: &wasm.Memory{Min: 1}}}
	} else {
		m.MemorySection = []wasm.Memory{{Min: 1}}
	}
	return m
}

func lowerMemoryBlocks(t *testing.T, imported, listener bool) (text, record string) {
	m := memoryBlocksModule(imported)
	require.NoError(t, m.Validate(api.CoreFeaturesV2))
	offset := nativeapi.NewModuleContextOffsetData(m, listener)
	fc := NewFrontendCompiler(m, ssa.NewBuilder(), &offset, listener, false)
	fc.Init(0, 0, &m.TypeSection[0], nil, m.CodeSection[0].Body, listener, 0)
	fc.LowerToSSA()
	return fc.formatBuilder(), fmt.Sprintf("Load v1, %#x\n", offset.MemoryOffset(0).U32())
}

// An imported memory's base and length are loaded where the body starts and found from there in each
// block, the one after the if too, rather than loaded again in each.
func TestCompiler_importedMemoryAcrossBlocks(t *testing.T) {
	text, record := lowerMemoryBlocks(t, true, false)
	blk0 := text[:strings.Index(text, "\nblk1")]
	offset := nativeapi.NewModuleContextOffsetData(memoryBlocksModule(true), false)
	length := fmt.Sprintf("Load v1, %#x\n", offset.MemoryOffset(0).U32()+8)
	for _, load := range []string{record, length} {
		require.Equal(t, 1, strings.Count(text, load), text)
		require.Equal(t, 1, strings.Count(blk0, load), text)
	}
}

// A module's own memory's base and length are each a load from the module context: those stay where they
// are read, each block loading its own.
func TestCompiler_ownMemoryLoadedWhereRead(t *testing.T) {
	text, record := lowerMemoryBlocks(t, false, false)
	require.Equal(t, 0, strings.Count(text[:strings.Index(text, "\nblk1")], record), text)
	require.Equal(t, 1, strings.Count(text[strings.Index(text, "\nblk3"):], record), text)
	require.Equal(t, 2, strings.Count(text, record), text)
}

// The listener called on entry can grow the memory: the base and length are loaded after it.
func TestCompiler_importedMemoryLoadedAfterListener(t *testing.T) {
	text, record := lowerMemoryBlocks(t, true, true)
	call := strings.Index(text, "CallIndirect")
	require.True(t, call >= 0, text)
	require.Equal(t, 0, strings.Count(text[:call], record), text)
	require.Equal(t, 1, strings.Count(text, record), text)
}
