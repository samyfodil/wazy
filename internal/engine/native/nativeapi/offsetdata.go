package nativeapi

import (
	"fmt"

	"github.com/samyfodil/wazy/internal/wasm"
)

const (
	// FunctionInstanceSize is the size of native.functionInstance.
	FunctionInstanceSize = 24
	// FunctionInstanceExecutableOffset is an offset of `executable` field in native.functionInstance
	FunctionInstanceExecutableOffset = 0
	// FunctionInstanceModuleContextOpaquePtrOffset is an offset of `moduleContextOpaquePtr` field in native.functionInstance
	FunctionInstanceModuleContextOpaquePtrOffset = 8
	// FunctionInstanceTypeIDOffset is an offset of `typeID` field in native.functionInstance
	FunctionInstanceTypeIDOffset = 16
)

const (
	// ExecutionContextOffsetExitCodeOffset is an offset of `exitCode` field in native.executionContext
	ExecutionContextOffsetExitCodeOffset Offset = 0
	// ExecutionContextOffsetGCPause is the flag the collector writes 1 into to stop the world, which a call reads
	// where it can park (see callEngine.parkIfPaused). It sits in the padding
	// after the exit code, so the collector costs this struct nothing at all -- which matters because it is
	// embedded in the per-call callEngine, close enough to a Go size class boundary that eight bytes would cost
	// 256 per call.
	ExecutionContextOffsetGCPause Offset = 4
	// ExecutionContextOffsetCallerModuleContextPtr is an offset of `callerModuleContextPtr` field in native.executionContext
	ExecutionContextOffsetCallerModuleContextPtr Offset = 8
	// ExecutionContextOffsetOriginalFramePointer is an offset of `originalFramePointer` field in native.executionContext
	ExecutionContextOffsetOriginalFramePointer Offset = 16
	// ExecutionContextOffsetOriginalStackPointer is an offset of `originalStackPointer` field in native.executionContext
	ExecutionContextOffsetOriginalStackPointer Offset = 24
	// ExecutionContextOffsetGoReturnAddress is an offset of `goReturnAddress` field in native.executionContext
	ExecutionContextOffsetGoReturnAddress Offset = 32
	// ExecutionContextOffsetStackBottomPtr is an offset of `stackBottomPtr` field in native.executionContext.
	// NOTE: the value at this offset is the stack-bounds-check LIMIT, i.e. the
	// buffer bottom biased UP by backend.StackBoundsCheckMarginBytes (H7's
	// MARGIN); the prologue/go-call checks compare SP directly against it. See
	// callEngine.stackCheckLimitPtr and the proof on StackBoundsCheckMarginBytes.
	ExecutionContextOffsetStackBottomPtr Offset = 40
	// ExecutionContextOffsetGoCallReturnAddress is an offset of `goCallReturnAddress` field in native.executionContext
	ExecutionContextOffsetGoCallReturnAddress Offset = 48
	// ExecutionContextOffsetStackPointerBeforeGoCall is an offset of `StackPointerBeforeGoCall` field in native.executionContext
	ExecutionContextOffsetStackPointerBeforeGoCall Offset = 56
	// ExecutionContextOffsetStackGrowRequiredSize is an offset of `stackGrowRequiredSize` field in native.executionContext
	ExecutionContextOffsetStackGrowRequiredSize Offset = 64
	// ExecutionContextOffsetMemoryGrowTrampolineAddress is an offset of `memoryGrowTrampolineAddress` field in native.executionContext
	ExecutionContextOffsetMemoryGrowTrampolineAddress Offset = 72
	// ExecutionContextOffsetStackGrowCallTrampolineAddress is an offset of `stackGrowCallTrampolineAddress` field in native.executionContext.
	ExecutionContextOffsetStackGrowCallTrampolineAddress Offset = 80
	// ExecutionContextOffsetCheckModuleExitCodeTrampolineAddress is an offset of `checkModuleExitCodeTrampolineAddress` field in native.executionContext.
	ExecutionContextOffsetCheckModuleExitCodeTrampolineAddress Offset = 88
	// ExecutionContextOffsetSavedRegistersBegin is an offset of the first element of `savedRegisters` field in native.executionContext
	ExecutionContextOffsetSavedRegistersBegin Offset = 96
	// ExecutionContextOffsetSavedRegistersEnd is one past the last byte of `savedRegisters`.
	//
	// The field is sized to the largest layout either ISA actually writes there, not to a round
	// number: amd64's stackGrowSaveVRegs needs 464 bytes (29 registers x a 16-byte slot each) and
	// arm64's saveRequiredRegs needs 496 (stp/ldp-paired, see registerSaveRestoreSlots). The
	// remaining slack is deliberately small -- savedRegisters sits inside the per-call callEngine,
	// so every unused byte here is paid on every invocation, and the 1024 bytes this used to be
	// pushed that allocation a whole Go size class up.
	//
	// AssertSavedRegistersFit is what keeps it honest: both backends run it over every register
	// list they lay out, so a list that outgrows this bound fails loudly at code-generation time
	// (i.e. on the first module ever compiled) rather than silently writing over the fields below.
	ExecutionContextOffsetSavedRegistersEnd Offset = 608
	// ExecutionContextOffsetGoFunctionCallCalleeModuleContextOpaque is an offset of `goFunctionCallCalleeModuleContextOpaque` field in native.executionContext
	ExecutionContextOffsetGoFunctionCallCalleeModuleContextOpaque Offset = 608
	// ExecutionContextOffsetTableGrowTrampolineAddress is an offset of `tableGrowTrampolineAddress` field in native.executionContext
	ExecutionContextOffsetTableGrowTrampolineAddress Offset = 616
	// ExecutionContextOffsetRefFuncTrampolineAddress is an offset of `refFuncTrampolineAddress` field in native.executionContext
	ExecutionContextOffsetRefFuncTrampolineAddress      Offset = 624
	ExecutionContextOffsetMemmoveAddress                Offset = 632
	ExecutionContextOffsetFramePointerBeforeGoCall      Offset = 640
	ExecutionContextOffsetMemoryWait32TrampolineAddress Offset = 648
	ExecutionContextOffsetMemoryWait64TrampolineAddress Offset = 656
	ExecutionContextOffsetMemoryNotifyTrampolineAddress Offset = 664
	// ExecutionContextOffsetThrowAllocTrampolineAddress is the address of the
	// throw-alloc trampoline, which allocates the Exception heap object,
	// sets exceptionParamsPtr, and returns the exnref.
	ExecutionContextOffsetThrowAllocTrampolineAddress Offset = 672
	ExecutionContextOffsetThrowTrampolineAddress      Offset = 680
	// ExecutionContextOffsetExceptionRef holds the exnref of the caught exception,
	// used on the throw side and by catch_ref/catch_all_ref handlers.
	ExecutionContextOffsetExceptionRef Offset = 688
	// ExecutionContextOffsetExceptionParamsPtr points into the Exception's
	// Params slice backing array. Used by both throw (store params) and
	// catch (load params) sides.
	ExecutionContextOffsetExceptionParamsPtr Offset = 696
	// ExecutionContextOffsetCaughtExceptionClauseIdx is the caught flag: non-zero
	// while a throw resumes a catching frame, read by the check after every call
	// that can throw inside a try_table and cleared by its landing pad.
	ExecutionContextOffsetCaughtExceptionClauseIdx Offset = 704
	// ExecutionContextOffsetThrownTag is the *wasm.TagInstance of the exception
	// being caught, which the landing pad compares against its catch clauses.
	ExecutionContextOffsetThrownTag Offset = 712
	// ExecutionContextOffsetGCCheckTrampolineAddress is the address of the trampoline behind ref.test,
	// ref.cast and the subtype-aware call_indirect check. See nativeapi.ExitCodeGCCheck.
	ExecutionContextOffsetGCCheckTrampolineAddress Offset = 720
	// ExecutionContextOffsetMemclrAddress is the offset of `memclrAddress`, the entry PC of
	// the Go runtime's memclrNoHeapPointers, called by the memory.fill lowering.
	ExecutionContextOffsetMemclrAddress Offset = 728
	// ExecutionContextOffsetPreemptWordAddress is the offset of `preemptWordAddress`, the address
	// of the calling goroutine's g.stackguard0. See StackPreempt.
	ExecutionContextOffsetPreemptWordAddress Offset = 736
	// ExecutionContextOffsetYieldSavedLR is the offset of `yieldSavedLR`, where arm64 code keeps
	// the link register while it yields from a preemption check. See ssa.OpcodeYield.
	ExecutionContextOffsetYieldSavedLR Offset = 744
	// ExecutionContextOffsetTierUpRequest is the offset of `tierUpRequest`, where one-pass code that has run
	// out of its budget puts its local function index plus one before it yields, to ask for the optimizer.
	ExecutionContextOffsetTierUpRequest Offset = 752
	// ExecutionContextOffsetTierUpModuleContextPtr is the offset of `tierUpModuleContextPtr`, the module
	// context of the function asking for the optimizer.
	ExecutionContextOffsetTierUpModuleContextPtr Offset = 760
	// ExecutionContextOffsetTierUpLoop is the offset of `tierUpLoop`, the loop, counted from one in the
	// order loops start in the body, whose header a tier-up request came from, or zero for the entry.
	ExecutionContextOffsetTierUpLoop Offset = 768
	// ExecutionContextOffsetOSRBuffer is the offset of `osrBuffer`, where one-pass code moving to the
	// optimizer's code for a loop it is in leaves its locals, one in each 8 bytes, for that code to read.
	ExecutionContextOffsetOSRBuffer Offset = 776
)

