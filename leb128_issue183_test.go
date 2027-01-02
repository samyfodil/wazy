package wazy_test

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestSignedLEB128RejectsExtraTopBitInModules(t *testing.T) {
	ctx := context.Background()
	for _, cfg := range []wazy.RuntimeConfig{
		wazy.NewRuntimeConfigCompiler().WithCoreFeatures(api.CoreFeaturesV3),
		wazy.NewRuntimeConfigInterpreter().WithCoreFeatures(api.CoreFeaturesV3),
	} {
		r := wazy.NewRuntimeWithConfig(ctx, cfg)
		for _, modHex := range []string{
			"0061736d01000000060a017f0041ffffffff3f0b",
			"0061736d01000000060a017f0041ffffffff470b",
			"0061736d01000000060f017e0042ffffffffffffffffff3f0b",
		} {
			b, err := hex.DecodeString(modHex)
			require.NoError(t, err)
			_, err = r.Instantiate(ctx, b)
			require.Error(t, err)
		}
		require.NoError(t, r.Close(ctx))
	}
}
