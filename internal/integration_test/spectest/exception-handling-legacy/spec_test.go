package spectest

import (
	"context"
	"embed"
	"math"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/integration_test/spectest"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/upstream"
)

//go:embed all:testdata
var testcases embed.FS

const enabledFeatures = api.CoreFeaturesV2 | api.CoreFeatureExceptionHandling | api.CoreFeatureTailCall

func TestCompiler(t *testing.T) {
	if !platform.CompilerSupported() {
		t.Skip()
	}
	upstream.Require(t, testcases, "testdata/*.json", "build.spectest.exception_handling_legacy")
	runCases(t, context.Background(), wazy.NewRuntimeConfigCompiler().WithCoreFeatures(enabledFeatures))
}

func TestInterpreter(t *testing.T) {
	upstream.Require(t, testcases, "testdata/*.json", "build.spectest.exception_handling_legacy")
	runCases(t, context.Background(), wazy.NewRuntimeConfigInterpreter().WithCoreFeatures(enabledFeatures))
}

func runCases(t *testing.T, ctx context.Context, config wazy.RuntimeConfig) {
	for _, name := range []string{"throw", "rethrow", "try_catch", "try_delegate"} {
		spectest.RunCase(t, testcases, name, ctx, config, -1, 0, math.MaxInt)
	}
}
