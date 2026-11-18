package backend

import (
	"context"

	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
)

// mockMachine implements Machine for testing.
type mockMachine struct {
	argResultInts, argResultFloats []regalloc.RealReg
	startBlock                     func(block ssa.BasicBlock)
	lowerSingleBranch              func(b *ssa.Instruction)
	lowerConditionalBranch         func(b *ssa.Instruction)
	lowerInstr                     func(instruction *ssa.Instruction)
	endBlock                       func()
	endLoweringFunction            func()
	reset                          func()
	insertMove                     func(dst, src regalloc.VReg)
	insertLoadConstant             func(instr *ssa.Instruction, vr regalloc.VReg)
	format                         func() string
	linkAdjacentBlocks             func(prev, next ssa.BasicBlock)
}

func (m mockMachine) StartLoweringFunction(maxBlockID ssa.BasicBlockID) { panic("implement me") }

func (m mockMachine) CallTrampolineIslandInfo(_ int) (_, _ int, _ error) { panic("implement me") }

// CompiledBlockOffsets implements Machine.CompiledBlockOffsets.
func (m mockMachine) CompiledBlockOffsets() []CompiledBlockOffset { return nil }

// FrameSize implements Machine.FrameSize.
func (m mockMachine) FrameSize() int64 { return 0 }

// SetHasEHContext implements Machine.SetHasEHContext.
func (m mockMachine) SetHasEHContext(bool) {}

// EhCtxSlotOffsets implements Machine.EhCtxSlotOffsets.
func (m mockMachine) EhCtxSlotOffsets() (int64, int64) { return 0, 8 }

// CompileThrowTransferRegisterRestore implements Machine.CompileThrowTransferRegisterRestore.
func (m mockMachine) CompileThrowTransferRegisterRestore() []byte { panic("TODO") }

func (m mockMachine) ArgsResultsRegs() (argResultInts, argResultFloats []regalloc.RealReg) {
	return m.argResultInts, m.argResultFloats
}

func (m mockMachine) RegAlloc() { panic("implement me") }

func (m mockMachine) LowerParams(params []ssa.Value) { panic("implement me") }

func (m mockMachine) PinContext() (regalloc.VReg, regalloc.VReg) {
	return regalloc.VRegInvalid, regalloc.VRegInvalid
}

func (m mockMachine) LowerReturns(returns []ssa.Value) { panic("implement me") }

func (m mockMachine) CompileEntryPreamble(signature *ssa.Signature) []byte {
	panic("TODO")
}

func (m mockMachine) CompileStackGrowCallSequence() []byte {
	panic("TODO")
}

func (m mockMachine) CompileYieldTrampoline() []byte {
	panic("TODO")
}

// CompileGoFunctionTrampoline implements Machine.CompileGoFunctionTrampoline.
func (m mockMachine) CompileGoFunctionTrampoline(nativeapi.ExitCode, *ssa.Signature, bool) []byte {
	panic("TODO")
}

// Encode implements Machine.Encode.
func (m mockMachine) Encode(context.Context) (err error) { return }

// ResolveRelocations implements Machine.ResolveRelocations.
func (m mockMachine) ResolveRelocations([]int, int, []byte, []RelocationInfo, []int) {}

// PostRegAlloc implements Machine.SetupPrologue.
func (m mockMachine) PostRegAlloc() {}

// InsertReturn implements Machine.InsertReturn.
func (m mockMachine) InsertReturn() { panic("TODO") }

// LinkAdjacentBlocks implements Machine.LinkAdjacentBlocks.
func (m mockMachine) LinkAdjacentBlocks(prev, next ssa.BasicBlock) { m.linkAdjacentBlocks(prev, next) }

// SetCurrentABI implements Machine.SetCurrentABI.
func (m mockMachine) SetCurrentABI(*FunctionABI) {}

// SetCompiler implements Machine.SetCompiler.
func (m mockMachine) SetCompiler(Compiler) {}

// StartBlock implements Machine.StartBlock.
func (m mockMachine) StartBlock(block ssa.BasicBlock) {
	m.startBlock(block)
}

// LowerSingleBranch implements Machine.LowerSingleBranch.
func (m mockMachine) LowerSingleBranch(b *ssa.Instruction) {
	m.lowerSingleBranch(b)
}

// LowerConditionalBranch implements Machine.LowerConditionalBranch.
func (m mockMachine) LowerConditionalBranch(b *ssa.Instruction) {
	m.lowerConditionalBranch(b)
}

// LowerInstr implements Machine.LowerInstr.
func (m mockMachine) LowerInstr(instruction *ssa.Instruction) {
	m.lowerInstr(instruction)
}

// EndBlock implements Machine.EndBlock.
func (m mockMachine) EndBlock() {
	m.endBlock()
}

// EndLoweringFunction implements Machine.EndLoweringFunction.
func (m mockMachine) EndLoweringFunction() {
	m.endLoweringFunction()
}

// Reset implements Machine.Reset.
func (m mockMachine) Reset() {
	m.reset()
}

// FlushPendingInstructions implements Machine.FlushPendingInstructions.
func (m mockMachine) FlushPendingInstructions() {}

// InsertMove implements Machine.InsertMove.
func (m mockMachine) InsertMove(dst, src regalloc.VReg, typ ssa.Type) {
	m.insertMove(dst, src)
}

// InsertLoadConstantBlockArg implements Machine.InsertLoadConstantBlockArg.
func (m mockMachine) InsertLoadConstantBlockArg(instr *ssa.Instruction, vr regalloc.VReg) {
	m.insertLoadConstant(instr, vr)
}

// Format implements Machine.Format.
func (m mockMachine) Format() string {
	return m.format()
}

// DisableStackCheck implements Machine.DisableStackCheck.
func (m mockMachine) DisableStackCheck() {}

var _ Machine = (*mockMachine)(nil)