// AssertSavedRegistersFit panics if a save/restore layout that ends at absolute offset end
// (exclusive) within native.executionContext would run past savedRegisters and into the fields
// after it -- which, since the store is a raw offset off the execution context pointer, would
// silently corrupt trampoline addresses and guest state rather than fault. Every backend layout of
// that region goes through here; see ExecutionContextOffsetSavedRegistersEnd.
func AssertSavedRegistersFit(end int64) {
	if end > ExecutionContextOffsetSavedRegistersEnd.I64() {
		panic(fmt.Sprintf("BUG: register save area needs %d bytes, but executionContext.savedRegisters holds %d",
			end-ExecutionContextOffsetSavedRegistersBegin.I64(),
			ExecutionContextOffsetSavedRegistersEnd.I64()-ExecutionContextOffsetSavedRegistersBegin.I64()))
	}
}

// ModuleContextOffsetData allows the compilers to get the information about offsets to the fields of native.moduleContextOpaque,
// This is unique per module.
type ModuleContextOffsetData struct {
	TotalSize int
	ModuleInstanceOffset,
	// MemoriesBegin is the base of an array of memoryRecordSize-byte records,
	// one per memory in the module's memory index space (imports first, then
	// module-defined). For an imported memory (index < the module's
	// ImportMemoryCount), the record holds {*wasm.MemoryInstance, owner's
	// opaque module context ptr}; the third field is unused padding. For a
	// local memory, it holds {buffer base pointer, byte length,
	// *wasm.MemoryInstance}: the third field lets lowerLocalMemoryGrow's fast
	// path reach the live MemoryInstance (for its nativeGrowCap/sizeBytes
	// fields) with a single constant-offset load off moduleCtxPtrValue,
	// rather than chasing ModuleInstance -> Memories slice data pointer ->
	// element, which costs an extra load now that Memories is a slice (was a
	// single field pre-multi-memory). See MemoryOffset.
	MemoriesBegin,
	ImportedFunctionsBegin,
	GlobalsBegin,
	TypeIDs1stElement,
	TablesBegin,
	TagsBegin,
	BeforeListenerTrampolines1stElement,
	AfterListenerTrampolines1stElement,
	DataInstances1stElement,
	ElementInstances1stElement,
	// TierTable holds the address of the compiled module's tier slots: per local function, the entry of
	// its optimized code once there is one, and the budget its one-pass code counts down until then.
	TierTable Offset
}

