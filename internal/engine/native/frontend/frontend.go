// Package frontend implements the translation of WebAssembly to SSA IR using the ssa package.
package frontend

import (
	"bytes"
	"math"
	"runtime"
	"slices"
	"sync"

	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/wasm"
)

// Compiler is in charge of lowering Wasm to SSA IR, and does the optimization
// on top of it in architecture-independent way.
type Compiler struct {
	// Per-module data that is used across all functions.

	m      *wasm.Module
	offset *nativeapi.ModuleContextOffsetData
	// ssaBuilder is a ssa.Builder used by this frontend.
	ssaBuilder ssa.Builder
	signatures map[*wasm.FunctionType]*ssa.Signature
	// sigs backs signatures' values, and sigTypes their parameters and results.
	sigs     []ssa.Signature
	sigTypes []ssa.Type
	// exitCheck is emitCheckModuleExitCodeCallTo bound to this Compiler: see exitCheckCall.
	exitCheck          func(ssa.BasicBlock, ssa.Values)
	sink               selectSink
	listenerSignatures map[*wasm.FunctionType][2]*ssa.Signature
	memoryGrowSig      ssa.Signature
	memoryWait32Sig    ssa.Signature
	memoryWait64Sig    ssa.Signature
	memoryNotifySig    ssa.Signature
	tableGrowSig       ssa.Signature
	refFuncSig         ssa.Signature
	gcSig              ssa.Signature
	memmoveSig         ssa.Signature
	memclrSig          ssa.Signature
	// loopYield makes loop headers, and the entries of the functions that need it,
	// check whether the runtime has asked the goroutine to stop. See
	// emitPreemptCheck.
	loopYield bool
	// entryCheck is the function's entry check, if it has one, and opening is
	// set while only blocks and nops have been lowered. See finishPreemptCheck.
	// tunedWork is the work of the loops that count on the entry check instead of
	// checking on entry themselves. See checkOnEntry.
	entryCheck *ssa.Instruction
	opening    bool
	tunedWork  uint64

	// Followings are reset by per function, except the module-invariant memory,
	// table and global tables that declareModuleInvariants fills in once.

	// wasmLocalToVariable maps the index (considered as wasm.Index of locals)
	// to the corresponding ssa.Variable.
	wasmLocalToVariable                 [] /* local index to */ ssa.Variable
	wasmLocalFunctionIndex              wasm.Index
	wasmFunctionTypeIndex               wasm.Index
	wasmFunctionTyp                     *wasm.FunctionType
	wasmFunctionLocalTypes              []wasm.ValueType
	wasmFunctionBody                    []byte
	wasmFunctionBodyOffsetInCodeSection uint64
	// branchHints are the function's wasm.Code.BranchHints, and branchHintAt how far branchHint has read them.
	branchHints  []wasm.BranchHint
	branchHintAt int
	// memoryBaseVariables, memoryLenVariables, memoryShared, memoryMaxPages, and
	// memoryMinSizeInBytes are index-correlated with the module's memory index
	// space (imports first, then module-defined -- see wasm.Module.MemorySection).
	memoryBaseVariables, memoryLenVariables []ssa.Variable
	needMemory                              bool
	// multiMemory is true when the module has more than one memory. It gates
	// the linear-path known-safe-bounds cache in memOpSetup (getKnownSafeBound/
	// recordKnownSafeBound): that cache's cross-block merge in
	// initializeCurrentBlockKnownBounds intersects bounds purely by base-address
	// ValueID, with no memory dimension, so under multi-memory a bound proven
	// for one memory could be incorrectly reused for another that happens to
	// share the same base address value. The simpler, single-block dominance
	// pass (passDominatedMemoryBoundsEliminationOpt in ssa/pass.go) has been
	// fixed to key on the memory-length SSA value too and stays enabled; this
	// linear-path pre-cache is disabled outright for multi-memory rather than
	// threading the same fix through the N-way predecessor intersection.
	// A deliberately coarse ceiling: ship correct now, add the memory-aware merge
	// if multi-memory codegen benchmarks show it's worth it.
	multiMemory bool
	// displacedBases are the bases of accesses far into a memory made in the current block; see
	// displacedAddress.
	displacedBases []displacedBase

	// sharesDisplacedAddress makes an access at a nonzero displacement from a base address go through the
	// absolute address an earlier access through that base computed, rather than compute its own. It is
	// worth it only where the addressing mode cannot fold base, index and displacement together: amd64
	// can, so a shared address there only costs an instruction and a register, and puts an add between a
	// pointer loaded from memory and the load through it. arm64 cannot, so an access with a displacement
	// needs the add anyway; one without keeps it off the path.
	sharesDisplacedAddress bool
	// limitsDisplacedAccess checks an access at a nonzero displacement from its base against a limit, the
	// memory's length less where the access ends, as one at none is, rather than add that end to the base
	// and compare the length with the sum. amd64 then compares and branches in one fused instruction, for
	// a register per distinct end in a loop; arm64 measured no faster.
	limitsDisplacedAccess bool
	memoryShared          []bool
	memoryMaxPages        []uint64
	// memoryIndex64 records, per memory index, whether that memory has an i64
	// index type, in which case its address and length operands are full 64-bit
	// values whose arithmetic can overflow. anyMemory64 is true if any does.
	memoryIndex64 []bool
	anyMemory64   bool
	// tableIndex64 is memoryIndex64's counterpart for the module's tables.
	tableIndex64 []bool
	anyTable64   bool
	// tableFixedLen is, per table, the length of one whose minimum is its maximum, which never changes:
	// growing past the maximum fails, and an import of such a type takes only a table of that very
	// length. It is -1 for any other table.
	tableFixedLen []int64
	// memoryMinSizeInBytes is the static minimum size of each memory in bytes.
	// Since memories never shrink, any access whose end is a constant within
	// this bound can never be out of bounds.
	memoryMinSizeInBytes          []uint64
	globalVariables               []ssa.Variable
	globalVariablesTypes          []ssa.Type
	mutableGlobalVariablesIndexes []wasm.Index // index to ^.
	// declaresSubtypes is set when the module's type section declares any
	// subtype relation. See declareModuleInvariants.
	declaresSubtypes bool
	needListener     bool
	// tailCallAsCall is set while listenedTailCall lowers a tail call as a call.
	tailCallAsCall       bool
	needSourceOffsetInfo bool
	// br is reused during lowering.
	br            *bytes.Reader
	loweringState loweringState

	knownSafeBounds    [] /* ssa.ValueID to */ knownSafeBound
	knownSafeBoundsSet []ssa.ValueID
	// checkedAdds is the addresses x + j, for a constant j, that this function checked, the latest last.
	// An access through x + k is checked through one while its check holds: see derivedSafeAddress.
	checkedAdds []checkedAdd
	// wraps is each value's latest i32.wrap_i64 and the block that computed it, so that addresses wrapped
	// from one value are one value wherever that block dominates, which the bounds checks' caches and
	// passes are keyed by. Entries of another function have another wrapGen.
	wraps   [] /* ssa.ValueID to */ wrapOf
	wrapGen uint32
	// boundsBlk is the block knownSafeBounds describe; see syncKnownSafeBounds.
	boundsBlk ssa.BasicBlock

	// wideMulTerms is scratch for fuseWideMulAdd.
	wideMulTerms []ssa.Value

	// leafKinds caches isInlinableLeaf per local function, and inlineLocals is inlineLeaf's scratch.
	leafKinds    []byte
	inlineLocals []ssa.Variable
	// inlineLeaves turns isInlinableLeaf on; see SetInlineLeaves.
	inlineLeaves bool
	// vecMap turns vector map loops on; see SetVecMap.
	vecMap bool
	// unrollLoops turns unrolling small loops on; see unrollCandidate.
	unrollLoops bool

	// osrLoop is, for an OSR entry, the loop it starts in, counted from zero in the order loops start in
	// the body, or -1; osrEntry is the block that reads the locals and goes there, and loopsSeen counts the
	// loops lowered so far. See SetOSRLoop.
	osrLoop   int
	osrEntry  ssa.BasicBlock
	loopsSeen int
	// inlinedCallee is one more than the local index of the innermost function inlineLeaf or inlineSelf
	// is lowering, and zero outside one. See memoryOutOfBoundsCode.
	inlinedCallee uint32
	// inlineBase is, while inlineSelf lowers the function's body in place of a call to itself, how many
	// control frames there are with the innermost copy's own; a return in it branches to that frame.
	inlineBase int
	// selfDepth is how many copies inlineSelf is lowering, one inside another, and selfInlineDepth how
	// many isInlinableSelf lets it.
	selfDepth, selfInlineDepth int
	// selfInlinable caches isInlinableSelf's verdict on the body of the function being compiled.
	selfInlinable byte
	// inlineResults is the block type of the frame inlineSelf lowers each copy in, and selfLocals the
	// variables of each copy's locals.
	inlineResults [ssa.MaxInlinedFrames]wasm.FunctionType
	selfLocals    [ssa.MaxInlinedFrames][]ssa.Variable
	// vecSum is the vector sum being lowered, and where to look for the next.
	vecSum vecSum
	// vecPlanner plans each loop for lowerVecMap, and popcountSim reads each for popcountLoop. They
	// keep their memory from one loop, and one function, to the next, as localTypesBuf does.
	vecPlanner vecPlanner
	vecLow     vecLowering
	clamp      clampScratch
	// catchArgs is lowerCatchHandler's.
	catchArgs     []ssa.Value
	popcountSim   *vsSim
	localTypesBuf []wasm.ValueType
	// lastStore is the last full-width store, while nothing that may write memory has run since in its
	// block: a load of the same address and width takes its value instead of reading it back.
	lastStore storedValue

	knownSafeBoundsAtTheEndOfBlocks   [] /* ssa.BlockID to */ knownSafeBoundsAtTheEndOfBlock
	varLengthKnownSafeBoundWithIDPool nativeapi.VarLengthPool[knownSafeBoundWithID]

	execCtxPtrValue, moduleCtxPtrValue ssa.Value

	// throwAllocSig is the signature for the throw-alloc trampoline:
	// (execCtx, tagIndex) → (exnref). Allocates the Exception and returns
	// its pointer so compiled code can pass it to the throw trampoline.
	throwAllocSig ssa.Signature
	// throwSig is the signature for the throw/throw_ref trampoline:
	// (execCtx, exnref) → (). Searches for a matching handler and restores.
	throwSig ssa.Signature
	// tryTableMetadata accumulates try_table metadata during compilation.
	tryTableMetadata tryTableMetadata
	// pendingEhEntries accumulates, purely per-function (reset in Init;
	// never shared across parallel-compile workers, unlike tryTableMetadata,
	// because the exception side table is organized per-function rather
	// than by a module-global try-table ID), one EhPendingEntry per
	// try_table-with-catch encountered during this function's lowering, in
	// encounter order. See EhPendingEntry.
	pendingEhEntries []EhPendingEntry
	// catchArena and pendingClauseArena hold the function's try_tables' catch clauses, as the control
	// frames and pendingEhEntries see them; clauseSlab holds the module's, as tryTableMetadata keeps them
	// until CopyTryTables copies them out.
	catchArena         []catchClause
	pendingClauseArena []EhPendingClause
	clauseSlab         []nativeapi.CatchClauseInstance
	// localTTM is tryTableMetadata unless WithTryTableMetadata replaces it.
	localTTM localTryTableMetadata

	// Following are reused for the known safe bounds analysis.

	pointers []int
	bounds   [][]knownSafeBoundWithID
	preds    []ssa.BasicBlockID
	// predSeen and predSeenEpoch deduplicate preds; see initializeCurrentBlockKnownBounds.
	predSeen      []uint32
	predSeenEpoch uint32
}

