package backend

import (
	"bytes"
	"context"
	"testing"

	"github.com/samyfodil/wazy/internal/engine/native/backend/regalloc"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestCompiler_lowerBlockArguments(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(builder ssa.Builder) (c *compiler, args []ssa.Value, succ ssa.BasicBlock, verify func(t *testing.T))
	}{
		{
			name: "all consts",
			setup: func(builder ssa.Builder) (*compiler, []ssa.Value, ssa.BasicBlock, func(t *testing.T)) {
				entryBlk := builder.AllocateBasicBlock()
				builder.SetCurrentBlock(entryBlk)
				i1 := builder.AllocateInstruction()
				i1.AsIconst32(1)
				i2 := builder.AllocateInstruction()
				i2.AsIconst64(2)
				f1 := builder.AllocateInstruction()
				f1.AsF32const(3.0)
				f2 := builder.AllocateInstruction()
				f2.AsF64const(4.0)

				builder.InsertInstruction(i1)
				builder.InsertInstruction(i2)
				builder.InsertInstruction(f1)
				builder.InsertInstruction(f2)

				succ := builder.AllocateBasicBlock()
				succ.AddParam(builder, ssa.TypeI32)
				succ.AddParam(builder, ssa.TypeI64)
				succ.AddParam(builder, ssa.TypeF32)
				succ.AddParam(builder, ssa.TypeF64)

				var insertedConstInstructions []struct {
					instr  *ssa.Instruction
					target regalloc.VReg
				}
				m := &mockMachine{
					insertLoadConstant: func(instr *ssa.Instruction, vr regalloc.VReg) {
						insertedConstInstructions = append(insertedConstInstructions, struct {
							instr  *ssa.Instruction
							target regalloc.VReg
						}{instr: instr, target: vr})
					},
					argResultInts: []regalloc.RealReg{regalloc.RealReg(0), regalloc.RealReg(1)},
					argResultFloats: []regalloc.RealReg{
						regalloc.RealReg(2), regalloc.RealReg(3), regalloc.RealReg(4), regalloc.RealReg(5),
					},
				}

				c := newCompiler(context.Background(), m, builder)
				c.ssaValueToVRegs = []regalloc.VReg{0, 1, 2, 3, 4, 5, 6, 7}
				return c, []ssa.Value{i1.Return(), i2.Return(), f1.Return(), f2.Return()}, succ, func(t *testing.T) {
					require.Equal(t, 4, len(insertedConstInstructions))
					require.Equal(t, i1, insertedConstInstructions[0].instr)
					require.Equal(t, regalloc.VReg(4), insertedConstInstructions[0].target)
					require.Equal(t, i2, insertedConstInstructions[1].instr)
					require.Equal(t, regalloc.VReg(5), insertedConstInstructions[1].target)
					require.Equal(t, f1, insertedConstInstructions[2].instr)
					require.Equal(t, regalloc.VReg(6), insertedConstInstructions[2].target)
					require.Equal(t, f2, insertedConstInstructions[3].instr)
					require.Equal(t, regalloc.VReg(7), insertedConstInstructions[3].target)
				}
			},
		},
		{
			name: "overlap",
			setup: func(builder ssa.Builder) (*compiler, []ssa.Value, ssa.BasicBlock, func(t *testing.T)) {
				blk := builder.AllocateBasicBlock()
				v1 := blk.AddParam(builder, ssa.TypeI32)
				v2 := blk.AddParam(builder, ssa.TypeI32)
				v3 := blk.AddParam(builder, ssa.TypeF32)

				var insertMoves []struct{ src, dst regalloc.VReg }
				m := &mockMachine{insertMove: func(dst, src regalloc.VReg) {
					insertMoves = append(insertMoves, struct{ src, dst regalloc.VReg }{src: src, dst: dst})
				}}
				c := newCompiler(context.Background(), m, builder)
				c.ssaValueToVRegs = []regalloc.VReg{0, 1, 2, 3}
				c.nextVRegID = 100 // Temporary reg should start with 100.
				return c, []ssa.Value{v2, v1, v3 /* Swaps v1, v2 and pass v3 as-is. */}, blk, func(t *testing.T) {
					// The swap moves one value aside, and v3, passed to itself, moves last.
					requireMoves(t, insertMoves, [][2]regalloc.VRegID{{0, 100}, {1, 0}, {100, 1}, {2, 2}})
				}
			},
		},
		{
			name: "chain",
			setup: func(builder ssa.Builder) (*compiler, []ssa.Value, ssa.BasicBlock, func(t *testing.T)) {
				blk := builder.AllocateBasicBlock()
				builder.SetCurrentBlock(blk)
				v1 := blk.AddParam(builder, ssa.TypeI64)
				v2 := blk.AddParam(builder, ssa.TypeI64)
				v3 := blk.AddParam(builder, ssa.TypeI64)
				add := builder.AllocateInstruction()
				add.AsIadd(v1, v1)
				builder.InsertInstruction(add)

				var insertMoves []struct{ src, dst regalloc.VReg }
				m := &mockMachine{insertMove: func(dst, src regalloc.VReg) {
					insertMoves = append(insertMoves, struct{ src, dst regalloc.VReg }{src: src, dst: dst})
				}}
				c := newCompiler(context.Background(), m, builder)
				c.ssaValueToVRegs = []regalloc.VReg{0, 1, 2, 3}
				c.nextVRegID = 100
				return c, []ssa.Value{v2, v3, add.Return()}, blk, func(t *testing.T) {
					// Each value is read before it is overwritten, so nothing moves aside.
					requireMoves(t, insertMoves, [][2]regalloc.VRegID{{1, 0}, {2, 1}, {3, 2}})
				}
			},
		},
		{
			name: "one value to two",
			setup: func(builder ssa.Builder) (*compiler, []ssa.Value, ssa.BasicBlock, func(t *testing.T)) {
				blk := builder.AllocateBasicBlock()
				v1 := blk.AddParam(builder, ssa.TypeI64)
				blk.AddParam(builder, ssa.TypeI64)
				v3 := blk.AddParam(builder, ssa.TypeI64)

				var insertMoves []struct{ src, dst regalloc.VReg }
				m := &mockMachine{insertMove: func(dst, src regalloc.VReg) {
					insertMoves = append(insertMoves, struct{ src, dst regalloc.VReg }{src: src, dst: dst})
				}}
				c := newCompiler(context.Background(), m, builder)
				c.ssaValueToVRegs = []regalloc.VReg{0, 1, 2}
				c.nextVRegID = 100
				return c, []ssa.Value{v3, v1, v1}, blk, func(t *testing.T) {
					// v1 goes to v2 at once; v1 and v3 swap, so v1 moves aside first.
					requireMoves(t, insertMoves, [][2]regalloc.VRegID{{0, 1}, {0, 100}, {2, 0}, {100, 2}})
				}
			},
		},
		{
			name: "no overlap",
			setup: func(builder ssa.Builder) (*compiler, []ssa.Value, ssa.BasicBlock, func(t *testing.T)) {
				blk := builder.AllocateBasicBlock()
				builder.SetCurrentBlock(blk)
				i32 := blk.AddParam(builder, ssa.TypeI32)
				add := builder.AllocateInstruction()
				add.AsIadd(i32, i32)
				builder.InsertInstruction(add)

				var insertMoves []struct{ src, dst regalloc.VReg }
				m := &mockMachine{insertMove: func(dst, src regalloc.VReg) {
					insertMoves = append(insertMoves, struct{ src, dst regalloc.VReg }{src: src, dst: dst})
				}}
				c := newCompiler(context.Background(), m, builder)
				c.ssaValueToVRegs = []regalloc.VReg{0, 1}
				return c, []ssa.Value{add.Return()}, blk, func(t *testing.T) {
					require.Equal(t, 1, len(insertMoves))
					require.Equal(t, regalloc.VRegID(1), insertMoves[0].src.ID())
					require.Equal(t, regalloc.VRegID(0), insertMoves[0].dst.ID())
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := ssa.NewBuilder()
			c, args, succ, verify := tc.setup(builder)
			c.lowerBlockArguments(args, succ)
			verify(t)
		})
	}
}

// TestCompiler_InitModule checks that InitModule drops the ABI cache. The cache is keyed by
// ssa.SignatureID, and every module reassigns those IDs from zero, so a Compiler carried over
// to a second module would otherwise lower its calls with the previous module's ABI.
func TestCompiler_InitModule(t *testing.T) {
	m := &mockMachine{
		argResultInts:   []regalloc.RealReg{regalloc.RealReg(0), regalloc.RealReg(1)},
		argResultFloats: []regalloc.RealReg{regalloc.RealReg(2), regalloc.RealReg(3)},
	}
	c := newCompiler(context.Background(), m, ssa.NewBuilder())

	first := &ssa.Signature{Params: []ssa.Type{ssa.TypeI32}}
	second := &ssa.Signature{Params: []ssa.Type{ssa.TypeF64, ssa.TypeF64}, Results: []ssa.Type{ssa.TypeI64}}

	abi := c.GetFunctionABI(first)
	require.Equal(t, 1, len(abi.Args))
	require.Equal(t, 0, len(abi.Rets))

	// Within a module the same ID always means the same signature, so the cached entry wins.
	abi = c.GetFunctionABI(second)
	require.Equal(t, 1, len(abi.Args))

	c.InitModule()
	abi = c.GetFunctionABI(second)
	require.Equal(t, 2, len(abi.Args))
	require.Equal(t, 1, len(abi.Rets))
	require.Equal(t, ssa.TypeF64, abi.Args[0].Type)
}

func TestCompiler_TakeBuf(t *testing.T) {
	c := newCompiler(context.Background(), &mockMachine{}, ssa.NewBuilder())
	emit := func(n int, b byte) []byte {
		c.buf = c.buf[:0] // As Init does.
		for range n {
			c.EmitByte(b)
		}
		return c.TakeBuf()
	}

	first := emit(10, 1)
	second := emit(20, 2)
	require.Equal(t, bytes.Repeat([]byte{1}, 10), first)
	require.Equal(t, bytes.Repeat([]byte{2}, 20), second)
	// Both come from the same chunk, and appending to one does not write over the other.
	require.Equal(t, &c.bodies[0], &first[0])
	require.Equal(t, 10, cap(first))
	first = append(first, 9)
	require.Equal(t, bytes.Repeat([]byte{2}, 20), second)

	// A large body has an allocation of its own, which the compiler does not keep.
	large := emit(bodiesChunk/4+1, 3)
	require.Equal(t, bytes.Repeat([]byte{3}, bodiesChunk/4+1), large)
	require.Equal(t, 30, len(c.bodies))

	// A chunk that runs out is replaced, leaving what it holds as it was.
	var taken [][]byte
	for i := range 2 * bodiesChunk / (bodiesChunk / 4) {
		taken = append(taken, emit(bodiesChunk/4, byte(i)))
	}
	for i, b := range taken {
		require.Equal(t, bytes.Repeat([]byte{byte(i)}, bodiesChunk/4), b)
	}
	require.Equal(t, bytes.Repeat([]byte{1}, 10), first[:10])
}

func requireMoves(t *testing.T, moves []struct{ src, dst regalloc.VReg }, want [][2]regalloc.VRegID) {
	t.Helper()
	got := make([][2]regalloc.VRegID, len(moves))
	for i, m := range moves {
		got[i] = [2]regalloc.VRegID{m.src.ID(), m.dst.ID()}
	}
	require.Equal(t, want, got)
}
