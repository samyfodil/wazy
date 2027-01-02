package wazy

import (
	"encoding/hex"
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestInstantiate_OutOfBoundsActiveElementSegment(t *testing.T) {
	// Module with table of size 4, active element segment 0 at out-of-bounds offset 9,
	// and active element segment 1 at offset 0.
	wasmBytes, err := hex.DecodeString("0061736d010000000105016000017f03030200000404017000040707010372756e0001090d020041090b01000041000b01000a0e020400412a0b070041001100000b")
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		cfg  RuntimeConfig
	}{
		{name: "interpreter-v2", cfg: NewRuntimeConfigInterpreter().WithCoreFeatures(api.CoreFeaturesV2)},
		{name: "interpreter-v3", cfg: NewRuntimeConfigInterpreter().WithCoreFeatures(api.CoreFeaturesV3)},
		{name: "compiler-v2", cfg: NewRuntimeConfigCompiler().WithCoreFeatures(api.CoreFeaturesV2)},
		{name: "compiler-v3", cfg: NewRuntimeConfigCompiler().WithCoreFeatures(api.CoreFeaturesV3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRuntimeWithConfig(testCtx, tc.cfg)
			defer r.Close(testCtx)

			_, err := r.Instantiate(testCtx, wasmBytes)
			require.Error(t, err)
			require.Contains(t, err.Error(), "out of bounds table access")
		})
	}
}