type (
	wrapOf struct {
		gen uint32
		blk ssa.BasicBlockID
		v   ssa.Value
	}

	// knownSafeBound represents a known safe bound for a value.
	knownSafeBound struct {
		// bound is a constant upper bound for the value.
		bound uint64
		// absoluteAddr is the absolute address of the value.
		absoluteAddr ssa.Value
	}
	// knownSafeBoundWithID is a knownSafeBound with the ID of the value.
	knownSafeBoundWithID struct {
		knownSafeBound
		id ssa.ValueID
	}
	knownSafeBoundsAtTheEndOfBlock = nativeapi.VarLength[knownSafeBoundWithID]
)

var knownSafeBoundsAtTheEndOfBlockNil = nativeapi.NewNilVarLength[knownSafeBoundWithID]()

// NewFrontendCompiler returns a frontend Compiler.
func NewFrontendCompiler(m *wasm.Module, ssaBuilder ssa.Builder, offset *nativeapi.ModuleContextOffsetData, listenerOn bool, sourceInfo bool) *Compiler {
	c := &Compiler{
		br:                                bytes.NewReader(nil),
		varLengthKnownSafeBoundWithIDPool: nativeapi.NewVarLengthPool[knownSafeBoundWithID](),
	}
	return c.Reuse(m, ssaBuilder, offset, listenerOn, sourceInfo)
}

// Reuse readies c, which may have compiled another module, to compile m, as NewFrontendCompiler would,
// and returns it. Everything that depends on the module starts over; what c keeps is the memory of its
// per-function scratch, which Init and the lowering empty before each function anyway.
func (c *Compiler) Reuse(m *wasm.Module, ssaBuilder ssa.Builder, offset *nativeapi.ModuleContextOffsetData, listenerOn bool, sourceInfo bool) *Compiler {
	*c = c.scratch()
	c.m, c.ssaBuilder, c.offset = m, ssaBuilder, offset
	c.loopYield = nativeapi.LoopYield
	c.inlineLeaves = true
	c.vecMap = runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64"
	c.unrollLoops = true
	c.sharesDisplacedAddress = runtime.GOARCH == "arm64"
	c.limitsDisplacedAccess = runtime.GOARCH == "amd64"
	c.needSourceOffsetInfo = sourceInfo
	c.localTTM.table, c.clauseSlab = c.localTTM.table[:0], c.clauseSlab[:0]
	c.tryTableMetadata = &c.localTTM
	c.declareSignatures(listenerOn)
	c.declareModuleInvariants()
	return c
}