// ImportedFunctionOffset returns an offset of the i-th imported function.
// Each item is stored as native.functionInstance whose size matches FunctionInstanceSize.
func (m *ModuleContextOffsetData) ImportedFunctionOffset(i wasm.Index) (
	executableOffset, moduleCtxOffset, typeIDOffset Offset,
) {
	base := m.ImportedFunctionsBegin + Offset(i)*FunctionInstanceSize
	return base, base + 8, base + 16
}

// GlobalInstanceOffset returns an offset of the i-th global instance.
func (m *ModuleContextOffsetData) GlobalInstanceOffset(i wasm.Index) Offset {
	return m.GlobalsBegin + Offset(i)*16
}

// Offset represents an offset of a field of a struct.
type Offset int32

// U32 encodes an Offset as uint32 for convenience.
func (o Offset) U32() uint32 {
	return uint32(o)
}

// I64 encodes an Offset as int64 for convenience.
func (o Offset) I64() int64 {
	return int64(o)
}

// U64 encodes an Offset as int64 for convenience.
func (o Offset) U64() uint64 {
	return uint64(o)
}

// memoryRecordSize is the byte size of each MemoriesBegin record: three
// 8-byte fields, interpreted differently for a local vs. an imported memory.
// See ModuleContextOffsetData.MemoriesBegin.
const memoryRecordSize = 24

