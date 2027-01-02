package wazy_test

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestInstantiateOversizedArrayInConstExprReturnsError(t *testing.T) {
	ctx := context.Background()
	b, err := hex.DecodeString("0061736d010000000104015e7800060a01640000417ffb07000b000b046e616d65040401000161")
	require.NoError(t, err)

	for _, cfg := range []wazy.RuntimeConfig{
		wazy.NewRuntimeConfigCompiler().WithCoreFeatures(api.CoreFeaturesV3),
		wazy.NewRuntimeConfigInterpreter().WithCoreFeatures(api.CoreFeaturesV3),
	} {
		r := wazy.NewRuntimeWithConfig(ctx, cfg)
		compiled, err := r.CompileModule(ctx, b)
		require.NoError(t, err)
		_, err = r.InstantiateModule(ctx, compiled, wazy.NewModuleConfig())
		require.Error(t, err)
		require.Contains(t, err.Error(), "out of bounds array access")
		require.NoError(t, r.Close(ctx))
	}
}