// Release drops what c holds of the module it compiled, keeping only its scratch memory, so that a
// pooled c does not keep the module alive.
func (c *Compiler) Release() {
	*c = c.scratch()
	clear(c.signatures)
	c.vecPlanner.body, c.vecPlanner.types = nil, nil
	c.br.Reset(nil)
	frames := c.loweringState.controlFrames
	clear(frames[:cap(frames)])
}

// scratch is a Compiler holding nothing but c's per-function scratch, emptied.
func (c *Compiler) scratch() Compiler {
	return Compiler{
		br:                                c.br,
		wasmLocalToVariable:               c.wasmLocalToVariable[:0],
		loweringState:                     c.loweringState,
		knownSafeBounds:                   c.knownSafeBounds,
		knownSafeBoundsSet:                c.knownSafeBoundsSet,
		wideMulTerms:                      c.wideMulTerms[:0],
		inlineLocals:                      c.inlineLocals[:0],
		selfLocals:                        c.selfLocals,
		vecSum:                            c.vecSum.emptied(),
		vecPlanner:                        c.vecPlanner,
		vecLow:                            c.vecLow,
		clamp:                             c.clamp,
		catchArgs:                         c.catchArgs[:0],
		popcountSim:                       c.popcountSim,
		localTypesBuf:                     c.localTypesBuf[:0],
		knownSafeBoundsAtTheEndOfBlocks:   c.knownSafeBoundsAtTheEndOfBlocks[:0],
		varLengthKnownSafeBoundWithIDPool: c.varLengthKnownSafeBoundWithIDPool,
		pendingEhEntries:                  c.pendingEhEntries[:0],
		catchArena:                        c.catchArena[:0],
		clauseSlab:                        c.clauseSlab[:0],
		localTTM:                          localTryTableMetadata{table: c.localTTM.table[:0]},
		pendingClauseArena:                c.pendingClauseArena[:0],
		checkedAdds:                       c.checkedAdds[:0],
		pointers:                          c.pointers[:0],
		bounds:                            c.bounds[:0],
		preds:                             c.preds[:0],
		predSeen:                          c.predSeen,
		predSeenEpoch:                     c.predSeenEpoch,
		exitCheck:                         c.exitCheck,
		sink:                              c.sink.emptied(),
		wraps:                             c.wraps,
		wrapGen:                           c.wrapGen,
		displacedBases:                    c.displacedBases[:0],
		leafKinds:                         c.leafKinds[:0],
		signatures:                        c.signatures,
		sigs:                              c.sigs[:0],
		sigTypes:                          c.sigTypes[:0],
		memoryShared:                      c.memoryShared[:0],
		memoryMaxPages:                    c.memoryMaxPages[:0],
		memoryIndex64:                     c.memoryIndex64[:0],
		tableIndex64:                      c.tableIndex64[:0],
		tableFixedLen:                     c.tableFixedLen[:0],
		memoryMinSizeInBytes:              c.memoryMinSizeInBytes[:0],
		globalVariables:                   c.globalVariables[:0],
		globalVariablesTypes:              c.globalVariablesTypes[:0],
		mutableGlobalVariablesIndexes:     c.mutableGlobalVariablesIndexes[:0],
		memoryBaseVariables:               c.memoryBaseVariables[:0],
		memoryLenVariables:                c.memoryLenVariables[:0],
	}
}

// SetInlineLeaves turns off lowering small callees in place of their calls (see isInlinableLeaf), for
// tests that pin how a call is lowered. It must be called before lowering.
func (c *Compiler) SetInlineLeaves(on bool) { c.inlineLeaves = on }

// SetVecMap turns off vectorizing loops (see lowerVecMap), for tests that pin how a loop is lowered. It must
// be called before lowering.
func (c *Compiler) SetVecMap(on bool) { c.vecMap = on }

// SetUnrollLoops turns off unrolling small loops (see unrollCandidate), for tests that pin how a loop is
// lowered. It must be called before lowering.
func (c *Compiler) SetUnrollLoops(on bool) { c.unrollLoops = on }

// SetSharesDisplacedAddress picks how addresses are shared between accesses through one base (see
// sharesDisplacedAddress), for tests that pin the lowering on every host. It must be called before lowering.
func (c *Compiler) SetSharesDisplacedAddress(on bool) { c.sharesDisplacedAddress = on }

// SetLimitsDisplacedAccess picks how an access at a displacement is bounds checked (see
// limitsDisplacedAccess), for tests that pin the lowering on every host. It must be called before lowering.
func (c *Compiler) SetLimitsDisplacedAccess(on bool) { c.limitsDisplacedAccess = on }

// tryTableMetadata accumulates try_table metadata during compilation.
type tryTableMetadata interface {
	Append(info nativeapi.TryTableInfo) int
	Table() []nativeapi.TryTableInfo
}

// localTryTableMetadata is the single-threaded implementation.
type localTryTableMetadata struct {
	table []nativeapi.TryTableInfo
}

func (t *localTryTableMetadata) Append(info nativeapi.TryTableInfo) int {
	id := len(t.table)
	t.table = append(t.table, info)
	return id
}

func (t *localTryTableMetadata) Table() []nativeapi.TryTableInfo {
	return t.table
}

// SharedTryTableMetadata is the thread-safe implementation for parallel compilation.
type SharedTryTableMetadata struct {
	mu        sync.Mutex
	table     []nativeapi.TryTableInfo
	finalized bool
}

// NewSharedTryTableMetadata creates a new SharedTryTableMetadata.
func NewSharedTryTableMetadata() *SharedTryTableMetadata {
	return &SharedTryTableMetadata{}
}

func (s *SharedTryTableMetadata) Append(info nativeapi.TryTableInfo) int {
	if s.finalized {
		panic("already finalized")
	}
	s.mu.Lock()
	id := len(s.table)
	s.table = append(s.table, info)
	s.mu.Unlock()
	return id
}

func (s *SharedTryTableMetadata) Table() []nativeapi.TryTableInfo {
	s.finalized = true
	return s.table
}

// WithTryTableMetadata replaces the try_table metadata table implementation.
func (c *Compiler) WithTryTableMetadata(t tryTableMetadata) *Compiler {
	c.tryTableMetadata = t
	return c
}