// MemoryOffset returns the offset of the memoryIndex-th memory's record.
func (m *ModuleContextOffsetData) MemoryOffset(memoryIndex int) Offset {
	return m.MemoriesBegin + Offset(memoryIndex)*memoryRecordSize
}

// LocalMemoryInstancePtrOffset returns the offset, within the memoryIndex-th
// local memory's record, of the *wasm.MemoryInstance pointer field (only
// meaningful for a local, i.e. non-imported, memory -- see MemoriesBegin).
func (m *ModuleContextOffsetData) LocalMemoryInstancePtrOffset(memoryIndex int) Offset {
	return m.MemoryOffset(memoryIndex) + 16
}

// TableOffset returns an offset of the i-th table instance.
func (m *ModuleContextOffsetData) TableOffset(tableIndex int) Offset {
	return m.TablesBegin + Offset(tableIndex)*8
}

// TagOffset returns an offset of the i-th tag instance pointer.
func (m *ModuleContextOffsetData) TagOffset(tagIndex int) Offset {
	return m.TagsBegin + Offset(tagIndex)*8
}

// NewModuleContextOffsetData creates a ModuleContextOffsetData determining the structure of moduleContextOpaque for the given Module.
// The structure is described in the comment of native.moduleContextOpaque.
func NewModuleContextOffsetData(m *wasm.Module, withListener bool) ModuleContextOffsetData {
	ret := ModuleContextOffsetData{}
	var offset Offset

	ret.ModuleInstanceOffset = 0
	offset += 8

	if memories := int(m.ImportMemoryCount) + len(m.MemorySection); memories > 0 {
		offset = align8(offset)
		ret.MemoriesBegin = offset
		offset += Offset(memories) * memoryRecordSize
	} else {
		// Indicates that there's no memory at all.
		ret.MemoriesBegin = -1
	}

	if m.ImportFunctionCount > 0 {
		offset = align8(offset)
		ret.ImportedFunctionsBegin = offset
		// Each function is stored native.functionInstance.
		size := int(m.ImportFunctionCount) * FunctionInstanceSize
		offset += Offset(size)
	} else {
		ret.ImportedFunctionsBegin = -1
	}

	if globals := int(m.ImportGlobalCount) + len(m.GlobalSection); globals > 0 {
		// Align to 16 bytes for globals, as f32/f64/v128 might be loaded via SIMD instructions.
		offset = align16(offset)
		ret.GlobalsBegin = offset
		// Pointers to *wasm.GlobalInstance.
		offset += Offset(globals) * 16
	} else {
		ret.GlobalsBegin = -1
	}

	if tables := len(m.TableSection) + int(m.ImportTableCount); tables > 0 {
		offset = align8(offset)
		ret.TypeIDs1stElement = offset
		offset += 8 // First element of TypeIDs.

		ret.TablesBegin = offset
		// Pointers to *wasm.TableInstance.
		offset += Offset(tables) * 8
	} else {
		ret.TypeIDs1stElement = -1
		ret.TablesBegin = -1
	}

	if tags := int(m.ImportTagCount) + len(m.TagSection); tags > 0 {
		offset = align8(offset)
		ret.TagsBegin = offset
		// Pointers to *wasm.TagInstance.
		offset += Offset(tags) * 8
	} else {
		ret.TagsBegin = -1
	}

	if withListener {
		offset = align8(offset)
		ret.BeforeListenerTrampolines1stElement = offset
		offset += 8 // First element of BeforeListenerTrampolines.

		ret.AfterListenerTrampolines1stElement = offset
		offset += 8 // First element of AfterListenerTrampolines.
	} else {
		ret.BeforeListenerTrampolines1stElement = -1
		ret.AfterListenerTrampolines1stElement = -1
	}

	ret.DataInstances1stElement = offset
	offset += 8 // First element of DataInstances.

	ret.ElementInstances1stElement = offset
	offset += 8 // First element of ElementInstances.

	ret.TierTable = offset
	offset += 8

	ret.TotalSize = int(align16(offset))
	return ret
}

func align16(o Offset) Offset {
	return (o + 15) &^ 15
}

func align8(o Offset) Offset {
	return (o + 7) &^ 7
}
