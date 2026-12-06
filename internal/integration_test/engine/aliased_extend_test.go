package adhoc

import (
	"context"
	_ "embed"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
)

//go:embed testdata/aliased_extend.wasm
var aliasedExtendWasm []byte

// TestAliasedExtend runs a loop that carries an i64 shift of a zero-extended i32 against the
// interpreter. The backend gives the extend its operand's register; the register was typed i32, so
// the shift's temporary copy of it was too, and amd64 moved that copy with a 32-bit move, dropping
// the bits shifted past 32.
func TestAliasedExtend(t *testing.T) {
	if !platform.CompilerSupported() {
		t.Skip()
	}
	ctx := context.Background()
	var got [2][]uint64
	for i, config := range []wazy.RuntimeConfig{
		// The optimizer's register allocation is what this checks: no tiering, which starts with the fast compiler's.
		wazy.NewRuntimeConfigCompiler().WithTiering(false),
		wazy.NewRuntimeConfigInterpreter(),
	} {
		r := wazy.NewRuntimeWithConfig(ctx, config)
		defer r.Close(ctx)
		m, err := r.Instantiate(ctx, aliasedExtendWasm)
		require.NoError(t, err)
		for _, args := range [][]uint64{
			{37, 0x9e3779b97f4a7c15, 0x7fff1234},
			{100, 1, 2},
			{1000, ^uint64(0), api.EncodeI32(-1)},
		} {
			res, err := m.ExportedFunction("f").Call(ctx, args...)
			require.NoError(t, err)
			got[i] = append(got[i], res...)
		}
	}
	require.Equal(t, got[1], got[0])
}