// CopyTryTables returns a copy of tables, which TryTableMetadata returns, that shares no memory with the
// compiler's.
func CopyTryTables(tables []nativeapi.TryTableInfo) []nativeapi.TryTableInfo {
	if len(tables) == 0 {
		return nil
	}
	n := 0
	for _, t := range tables {
		n += len(t.CatchClauses)
	}
	out := slices.Clone(tables)
	clauses := make([]nativeapi.CatchClauseInstance, 0, n)
	for i := range out {
		if len(out[i].CatchClauses) == 0 {
			continue
		}
		at := len(clauses)
		clauses = append(clauses, out[i].CatchClauses...)
		out[i].CatchClauses = clauses[at:len(clauses):len(clauses)]
	}
	return out
}

// TryTableMetadata returns the accumulated try_table metadata, the compiler's until it compiles another
// module.
func (c *Compiler) TryTableMetadata() []nativeapi.TryTableInfo {
	return c.tryTableMetadata.Table()
}

// EhPendingClause is one not-yet-resolved catch clause of an EhPendingEntry:
// the compiled handler block's ID stands in for its executable offset
// (EhClause.LandingPad), which is only known after this function has been
// fully compiled (Lower+RegAlloc+Finalize).
type EhPendingClause struct {
	Kind         byte
	TagIndex     uint32
	HandlerBlkID ssa.BasicBlockID
}

// EhPendingEntry is one not-yet-resolved try_table body range, recorded by
// the frontend while lowering a try_table-with-catch. BodyBlkIDStart is the
// ID of the try body's first block (bodyBlk); BodyBlkIDEnd is the exclusive
// upper bound of every ssa.BasicBlockID allocated while lowering that body
// (including nested constructs and nested try_tables), captured via
// ssa.Builder.BlockIDMax() at the try_table's own `end`. Because the
// frontend allocates a try_table's handler blocks *before* its own bodyBlk
// (see the OpcodeTryTable lowering), [BodyBlkIDStart, BodyBlkIDEnd) never
// contains a handler-block ID, even though those IDs are numerically close.
//
// The engine resolves this, after compiling the function, into one or more
// nativeapi.EhEntry values (one per contiguous run of the body's blocks in
// the final code layout -- see nativeapi.EhEntry's doc comment) using
// backend.Compiler.CompiledBlockOffsets().
type EhPendingEntry struct {
	BodyBlkIDStart, BodyBlkIDEnd ssa.BasicBlockID
	Clauses                      []EhPendingClause
	// TryTableID is the module-local try-table ID assigned via
	// tryTableMetadata.Append for this same try_table, letting the throw
	// path look up NumLocals/ReuseLocals (nativeapi.TryTableInfo) for
	// locals-save-area bookkeeping when unwinding past this try's frame.
	TryTableID int
}

// PendingEhEntries returns the EhPendingEntry values accumulated while
// lowering the function most recently processed by LowerToSSA.
func (c *Compiler) PendingEhEntries() []EhPendingEntry {
	return c.pendingEhEntries
}

func (c *Compiler) declareSignatures(listenerOn bool) {
	m := c.m
	if c.signatures == nil {
		c.signatures = make(map[*wasm.FunctionType]*ssa.Signature, len(m.TypeSection)+2)
	}
	clear(c.signatures)
	// Sized once here: the signatures point into both, so neither may move while they are filled.
	types := 0
	for i := range m.TypeSection {
		types += len(m.TypeSection[i].Params) + 2 + len(m.TypeSection[i].Results)
	}
	c.sigs, c.sigTypes = slices.Grow(c.sigs[:0], len(m.TypeSection)), slices.Grow(c.sigTypes[:0], types)
	if listenerOn {
		c.listenerSignatures = make(map[*wasm.FunctionType][2]*ssa.Signature, len(m.TypeSection))
	}
	for i := range m.TypeSection {
		wasmSig := &m.TypeSection[i]
		var sig ssa.Signature
		sig, c.sigTypes = AppendSignature(c.sigTypes, wasmSig)
		sig.ID = ssa.SignatureID(i)
		c.sigs = append(c.sigs, sig)
		c.signatures[wasmSig] = &c.sigs[i]
		c.ssaBuilder.DeclareSignature(&c.sigs[i])

		if listenerOn {
			beforeSig, afterSig := SignatureForListener(wasmSig)
			beforeSig.ID = ssa.SignatureID(i) + ssa.SignatureID(len(m.TypeSection))
			afterSig.ID = ssa.SignatureID(i) + ssa.SignatureID(len(m.TypeSection))*2
			c.listenerSignatures[wasmSig] = [2]*ssa.Signature{beforeSig, afterSig}
			c.ssaBuilder.DeclareSignature(beforeSig)
			c.ssaBuilder.DeclareSignature(afterSig)
		}
	}

	begin := ssa.SignatureID(len(m.TypeSection))
	if listenerOn {
		begin *= 3
	}
	c.memoryGrowSig = ssa.Signature{
		ID: begin,
		// Takes execution context, the memory index, and the page count to grow by.
		// The page count and result are i64 whatever the memory's index type: a
		// 64-bit memory needs the full width, and narrowing back for a 32-bit one
		// costs two instructions in a block that is about to allocate anyway.
		Params: memoryGrowSigParams,
		// Returns the previous page count.
		Results: memoryGrowSigResults,
	}
	c.ssaBuilder.DeclareSignature(&c.memoryGrowSig)

	c.tableGrowSig = ssa.Signature{
		ID: c.memoryGrowSig.ID + 1,
		// As with memoryGrowSig, the entry count and result are i64 whatever the
		// table's index type.
		Params: tableGrowSigParams,
		// Returns the previous size.
		Results: tableGrowSigResults,
	}
	c.ssaBuilder.DeclareSignature(&c.tableGrowSig)

	c.refFuncSig = ssa.Signature{
		ID:     c.tableGrowSig.ID + 1,
		Params: refFuncSigParams,
		// Returns the function reference.
		Results: refFuncSigResults,
	}
	c.ssaBuilder.DeclareSignature(&c.refFuncSig)

	c.memmoveSig = ssa.Signature{
		ID: c.refFuncSig.ID + 1,
		// dst, src, and the byte count.
		Params: memmoveSigParams,
	}

	c.ssaBuilder.DeclareSignature(&c.memmoveSig)

	c.memoryWait32Sig = ssa.Signature{
		ID: c.memmoveSig.ID + 1,
		// exec context, memory index, timeout, expected, addr
		Params: memoryWait32SigParams,
		// Returns the status.
		Results: memoryWait32SigResults,
	}
	c.ssaBuilder.DeclareSignature(&c.memoryWait32Sig)

	c.memoryWait64Sig = ssa.Signature{
		ID: c.memoryWait32Sig.ID + 1,
		// exec context, memory index, timeout, expected, addr
		Params: memoryWait64SigParams,
		// Returns the status.
		Results: memoryWait64SigResults,
	}
	c.ssaBuilder.DeclareSignature(&c.memoryWait64Sig)

	c.memoryNotifySig = ssa.Signature{
		ID: c.memoryWait64Sig.ID + 1,
		// exec context, memory index, count, addr
		Params: memoryNotifySigParams,
		// Returns the number notified.
		Results: memoryNotifySigResults,
	}
	c.ssaBuilder.DeclareSignature(&c.memoryNotifySig)

	c.throwAllocSig = ssa.Signature{
		ID:      c.memoryNotifySig.ID + 1,
		Params:  throwAllocSigParams,
		Results: throwAllocSigResults,
	}
	c.ssaBuilder.DeclareSignature(&c.throwAllocSig)

	c.throwSig = ssa.Signature{
		ID:      c.throwAllocSig.ID + 1,
		Params:  throwSigParams,
		Results: throwSigResults,
	}
	c.ssaBuilder.DeclareSignature(&c.throwSig)

	c.gcSig = ssa.Signature{
		ID: c.throwSig.ID + 1,
		// exec context, then the mode and five operands of wasm.RunGC.
		Params:  gcSigParams,
		Results: gcSigResults,
	}
	c.ssaBuilder.DeclareSignature(&c.gcSig)

	c.memclrSig = ssa.Signature{
		ID: c.gcSig.ID + 1,
		// ptr and the byte count.
		Params: memclrSigParams,
	}
	c.ssaBuilder.DeclareSignature(&c.memclrSig)
}

