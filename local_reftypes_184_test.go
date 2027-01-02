package wazy_test

import (
	"context"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestAbbreviatedGCRefTypesInLocals(t *testing.T) {
	ctx := context.Background()
	// Abbreviated GC heap types: arrayref(0x6a), structref(0x6b), i31ref(0x6c), eqref(0x6d),
	// anyref(0x6e), nullexnref(0x74), nullref(0x71), nullexternref(0x72), nullfuncref(0x73).
	abbrevs := []byte{0x6a, 0x6b, 0x6c, 0x6d, 0x6e, 0x71, 0x72, 0x73, 0x74}

	buildMod := func(localType byte) []byte {
		return []byte{
			0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
			0x01, 0x04, 0x01, 0x60, 0x00, 0x00, // type 0: () -> ()
			0x03, 0x02, 0x01, 0x00, // func 0 uses type 0
			0x0a, 0x06, 0x01, 0x04, 0x01, 0x01, localType, 0x0b, // code: 1 local of localType, end
		}
	}

	for _, cfg := range []wazy.RuntimeConfig{
		wazy.NewRuntimeConfigCompiler().WithCoreFeatures(api.CoreFeaturesV3),
		wazy.NewRuntimeConfigInterpreter().WithCoreFeatures(api.CoreFeaturesV3),
	} {
		r := wazy.NewRuntimeWithConfig(ctx, cfg)
		for _, lt := range abbrevs {
			m, err := r.Instantiate(ctx, buildMod(lt))
			require.NoError(t, err)
			require.NoError(t, m.Close(ctx))
		}
		require.NoError(t, r.Close(ctx))
	}

	// Without CoreFeatureGC enabled, abbreviated GC local types must still be rejected.
	rV2 := wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfigInterpreter().WithCoreFeatures(api.CoreFeaturesV2))
	_, err := rV2.Instantiate(ctx, buildMod(0x6a))
	require.Error(t, err)
	require.NoError(t, rV2.Close(ctx))
}
