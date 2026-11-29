package backend

import (
	"context"

	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
)

type (
	// Machine is a backend for a specific ISA machine.
	Machine interface {
		// StartLoweringFunction is called when the compilation of the given function is started.
		// The maxBlockID is the maximum ssa.BasicBlockID in the function.
		StartLoweringFunction(maxBlockID ssa.BasicBlockID)

		// LinkAdjacentBlocks is called after finished lowering all blocks in order to create one single instruction list.
		LinkAdjacentBlocks(prev, next ssa.BasicBlock)

		// StartBlock is called when the compilation of the given block is started.
		// The order of this being called is the reverse post order of the ssa.BasicBlock(s) as we iterate with
		// ssa.Builder BlockIteratorReversePostOrderBegin and BlockIteratorReversePostOrderEnd.
		StartBlock(ssa.BasicBlock)

		// EndBlock is called when the compilation of the current block is finished.
		EndBlock()

		// FlushPendingInstructions flushes the pending instructions to the buffer.
		// This will be called after the lowering of each SSA Instruction.
		FlushPendingInstructions()

		// DisableStackCheck disables the stack check for the current compilation for debugging/testing.
		DisableStackCheck()

		// SetCurrentABI initializes the FunctionABI for the given signature.
		SetCurrentABI(abi *FunctionABI)

		// SetCompiler sets the compilation context used for the lifetime of Machine.
		// This is only called once per Machine, i.e. before the first compilation.
		SetCompiler(Compiler)

		// LowerSingleBranch is called when the compilation of the given single branch is started.
		LowerSingleBranch(b *ssa.Instruction)

		// LowerConditionalBranch is called when the compilation of the given conditional branch is started.
		LowerConditionalBranch(b *ssa.Instruction)

		// LowerInstr is called for each instruction in the given block except for the ones marked as already lowered
		// via Compiler.MarkLowered. The order is reverse, i.e. from the last instruction to the first one.
		//
		// Note: this can lower multiple instructions (which produce the inputs) at once whenever it's possible
		// for optimization.
		LowerInstr(*ssa.Instruction)

		// Reset resets the machine state for the next compilation.
		Reset()

		// InsertMove inserts a move instruction from src to dst whose type is typ.
		InsertMove(dst, src regalloc.VReg, typ ssa.Type)

		// InsertReturn inserts the return instruction to return from the current function.
		InsertReturn()

		// InsertLoadConstantBlockArg inserts the instruction(s) to load the constant value into the given regalloc.VReg.
		InsertLoadConstantBlockArg(instr *ssa.Instruction, vr regalloc.VReg)

		// Format returns the string representation of the currently compiled machine code.
		// This is only for testing purpose.
		Format() string

		// RegAlloc does the register allocation after lowering.
		RegAlloc()

		// PostRegAlloc does the post register allocation, e.g. setting up prologue/epilogue, redundant move elimination, etc.
		PostRegAlloc()

		// ResolveRelocations resolves the relocations after emitting machine code.
		//  * refToBinaryOffset: the map from the function reference (ssa.FuncRef) to the executable offset.
		//  * importedFns: the max index of the imported functions at the beginning of refToBinaryOffset
		//  * executable: the binary to resolve the relocations.
		//  * relocations: the relocations to resolve.
		//  * callTrampolineIslandOffsets: the offsets of the trampoline islands in the executable.
		ResolveRelocations(
			refToBinaryOffset []int,
			importedFns int,
			executable []byte,
			relocations []RelocationInfo,
			callTrampolineIslandOffsets []int,
		)

		// Encode encodes the machine instructions to the Compiler.
		Encode(ctx context.Context) error

		// CompileGoFunctionTrampoline compiles the trampoline function  to call a Go function of the given exit code and signature.
		CompileGoFunctionTrampoline(exitCode nativeapi.ExitCode, sig *ssa.Signature, needModuleContextPtr bool) []byte

		// CompileStackGrowCallSequence returns the sequence of instructions shared by all functions to
		// call the stack grow builtin function.
		CompileStackGrowCallSequence() []byte

		// CompileYieldTrampoline compiles the trampoline the slow path of a preemption check calls
		// to return to Go (see ssa.OpcodeYield). Unlike a Go-call trampoline, it preserves every
		// register.
		CompileYieldTrampoline() []byte

		// CompileThrowTransferRegisterRestore returns a tiny callable blob
		// (execCtx in the ISA's conventional first-argument register in,
		// callee-saved registers restored from
		// native.executionContext.savedRegisters, plain return out) used by
		// the throw-time control transfer (afterThrowTransferEntrypoint /
		// (*callEngine).handleThrow) in place of a Go-call trampoline's own
		// post-exit register-restore tail, which a throw transfer bypasses
		// entirely (it jumps straight into an arbitrary landing pad, never
		// through goCallReturnAddress).
		CompileThrowTransferRegisterRestore() []byte

		// CompileEntryPreamble returns the sequence of instructions shared by multiple functions to
		// enter the function from Go.
		CompileEntryPreamble(signature *ssa.Signature) []byte

		// LowerParams lowers the given parameters.
		LowerParams(params []ssa.Value)

		// LowerReturns lowers the given returns.
		LowerReturns(returns []ssa.Value)

		// ArgsResultsRegs returns the registers used for arguments and return values.
		ArgsResultsRegs() (argResultInts, argResultFloats []regalloc.RealReg)

		// PinContext is called before a wasm function that calls wasm functions is lowered. It returns
		// the registers that then hold the execution and module context pointers throughout the
		// function, or invalid ones where the backend passes them as ordinary arguments.
		// ssa.Signature.WasmFunction says which calls are to wasm functions.
		PinContext() (execCtx, moduleCtx regalloc.VReg)

		// CallTrampolineIslandInfo returns the interval of the offset where the trampoline island is placed, and
		// the size of the trampoline island. If islandSize is zero, the trampoline island is not used on this machine.
		CallTrampolineIslandInfo(numFunctions int) (interval, islandSize int, err error)

		// CompiledBlockOffsets returns the resolved, function-body-relative
		// start offsets of every ssa.BasicBlock compiled in the most recent
		// Compile(), in final code-layout order. Valid only after Encode()
		// (i.e. after Finalize()) has run for the current function and
		// before the next Reset(); a block eliminated by dead-block
		// elimination is simply absent from the result. Used by the engine
		// to build the per-function exception side table (offsets of
		// try_table body ranges and catch-clause landing pads) from the
		// same block-position bookkeeping the backend already maintains
		// for branch-target resolution.
		CompiledBlockOffsets() []CompiledBlockOffset

		// FrameSize returns the most recently compiled function's total
		// fixed-frame size (clobbered-register + spill-slot area, in
		// bytes), i.e. what SP is offset by from FP/the frame's base
		// throughout the function's steady-state execution. On amd64,
		// where the exception unwinder recovers a frame's FP (RBP) but not
		// its SP directly (see backend/isa/amd64/stack.go:UnwindStackForThrow),
		// the engine uses this to compute SP = FP - FrameSize for the
		// matched catching frame before transferring control to its
		// landing pad. Valid after Finalize(), like CompiledBlockOffsets.
		FrameSize() int64

		// SetHasEHContext records, for the function about to be compiled,
		// whether it contains a try_table with catch clauses and therefore
		// needs the reserved per-frame execCtx/moduleCtx slots (see
		// EhCtxSlotOffsets). It must be called after SSA lowering and
		// before RegAlloc()/PostRegAlloc() (which reserve the frame space
		// and emit the two prologue stores respectively). When false (the
		// default, re-established by Reset()), the frame layout and prologue
		// are byte-for-byte identical to before P3.0 -- non-EH functions
		// pay nothing. This is the P3.0 "fixed frame slot" enabling
		// primitive: it only reserves space and stores execCtx/moduleCtx;
		// nothing reads the slots yet, so runtime behavior is unchanged.
		SetHasEHContext(v bool)

		// EhCtxSlotOffsets returns the SP-relative, compile-time-constant
		// byte offsets of the reserved per-frame slots that setupPrologue
		// stores execCtx and moduleCtx into (from the entry-ABI registers:
		// rax/rbx on amd64, x0/x1 on arm64). Because these slots are carved
		// out of the very bottom of the spill-slot region before the
		// register allocator hands out any of its own slots, the offsets are
		// fixed regardless of how many spill slots the function ends up
		// needing, and they are SP-relative hence relocation-safe across a
		// stack grow. Only meaningful for functions where SetHasEHContext(true)
		// was set; a later phase reloads execCtx/moduleCtx from here in
		// self-sufficient landing pads.
		EhCtxSlotOffsets() (execCtxOffset, moduleCtxOffset int64)
	}

	// CompiledBlockOffset pairs an ssa.BasicBlockID with its resolved,
	// function-body-relative start offset in the compiled executable.
	CompiledBlockOffset struct {
		BlockID ssa.BasicBlockID
		Offset  int64
	}
)