// The parameters and results of the signatures declareSignatures declares for every module, shared.
var (
	memoryGrowSigParams    = []ssa.Type{ssa.TypeI64, ssa.TypeI32, ssa.TypeI64}
	memoryGrowSigResults   = []ssa.Type{ssa.TypeI64}
	tableGrowSigParams     = []ssa.Type{ssa.TypeI64 /* exec context */, ssa.TypeI32 /* table index */, ssa.TypeI64 /* num */, ssa.TypeI64 /* ref */}
	tableGrowSigResults    = []ssa.Type{ssa.TypeI64}
	refFuncSigParams       = []ssa.Type{ssa.TypeI64 /* exec context */, ssa.TypeI32 /* func index */}
	refFuncSigResults      = []ssa.Type{ssa.TypeI64}
	memmoveSigParams       = []ssa.Type{ssa.TypeI64, ssa.TypeI64, ssa.TypeI64}
	memoryWait32SigParams  = []ssa.Type{ssa.TypeI64, ssa.TypeI32, ssa.TypeI64, ssa.TypeI32, ssa.TypeI64}
	memoryWait32SigResults = []ssa.Type{ssa.TypeI32}
	memoryWait64SigParams  = []ssa.Type{ssa.TypeI64, ssa.TypeI32, ssa.TypeI64, ssa.TypeI64, ssa.TypeI64}
	memoryWait64SigResults = []ssa.Type{ssa.TypeI32}
	memoryNotifySigParams  = []ssa.Type{ssa.TypeI64, ssa.TypeI32, ssa.TypeI32, ssa.TypeI64}
	memoryNotifySigResults = []ssa.Type{ssa.TypeI32}
	throwAllocSigParams    = []ssa.Type{ssa.TypeI64 /* exec context */, ssa.TypeI64 /* tag index */}
	throwAllocSigResults   = []ssa.Type{ssa.TypeI64 /* exnref */}
	throwSigParams         = []ssa.Type{ssa.TypeI64 /* exec context */, ssa.TypeI64 /* exnref */}
	throwSigResults        = []ssa.Type{}
	gcSigParams            = []ssa.Type{
		ssa.TypeI64, ssa.TypeI64, ssa.TypeI64, ssa.TypeI64, ssa.TypeI64, ssa.TypeI64, ssa.TypeI64,
	}
	gcSigResults    = []ssa.Type{ssa.TypeI64}
	memclrSigParams = []ssa.Type{ssa.TypeI64, ssa.TypeI64}
)

// AppendSignature returns the ssa.Signature of typ, its parameters and results appended to types, which
// it returns grown.
func AppendSignature(types []ssa.Type, typ *wasm.FunctionType) (ssa.Signature, []ssa.Type) {
	begin := len(types)
	// +2 to pass moduleContextPtr and executionContextPtr. See the inline comment LowerToSSA.
	types = append(types, executionContextPtrTyp, moduleContextPtrTyp)
	for _, t := range typ.Params {
		types = append(types, WasmTypeToSSAType(t))
	}
	params := len(types)
	for _, t := range typ.Results {
		types = append(types, WasmTypeToSSAType(t))
	}
	return ssa.Signature{
		Params:       types[begin:params:params],
		Results:      types[params:len(types):len(types)],
		WasmFunction: true,
	}, types
}

// Init initializes the state of frontendCompiler and make it ready for a next function.
func (c *Compiler) Init(idx, typIndex wasm.Index, typ *wasm.FunctionType, localTypes []wasm.ValueType, body []byte, needListener bool, bodyOffsetInCodeSection uint64) {
	c.ssaBuilder.Init(c.signatures[typ])
	c.loweringState.reset()

	c.wasmFunctionTypeIndex = typIndex
	c.wasmLocalFunctionIndex = idx
	c.wasmFunctionTyp = typ
	c.wasmFunctionLocalTypes = localTypes
	c.wasmFunctionBody = body
	c.wasmFunctionBodyOffsetInCodeSection = bodyOffsetInCodeSection
	c.branchHints, c.branchHintAt = nil, 0
	if int(idx) < len(c.m.CodeSection) {
		c.branchHints = c.m.CodeSection[idx].BranchHints
	}
	c.needListener = needListener
	c.osrLoop, c.loopsSeen = -1, 0
	c.selfInlinable = leafUnknown
	c.pendingEhEntries = c.pendingEhEntries[:0]
	c.catchArena, c.pendingClauseArena = c.catchArena[:0], c.pendingClauseArena[:0]
	c.clearSafeBounds()
	c.wrapGen++
	c.displacedBases = c.displacedBases[:0]
	c.checkedAdds = c.checkedAdds[:0]
	c.varLengthKnownSafeBoundWithIDPool.Reset()
	c.knownSafeBoundsAtTheEndOfBlocks = c.knownSafeBoundsAtTheEndOfBlocks[:0]
}

// Note: this assumes 64-bit platform (I believe we won't have 32-bit backend ;)).
const executionContextPtrTyp, moduleContextPtrTyp = ssa.TypeI64, ssa.TypeI64

