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

// An imported memory's base and length are loaded where the body starts, both through one load of the
// memory's instance, and found from there in each block, the one after the if too, rather than loaded
// again through the instance in each.
func TestCompiler_importedMemoryAcrossBlocks(t *testing.T) {
	text, record := lowerMemoryBlocks(t, true, false)
	require.Equal(t, 1, strings.Count(text, record), text)
	blk0 := text[:strings.Index(text, "\nblk1")]
	require.Equal(t, 1, strings.Count(blk0, record), text)
	inst := blk0[strings.LastIndex(blk0[:strings.Index(blk0, record)], "\tv")+1 : strings.Index(blk0, record)]
	inst = strings.TrimSuffix(inst, ":i64 = ")
	for _, field := range []string{"0x8", "0x0"} {
		load := "Load " + inst + ", " + field + "\n"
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

// The length loaded right after the base takes the instance the base was loaded through, and one loaded
// after anything else loads the instance again.
func TestCompiler_memoryInstanceOfAdjacentLoads(t *testing.T) {
	m := memoryBlocksModule(true)
	require.NoError(t, m.Validate(api.CoreFeaturesV2))
	offset := nativeapi.NewModuleContextOffsetData(m, false)
	fc := NewFrontendCompiler(m, ssa.NewBuilder(), &offset, false, false)
	fc.Init(0, 0, &m.TypeSection[0], nil, m.CodeSection[0].Body, false, 0)
	fc.LowerToSSA()

	b := fc.ssaBuilder
	blk := b.AllocateBasicBlock()
	b.SetCurrentBlock(blk)
	instances := func() (n int) {
		for cur := blk.Root(); cur != nil; cur = cur.Next() {
			if cur.Opcode() == ssa.OpcodeLoad && cur.Arg() == fc.moduleCtxPtrValue {
				n++
			}
		}
		return n
	}
	fc.getMemoryBaseValue(0, true)
	fc.getMemoryLenValue(0, true)
	require.Equal(t, 1, instances())
	b.AllocateInstruction().AsIconst32(0).Insert(b)
	fc.getMemoryLenValue(0, true)
	require.Equal(t, 2, instances())
}

// Another memory's length, loaded right after a memory's base, is loaded through its own instance.
func TestCompiler_memoryInstanceOfAnotherMemory(t *testing.T) {
	mem := &wasm.Memory{Min: 1}
	m := &wasm.Module{
		TypeSection:       []wasm.FunctionType{{}},
		FunctionSection:   []wasm.Index{0},
		CodeSection:       []wasm.Code{{Body: []byte{wasm.OpcodeEnd}}},
		ImportMemoryCount: 2,
		ImportSection: []wasm.Import{
			{Module: "env", Name: "a", Type: wasm.ExternTypeMemory, DescMem: mem},
			{Module: "env", Name: "b", Type: wasm.ExternTypeMemory, DescMem: mem},
		},
	}
	offset := nativeapi.NewModuleContextOffsetData(m, false)
	fc := NewFrontendCompiler(m, ssa.NewBuilder(), &offset, false, false)
	fc.Init(0, 0, &m.TypeSection[0], nil, m.CodeSection[0].Body, false, 0)
	fc.LowerToSSA()

	b := fc.ssaBuilder
	blk := b.AllocateBasicBlock()
	b.SetCurrentBlock(blk)
	fc.getMemoryBaseValue(0, true)
	fc.getMemoryLenValue(1, true)
	var at []uint32
	for cur := blk.Root(); cur != nil; cur = cur.Next() {
		if cur.Opcode() == ssa.OpcodeLoad && cur.Arg() == fc.moduleCtxPtrValue {
			_, off, _ := cur.LoadData()
			at = append(at, off)
		}
	}
	require.Equal(t, []uint32{offset.MemoryOffset(0).U32(), offset.MemoryOffset(1).U32()}, at)
}
