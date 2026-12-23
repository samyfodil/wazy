package native

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
	"github.com/samyfodil/wazy/internal/wasm/binary"
)

// TestCompileFunctionsAllocs checks that a compile unit that has compiled a set of modules compiles
// them again without allocating: every pass keeps its scratch from one function, and one module, to
// the next. The modules are the bench's TinyGo case.wasm and the engine tests' modules, which between
// them take most of the frontend's and the passes' paths.
func TestCompileFunctionsAllocs(t *testing.T) {
	if !platform.CompilerSupported() {
		t.Skip()
	}
	if raceEnabled {
		// It turns append(s, make([]T, n)...) into an allocation the compiler otherwise elides.
		t.Skip("the race detector's instrumentation allocates")
	}
	if _, err := os.Stat("../../../go.mod"); err != nil {
		t.Skip("reads its modules from the source tree")
	}
	paths, err := filepath.Glob("../../integration_test/engine/testdata/*.wasm")
	require.NoError(t, err)
	paths = append(paths, "../../integration_test/bench/testdata/case.wasm")
	type module struct {
		m       *wasm.Module
		offsets nativeapi.ModuleContextOffsetData
	}
	var modules []*module
	for _, p := range paths {
		bs, err := os.ReadFile(p)
		require.NoError(t, err)
		m, err := binary.DecodeModule(bs, api.CoreFeaturesV3, wasm.MemoryLimitPages, false, 0, false, false)
		if err != nil || m.Validate(api.CoreFeaturesV3) != nil {
			continue
		}
		modules = append(modules, &module{m: m, offsets: nativeapi.NewModuleContextOffsetData(m, false)})
	}
	require.True(t, len(modules) > 50, "%d modules", len(modules))

	e := NewEngine(context.Background(), api.CoreFeaturesV3, nil).(*engine)
	u := acquireCompileUnit()
	defer releaseCompileUnit(u)
	compileAll := func() {
		for _, mod := range modules {
			u.be.InitModule()
			u.emptyArenas()
			fe := u.frontend(mod.m, &mod.offsets, false, false)
			for i := range mod.m.CodeSection {
				if mod.m.CodeSection[i].GoFunc != nil {
					continue
				}
				body, rels, pendingEh, _, err := e.compileLocalWasmFunction(context.Background(), mod.m, wasm.Index(i), fe, u.builder, u.be, false, &mod.offsets, false, -1)
				if err != nil {
					t.Fatal(err)
				}
				u.keepCode(body)
				u.keepRels(rels)
				u.keepEh(pendingEh, len(body))
			}
			fe.Release()
		}
	}
	compileAll()
	require.Equal(t, float64(0), testing.AllocsPerRun(3, compileAll))
}