// LowerToSSA lowers the current function to SSA IR which will be held by ssaBuilder.
//
// After calling this, the caller will be able to access the SSA info in *Compiler.ssaBuilder.
//
// Note that this only does the naive lowering, and do not do any optimization, instead the caller is expected to do so.
func (c *Compiler) LowerToSSA() {
	builder := c.ssaBuilder
	if c.osrLoop >= 0 {
		c.lowerOSREntry()
		return
	}

	// Set up the entry block.
	entryBlock := builder.AllocateBasicBlock()
	builder.SetCurrentBlock(entryBlock)

	// Functions always take two parameters in addition to Wasm-level parameters:
	//
	//  1. executionContextPtr: pointer to the *executionContext in native package.
	//    This will be used to exit the execution in the face of trap, plus used for host function calls.
	//
	// 	2. moduleContextPtr: pointer to the *moduleContextOpaque in native package.
	//	  This will be used to access memory, etc. Also, this will be used during host function calls.
	//
	// Note: it's clear that sometimes a function won't need them. For example,
	//  if the function doesn't trap and doesn't make function call, then
	// 	we might be able to eliminate the parameter. However, if that function
	//	can be called via call_indirect, then we cannot eliminate because the
	//  signature won't match with the expected one.
	// TODO: maybe there's some way to do this optimization without glitches, but so far I have no clue about the feasibility.
	//
	// Note: In Wasmtime or many other runtimes, moduleContextPtr is called "vmContext". Also note that `moduleContextPtr`
	//  is wazy-specific since other runtimes can naturally use the OS-level signal to do this job thanks to the fact that
	//  they can use native stack vs wazy cannot use Go-routine stack and have to use Go-runtime allocated []byte as a stack.
	c.execCtxPtrValue = entryBlock.AddParam(builder, executionContextPtrTyp)
	c.moduleCtxPtrValue = entryBlock.AddParam(builder, moduleContextPtrTyp)
	if nativeapi.SSALoggingEnabled {
		builder.AnnotateValue(c.execCtxPtrValue, "exec_ctx")
		builder.AnnotateValue(c.moduleCtxPtrValue, "module_ctx")
	}

	for i, typ := range c.wasmFunctionTyp.Params {
		st := WasmTypeToSSAType(typ)
		variable := builder.DeclareVariable(st)
		value := entryBlock.AddParam(builder, st)
		builder.DefineVariable(variable, value, entryBlock)
		c.setWasmLocalVariable(wasm.Index(i), variable)
	}
	c.declareWasmLocals()
	c.declareNecessaryVariables()

	c.lowerBody(entryBlock)
}

// SetOSRLoop has LowerToSSA make an OSR entry into the loop-th loop of the function, counted from zero in
// the order loops start in the body, after Init: a function that starts at that loop's header, with the
// locals read from the execution context's OSR buffer, one in each 8 bytes, where the one-pass code
// running the loop left them. The function keeps its signature, but takes nothing from its params.
//
// Loops are numbered as they are written, each once: an unrolled loop holds no other (see notSimple), so
// lowering its body again numbers none twice.
func (c *Compiler) SetOSRLoop(loop int) { c.osrLoop = loop }

// lowerOSREntry lowers the function as an OSR entry: see SetOSRLoop. The entry block reads the locals and,
// once the loop is lowered, jumps to its header; the function's start is a block nothing reaches.
func (c *Compiler) lowerOSREntry() {
	builder := c.ssaBuilder
	entry := builder.AllocateBasicBlock()
	builder.SetCurrentBlock(entry)
	c.execCtxPtrValue = entry.AddParam(builder, executionContextPtrTyp)
	c.moduleCtxPtrValue = entry.AddParam(builder, moduleContextPtrTyp)
	for i, typ := range c.wasmFunctionTyp.Params {
		st := WasmTypeToSSAType(typ)
		entry.AddParam(builder, st)
		c.setWasmLocalVariable(wasm.Index(i), builder.DeclareVariable(st))
	}
	c.declareWasmLocals()
	c.declareNecessaryVariables()

	// The function's start, which nothing reaches, has the same locals: the code ahead of the loop is
	// lowered, and its blocks dropped, but its reads must find something.
	start := builder.AllocateBasicBlock()
	buf := builder.AllocateInstruction().
		AsLoad(c.execCtxPtrValue, nativeapi.ExecutionContextOffsetOSRBuffer.U32(), ssa.TypeI64).
		Insert(builder).Return()
	for i, typ := range append(c.wasmFunctionTyp.Params[:len(c.wasmFunctionTyp.Params):len(c.wasmFunctionTyp.Params)], c.wasmFunctionLocalTypes...) {
		v := builder.AllocateInstruction().AsLoad(buf, uint32(8*i), WasmTypeToSSAType(typ)).Insert(builder).Return()
		builder.DefineVariable(c.localVariable(wasm.Index(i)), v, entry)
		builder.DefineVariable(c.localVariable(wasm.Index(i)), v, start)
	}
	c.loadMemories()
	builder.Seal(entry)
	c.osrEntry = entry

	builder.SetCurrentBlock(start)
	c.lowerBody(start)
}

// localVariable returns the SSA variable for the given Wasm local index.
func (c *Compiler) localVariable(index wasm.Index) ssa.Variable {
	return c.wasmLocalToVariable[index]
}

func (c *Compiler) setWasmLocalVariable(index wasm.Index, variable ssa.Variable) {
	idx := int(index)
	if idx >= len(c.wasmLocalToVariable) {
		c.wasmLocalToVariable = append(c.wasmLocalToVariable, make([]ssa.Variable, idx+1-len(c.wasmLocalToVariable))...)
	}
	c.wasmLocalToVariable[idx] = variable
}

// declareWasmLocals declares the SSA variables for the Wasm locals.
func (c *Compiler) declareWasmLocals() {
	localCount := wasm.Index(len(c.wasmFunctionTyp.Params))
	for i, typ := range c.wasmFunctionLocalTypes {
		st := WasmTypeToSSAType(typ)
		variable := c.ssaBuilder.DeclareVariable(st)
		c.setWasmLocalVariable(wasm.Index(i)+localCount, variable)
		c.ssaBuilder.InsertZeroValue(st)
	}
}

// declareModuleInvariants derives everything about the module's memory, table
// and global index spaces that does not depend on which function is being
// lowered. It runs once per module; declareNecessaryVariables then only has to
// hand out one fresh ssa.Variable per entry per function.
func (c *Compiler) declareModuleInvariants() {
	memoryCount := int(c.m.ImportMemoryCount) + len(c.m.MemorySection)
	c.needMemory = memoryCount > 0
	c.multiMemory = memoryCount > 1

	addMemory := func(mem *wasm.Memory) {
		c.memoryShared = append(c.memoryShared, mem.IsShared)
		c.memoryMaxPages = append(c.memoryMaxPages, mem.Max)
		c.memoryIndex64 = append(c.memoryIndex64, mem.IsMemory64)
		c.anyMemory64 = c.anyMemory64 || mem.IsMemory64
		// MemoryPagesToBytesNum rather than a plain shift: a 64-bit memory may
		// declare up to 2^48 pages, which is exactly 2^64 bytes. At that one
		// point the conversion saturates, and a saturated value is not a lower
		// bound on anything, so record no static minimum instead -- the
		// elisions that consult it then simply do not fire. Such a module
		// cannot be instantiated anyway (see Store.memoryLimitPages), so this
		// only keeps the invariant those elisions rely on unconditionally true.
		minSizeInBytes := wasm.MemoryPagesToBytesNum(mem.Min)
		if minSizeInBytes == math.MaxUint64 {
			minSizeInBytes = 0
		}
		c.memoryMinSizeInBytes = append(c.memoryMinSizeInBytes, minSizeInBytes)
	}
	for _, imp := range c.m.ImportSection {
		if imp.Type != wasm.ExternTypeMemory {
			continue
		}
		// The import's minimum is a type constraint on the provided
		// memory, so it is a valid static lower bound as well.
		addMemory(imp.DescMem)
	}
	for i := range c.m.MemorySection {
		addMemory(&c.m.MemorySection[i])
	}

	addTable := func(t *wasm.Table) {
		c.tableIndex64 = append(c.tableIndex64, t.IsTable64)
		c.anyTable64 = c.anyTable64 || t.IsTable64
		fixed := int64(-1)
		if t.Max != nil && *t.Max == t.Min && t.Min <= math.MaxUint32 {
			fixed = int64(t.Min)
		}
		c.tableFixedLen = append(c.tableFixedLen, fixed)
	}
	for i := range c.m.ImportSection {
		if imp := &c.m.ImportSection[i]; imp.Type == wasm.ExternTypeTable {
			addTable(&imp.DescTable)
		}
	}
	for i := range c.m.TableSection {
		addTable(&c.m.TableSection[i])
	}

	for _, imp := range c.m.ImportSection {
		if imp.Type == wasm.ExternTypeGlobal {
			desc := imp.DescGlobal
			c.declareWasmGlobal(desc.ValType, desc.Mutable)
		}
	}
	for _, g := range c.m.GlobalSection {
		desc := g.Type
		c.declareWasmGlobal(desc.ValType, desc.Mutable)
	}

	// declaresSubtypes reports whether any type in the module takes part in a
	// declared subtype relation, which is what makes call_indirect's type check
	// more than an equality.
	for i := range c.m.TypeSection {
		if c.m.TypeSection[i].HasSupertype || c.m.TypeSection[i].Extensible {
			c.declaresSubtypes = true
			break
		}
	}

	// TODO: add tables.
}

func (c *Compiler) declareWasmGlobal(typ wasm.ValueType, mutable bool) {
	index := wasm.Index(len(c.globalVariablesTypes))
	c.globalVariablesTypes = append(c.globalVariablesTypes, WasmTypeToSSAType(typ))
	if mutable {
		c.mutableGlobalVariablesIndexes = append(c.mutableGlobalVariablesIndexes, index)
	}
}

// declareNecessaryVariables hands out this function's ssa.Variable for each
// memory base/length and each global. Those are per function -- the builder's
// variable numbering restarts with every one -- but everything they are indexed
// by is not; see declareModuleInvariants.
func (c *Compiler) declareNecessaryVariables() {
	builder := c.ssaBuilder
	c.memoryBaseVariables = c.memoryBaseVariables[:0]
	c.memoryLenVariables = c.memoryLenVariables[:0]
	for range c.memoryShared {
		c.memoryBaseVariables = append(c.memoryBaseVariables, builder.DeclareVariable(ssa.TypeI64))
		c.memoryLenVariables = append(c.memoryLenVariables, builder.DeclareVariable(ssa.TypeI64))
	}

	c.globalVariables = c.globalVariables[:0]
	for _, typ := range c.globalVariablesTypes {
		c.globalVariables = append(c.globalVariables, builder.DeclareVariable(typ))
	}
}

// WasmTypeToSSAType converts wasm.ValueType to ssa.Type.
func WasmTypeToSSAType(vt wasm.ValueType) ssa.Type {
	switch vt {
	case wasm.ValueTypeI32:
		return ssa.TypeI32
	case wasm.ValueTypeI64,
		// externref, funcref, and exnref are represented as I64 since we only support 64-bit platforms.
		wasm.ValueTypeExternref, wasm.ValueTypeFuncref,
		wasm.ValueTypeExnref:
		return ssa.TypeI64
	case wasm.ValueTypeF32:
		return ssa.TypeF32
	case wasm.ValueTypeF64:
		return ssa.TypeF64
	case wasm.ValueTypeV128:
		return ssa.TypeV128
	default:
		// Concrete ref types (ref $t) have variable bit patterns.
		if vt.IsRef() {
			return ssa.TypeI64
		}
		panic("TODO: " + wasm.ValueTypeName(vt))
	}
}

// addBlockParamsFromWasmTypes adds the block parameters to the given block.
func (c *Compiler) addBlockParamsFromWasmTypes(tps []wasm.ValueType, blk ssa.BasicBlock) {
	for _, typ := range tps {
		st := WasmTypeToSSAType(typ)
		blk.AddParam(c.ssaBuilder, st)
	}
}

// formatBuilder outputs the constructed SSA function as a string with a source information.
func (c *Compiler) formatBuilder() string {
	return c.ssaBuilder.Format()
}

// SignatureForListener returns the signatures for the listener functions.
func SignatureForListener(wasmSig *wasm.FunctionType) (*ssa.Signature, *ssa.Signature) {
	beforeSig := &ssa.Signature{}
	beforeSig.Params = make([]ssa.Type, len(wasmSig.Params)+2)
	beforeSig.Params[0] = ssa.TypeI64 // Execution context.
	beforeSig.Params[1] = ssa.TypeI32 // Function index.
	for i, p := range wasmSig.Params {
		beforeSig.Params[i+2] = WasmTypeToSSAType(p)
	}
	afterSig := &ssa.Signature{}
	afterSig.Params = make([]ssa.Type, len(wasmSig.Results)+2)
	afterSig.Params[0] = ssa.TypeI64 // Execution context.
	afterSig.Params[1] = ssa.TypeI32 // Function index.
	for i, p := range wasmSig.Results {
		afterSig.Params[i+2] = WasmTypeToSSAType(p)
	}
	return beforeSig, afterSig
}

// isBoundSafe returns true if the given value is known to be safe to access up to the given bound.
func (c *Compiler) getKnownSafeBound(v ssa.ValueID) *knownSafeBound {
	if int(v) >= len(c.knownSafeBounds) {
		return nil
	}
	return &c.knownSafeBounds[v]
}

// recordKnownSafeBound records the given safe bound for the given value.
func (c *Compiler) recordKnownSafeBound(v ssa.ValueID, safeBound uint64, absoluteAddr ssa.Value) {
	if int(v) >= len(c.knownSafeBounds) {
		c.knownSafeBounds = append(c.knownSafeBounds, make([]knownSafeBound, v+1)...)
	}

	if exiting := c.knownSafeBounds[v]; exiting.bound == 0 {
		c.knownSafeBounds[v] = knownSafeBound{
			bound:        safeBound,
			absoluteAddr: absoluteAddr,
		}
		c.knownSafeBoundsSet = append(c.knownSafeBoundsSet, v)
	} else if safeBound > exiting.bound {
		c.knownSafeBounds[v].bound = safeBound
	}
}

// checkedAdd is an address y = x + j, for a constant j, that was checked: see Compiler.checkedAdds.
type checkedAdd struct {
	x ssa.ValueID
	j uint64
	y ssa.Value
}

// clearSafeBounds clears the known safe bounds.
func (c *Compiler) clearSafeBounds() {
	for _, v := range c.knownSafeBoundsSet {
		ptr := &c.knownSafeBounds[v]
		ptr.bound = 0
		ptr.absoluteAddr = ssa.ValueInvalid
	}
	c.knownSafeBoundsSet = c.knownSafeBoundsSet[:0]
}

// resetAbsoluteAddressInSafeBounds resets the absolute addresses recorded in the known safe bounds.
func (c *Compiler) resetAbsoluteAddressInSafeBounds() {
	for _, v := range c.knownSafeBoundsSet {
		ptr := &c.knownSafeBounds[v]
		ptr.absoluteAddr = ssa.ValueInvalid
	}
}

func (k *knownSafeBound) valid() bool {
	return k != nil && k.bound > 0
}

func (c *Compiler) allocateVarLengthValues(_cap int, vs ...ssa.Value) ssa.Values {
	builder := c.ssaBuilder
	pool := builder.VarLengthPool()
	args := pool.Allocate(_cap)
	args = args.Append(pool, vs...)
	return args
}

func (c *Compiler) finalizeKnownSafeBoundsAtTheEndOfBlock(bID ssa.BasicBlockID) {
	_bID := int(bID)
	if l := len(c.knownSafeBoundsAtTheEndOfBlocks); _bID >= l {
		c.knownSafeBoundsAtTheEndOfBlocks = append(c.knownSafeBoundsAtTheEndOfBlocks,
			make([]knownSafeBoundsAtTheEndOfBlock, _bID+1-len(c.knownSafeBoundsAtTheEndOfBlocks))...)
		for i := l; i < len(c.knownSafeBoundsAtTheEndOfBlocks); i++ {
			c.knownSafeBoundsAtTheEndOfBlocks[i] = knownSafeBoundsAtTheEndOfBlockNil
		}
	}
	p := &c.varLengthKnownSafeBoundWithIDPool
	size := len(c.knownSafeBoundsSet)
	allocated := c.varLengthKnownSafeBoundWithIDPool.Allocate(size)
	// Sort the known safe bounds by the value ID so that we can use the intersection algorithm in initializeCurrentBlockKnownBounds.
	sortSSAValueIDs(c.knownSafeBoundsSet)
	for _, vID := range c.knownSafeBoundsSet {
		kb := c.knownSafeBounds[vID]
		allocated = allocated.Append(p, knownSafeBoundWithID{
			knownSafeBound: kb,
			id:             vID,
		})
	}
	c.knownSafeBoundsAtTheEndOfBlocks[bID] = allocated
	c.clearSafeBounds()
}

// syncKnownSafeBounds moves the known safe bounds to the current block if lowering has left the one they
// describe: what held at that one's end is kept for its successors, and the current block starts with
// what holds at the end of all of its predecessors. It is due after every instruction lowered, those of
// an inlined body included, since a bound proven on one path must not reach a block another path enters.
func (c *Compiler) syncKnownSafeBounds() {
	if c.ssaBuilder.CurrentBlock() != c.boundsBlk {
		c.finalizeKnownSafeBoundsAtTheEndOfBlock(c.boundsBlk.ID())
		c.initializeCurrentBlockKnownBounds()
	}
}

func (c *Compiler) initializeCurrentBlockKnownBounds() {
	currentBlk := c.ssaBuilder.CurrentBlock()
	c.boundsBlk = currentBlk
	c.preds = c.preds[:0]
	c.predSeenEpoch++
	if c.predSeenEpoch == 0 {
		clear(c.predSeen)
		c.predSeenEpoch = 1
	}
	for i := range currentBlk.Preds() {
		// A preemption check's slow path only yields to Go, which changes neither the
		// memory nor its size: it knows what the block it came from knows.
		pred := currentBlk.Pred(i)
		if root := pred.Root(); root != nil && root.Opcode() == ssa.OpcodeYield && pred.Preds() == 1 {
			pred = pred.Pred(0)
		}
		// A br_table can give a block thousands of predecessors, so duplicates are found by
		// stamping block IDs rather than by searching c.preds.
		if id := int(pred.ID()); id >= len(c.predSeen) {
			c.predSeen = append(c.predSeen, make([]uint32, id+1-len(c.predSeen))...)
		}
		if c.predSeen[pred.ID()] != c.predSeenEpoch {
			c.predSeen[pred.ID()] = c.predSeenEpoch
			c.preds = append(c.preds, pred.ID())
		}
	}
	switch preds := len(c.preds); preds {
	case 0:
	case 1:
		pred := c.preds[0]
		for _, kb := range c.getKnownSafeBoundsAtTheEndOfBlocks(pred).View() {
			// Unless the block is sealed, we cannot assume the absolute address is valid:
			// later we might add another predecessor that has no visibility of that value.
			addr := ssa.ValueInvalid
			if currentBlk.Sealed() {
				addr = kb.absoluteAddr
			}
			c.recordKnownSafeBound(kb.id, kb.bound, addr)
		}
	default:
		c.pointers = c.pointers[:0]
		c.bounds = c.bounds[:0]
		for _, pred := range c.preds {
			c.bounds = append(c.bounds, c.getKnownSafeBoundsAtTheEndOfBlocks(pred).View())
			c.pointers = append(c.pointers, 0)
		}

		// If there are multiple predecessors, we need to find the intersection of the known safe bounds.

	outer:
		for {
			smallestID := ssa.ValueID(math.MaxUint32)
			for i, ptr := range c.pointers {
				if ptr >= len(c.bounds[i]) {
					break outer
				}
				cb := &c.bounds[i][ptr]
				if id := cb.id; id < smallestID {
					smallestID = cb.id
				}
			}

			// Check if current elements are the same across all lists.
			same := true
			minBound := uint64(math.MaxUint64)
			for i := 0; i < preds; i++ {
				cb := &c.bounds[i][c.pointers[i]]
				if cb.id != smallestID {
					same = false
				} else {
					if cb.bound < minBound {
						minBound = cb.bound
					}
					c.pointers[i]++
				}
			}

			if same { // All elements are the same.
				// Absolute address cannot be used in the intersection since the value might be only defined in one of the predecessors.
				c.recordKnownSafeBound(smallestID, minBound, ssa.ValueInvalid)
			}
		}
	}
}

func (c *Compiler) getKnownSafeBoundsAtTheEndOfBlocks(id ssa.BasicBlockID) knownSafeBoundsAtTheEndOfBlock {
	if int(id) >= len(c.knownSafeBoundsAtTheEndOfBlocks) {
		return knownSafeBoundsAtTheEndOfBlockNil
	}
	return c.knownSafeBoundsAtTheEndOfBlocks[id]
}
