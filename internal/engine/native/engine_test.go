package native

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"sort"
	"sync"
	"testing"
	"unsafe"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/filecache"
	"github.com/samyfodil/wazy/internal/platform"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

func Test_sharedFunctionsFinalizer(t *testing.T) {
	sf := &sharedFunctions{}

	buf, err := platform.MmapCodeSegment(100)
	require.NoError(t, err)
	sf.executable = buf

	sharedFunctionsFinalizer(sf)
	require.Nil(t, sf.executable)
}

func Test_executablesFinalizer(t *testing.T) {
	b, err := platform.MmapCodeSegment(100)
	require.NoError(t, err)

	exec := &executables{}
	exec.executable = b
	executablesFinalizer(exec)
	require.Nil(t, exec.executable)
}

func Test_executablesFinalizer_segment(t *testing.T) {
	b, err := platform.MmapCodeSegment(200)
	require.NoError(t, err)

	exec := &executables{segment: b, executable: b[:100:100], entryPreambles: b[128:], entryPreamblesPtrs: []*byte{&b[128]}}
	executablesFinalizer(exec)
	require.Nil(t, exec.segment)
	require.Nil(t, exec.executable)
	require.Nil(t, exec.entryPreambles)
	require.Nil(t, exec.entryPreamblesPtrs)
}

// TestEngine_mapCode compiles a module, which leaves its code on the heap, and requires the first
// instantiation to map it once, the code and the entry preambles in one segment, and the engine to find
// the module by address from then on.
func TestEngine_mapCode(t *testing.T) {
	ctx := context.Background()
	newModule := func(id byte) *wasm.Module {
		return &wasm.Module{
			TypeSection:     []wasm.FunctionType{{}, {Params: []wasm.ValueType{wasm.ValueTypeI32}}},
			FunctionSection: []wasm.Index{0, 1},
			CodeSection: []wasm.Code{
				{Body: []byte{wasm.OpcodeI32Const, 0, wasm.OpcodeCall, 1, wasm.OpcodeEnd}},
				{Body: []byte{wasm.OpcodeEnd}},
			},
			ID: wasm.ModuleID{id},
		}
	}

	t.Run("instantiation maps", func(t *testing.T) {
		e := NewEngine(ctx, api.CoreFeaturesV2, nil).(*engine)
		m := newModule(1)
		require.NoError(t, e.CompileModule(ctx, m, nil))
		cm, ok := e.getCompiledModuleFromMemory(m, false)
		require.True(t, ok)
		require.Nil(t, cm.executable)
		require.Nil(t, cm.entryPreamblesPtrs)
		require.Equal(t, 0, len(e.sortedCompiledModules))
		code := append([]byte(nil), cm.unmapped.executable...)
		preambles := append([]byte(nil), cm.unmapped.preambles...)
		offsets := cm.unmapped.preambleOffsets

		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := e.NewModuleEngine(m, &wasm.ModuleInstance{})
				require.NoError(t, err)
			}()
		}
		wg.Wait()

		require.Nil(t, cm.unmapped)
		require.Equal(t, code, cm.executable)
		require.Equal(t, preambles, cm.entryPreambles)
		require.Equal(t, &cm.segment[0], &cm.executable[0])
		require.True(t, uintptr(unsafe.Pointer(&cm.entryPreambles[0]))&(preambleAlignment-1) == 0)
		for i, ptr := range cm.entryPreamblesPtrs {
			require.Equal(t, &cm.entryPreambles[offsets[i]], ptr)
		}
		require.Equal(t, []*compiledModule{cm}, e.sortedCompiledModules)
		require.Equal(t, cm, e.compiledModuleOfAddr(uintptr(unsafe.Pointer(&cm.executable[len(code)-1]))))

		e.DeleteCompiledModule(m)
		require.Equal(t, 0, len(e.sortedCompiledModules))
	})

	t.Run("deleted before it maps", func(t *testing.T) {
		e := NewEngine(ctx, api.CoreFeaturesV2, nil).(*engine)
		m := newModule(2)
		require.NoError(t, e.CompileModule(ctx, m, nil))
		cm, ok := e.getCompiledModuleFromMemory(m, false)
		require.True(t, ok)
		e.DeleteCompiledModule(m)
		require.NoError(t, cm.mapCode())
		require.NotNil(t, cm.executable)
		require.Equal(t, 0, len(e.sortedCompiledModules))
	})

	t.Run("cached before anything maps", func(t *testing.T) {
		e := NewEngine(ctx, api.CoreFeaturesV2, filecache.New(t.TempDir())).(*engine)
		m := newModule(3)
		require.NoError(t, e.CompileModule(ctx, m, nil))
		cm, ok := e.getCompiledModuleFromMemory(m, false)
		require.True(t, ok)
		require.NotNil(t, cm.unmapped)
		code, preambles := cm.unmapped.executable, cm.unmapped.preambles

		// Another engine on the same cache loads it mapped, as compiled.
		e2 := NewEngine(ctx, api.CoreFeaturesV2, e.fileCache).(*engine)
		got, hit, err := e2.getCompiledModule(m, nil)
		require.NoError(t, err)
		require.True(t, hit)
		require.Nil(t, got.unmapped)
		require.Equal(t, code, got.executable)
		require.Equal(t, preambles, got.entryPreambles)
		require.Equal(t, len(cm.unmapped.preambleOffsets), len(got.entryPreamblesPtrs))
		for i, off := range cm.unmapped.preambleOffsets {
			require.Equal(t, &got.entryPreambles[off], got.entryPreamblesPtrs[i])
		}
		require.Equal(t, []*compiledModule{got}, e2.sortedCompiledModules)
	})

	t.Run("a failed mapping is retried", func(t *testing.T) {
		e := NewEngine(ctx, api.CoreFeaturesV2, nil).(*engine)
		m := newModule(4)
		require.NoError(t, e.CompileModule(ctx, m, nil))
		cm, ok := e.getCompiledModuleFromMemory(m, false)
		require.True(t, ok)
		code := append([]byte(nil), cm.unmapped.executable...)
		offsets := append([]uintptr(nil), cm.sourceMap.executableOffsets...)

		defer func(orig func(int) ([]byte, error)) { mmapCodeSegment = orig }(mmapCodeSegment)
		errNoMem := errors.New("no memory")
		mmapCodeSegment = func(int) ([]byte, error) { return nil, errNoMem }
		_, err := e.NewModuleEngine(m, &wasm.ModuleInstance{})
		require.ErrorIs(t, err, errNoMem)
		require.NotNil(t, cm.unmapped)
		require.Nil(t, cm.executable)
		require.Equal(t, offsets, cm.sourceMap.executableOffsets)
		require.Equal(t, 0, len(e.sortedCompiledModules))

		// Compiling again finds the same module, and instantiating it maps it once memory is back.
		mmapCodeSegment = platform.MmapCodeSegment
		require.NoError(t, e.CompileModule(ctx, m, nil))
		again, ok := e.getCompiledModuleFromMemory(m, false)
		require.True(t, ok)
		require.Equal(t, cm, again)
		_, err = e.NewModuleEngine(m, &wasm.ModuleInstance{})
		require.NoError(t, err)
		require.Nil(t, cm.unmapped)
		require.Equal(t, code, cm.executable)
		require.Equal(t, []*compiledModule{cm}, e.sortedCompiledModules)
	})
}

type fakeFinalizer map[*executables]func(module *executables)

func (f fakeFinalizer) setFinalizer(obj interface{}, finalizer interface{}) {
	cf := obj.(*executables)
	if _, ok := f[cf]; ok { // easier than adding a field for testing.T
		panic(fmt.Sprintf("BUG: %v already had its finalizer set", cf))
	}
	f[cf] = finalizer.(func(*executables))
}

func TestEngine_CompileModule(t *testing.T) {
	for _, concurrency := range []int{1, 4} {
		t.Run(fmt.Sprintf("concurrency_%d", concurrency), func(t *testing.T) {
			ctx := api.WithCompilationWorkers(context.Background(), concurrency)
			e := NewEngine(ctx, 0, nil).(*engine)
			ff := fakeFinalizer{}
			e.setFinalizer = ff.setFinalizer

			okModule := &wasm.Module{
				TypeSection:     []wasm.FunctionType{{}},
				FunctionSection: []wasm.Index{0, 0, 0, 0},
				CodeSection: []wasm.Code{
					{Body: []byte{wasm.OpcodeEnd}},
					{Body: []byte{wasm.OpcodeEnd}},
					{Body: []byte{wasm.OpcodeEnd}},
					{Body: []byte{wasm.OpcodeEnd}},
				},
				ID: wasm.ModuleID{},
			}

			err := e.CompileModule(ctx, okModule, nil)
			require.NoError(t, err)

			// Compiling same module shouldn't be compiled again, but instead should be cached.
			err = e.CompileModule(ctx, okModule, nil)
			require.NoError(t, err)

			// Pretend the finalizer executed, by invoking them one-by-one.
			for k, v := range ff {
				v(k)
			}
		})
	}
}

func TestCompileWorkers(t *testing.T) {
	bg := context.Background()
	procs := runtime.GOMAXPROCS(0)
	const step = parallelCompileBytesPerWorker
	mod := func(sizes ...int) *wasm.Module {
		m := &wasm.Module{}
		for _, size := range sizes {
			m.CodeSection = append(m.CodeSection, wasm.Code{Body: make([]byte, size)})
		}
		return m
	}
	many := make([]int, 64)
	for i := range many {
		many[i] = step
	}

	tests := []struct {
		name string
		ctx  context.Context
		m    *wasm.Module
		want int
	}{
		{name: "one function", ctx: bg, m: mod(1 << 20), want: 1},
		{name: "small module", ctx: bg, m: mod(100, 100, 100), want: 1},
		{name: "largest function dominates", ctx: bg, m: mod(1<<20, step-1), want: 1},
		{name: "one worker per step past the largest", ctx: bg, m: mod(1<<20, step, step), want: min(3, procs)},
		{name: "up to GOMAXPROCS", ctx: bg, m: mod(many...), want: min(64, procs)},
		{name: "asked", ctx: api.WithCompilationWorkers(bg, 3), m: mod(1, 1, 1, 1), want: 3},
		{name: "asked for more than there are functions", ctx: api.WithCompilationWorkers(bg, 8), m: mod(1, 1), want: 2},
		{name: "asked for one", ctx: api.WithCompilationWorkers(bg, 1), m: mod(many...), want: 1},
		{name: "asked for none", ctx: api.WithCompilationWorkers(bg, 0), m: mod(many...), want: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, compileWorkers(tc.ctx, tc.m))
		})
	}
}

func TestCompileOrder(t *testing.T) {
	m := &wasm.Module{CodeSection: []wasm.Code{
		{Body: make([]byte, 2)}, {Body: make([]byte, 5)}, {Body: make([]byte, 2)}, {Body: make([]byte, 9)},
	}}
	require.Equal(t, []int{0, 1, 2, 3}, compileOrder(m, nil, 1))
	require.Equal(t, []int{3, 1, 0, 2}, compileOrder(m, nil, 2))
	require.Equal(t, []int{2, 0, 3, 1}, compileOrder(m, []int{2, 0, 3, 1}, 2))
}

// TestEngine_CompileModule_workers requires a module big enough to be compiled by several workers
// without asking to come out byte for byte as it does from one.
func TestEngine_CompileModule_workers(t *testing.T) {
	// Each function returns its own index, so a body placed at the wrong offset changes the code.
	m := &wasm.Module{TypeSection: []wasm.FunctionType{{Results: []wasm.ValueType{wasm.ValueTypeI32}}}}
	for i := range 6 {
		var body []byte
		for range (i + 1) * parallelCompileBytesPerWorker / 6 {
			body = append(body, wasm.OpcodeI32Const, 1, wasm.OpcodeI32Const, 2, wasm.OpcodeI32Add, wasm.OpcodeDrop)
		}
		body = append(body, wasm.OpcodeI32Const, byte(i), wasm.OpcodeEnd)
		m.FunctionSection = append(m.FunctionSection, 0)
		m.CodeSection = append(m.CodeSection, wasm.Code{Body: body})
	}
	if runtime.GOMAXPROCS(0) > 1 {
		require.True(t, compileWorkers(context.Background(), m) > 1)
	}

	e := NewEngine(context.Background(), api.CoreFeaturesV2, nil).(*engine)
	one, err := e.compileModule(api.WithCompilationWorkers(context.Background(), 1), m, nil)
	require.NoError(t, err)
	several, err := e.compileModule(context.Background(), m, nil)
	require.NoError(t, err)
	require.Equal(t, one.functionOffsets, several.functionOffsets)
	require.Equal(t, one.unmapped.executable, several.unmapped.executable)
}

func TestEngine_CompileModule_alignment(t *testing.T) {
	ctx := context.Background()
	e := NewEngine(ctx, 0, nil).(*engine)

	okModule := &wasm.Module{
		TypeSection:     []wasm.FunctionType{{}},
		FunctionSection: []wasm.Index{0, 0, 0, 0},
		CodeSection: []wasm.Code{
			{Body: []byte{wasm.OpcodeEnd}},
			{Body: []byte{wasm.OpcodeEnd}},
			{Body: []byte{wasm.OpcodeEnd}},
			{Body: []byte{wasm.OpcodeEnd}},
		},
		ID: wasm.ModuleID{},
	}

	err := e.CompileModule(ctx, okModule, nil)
	require.NoError(t, err)

	cm, ok := e.getCompiledModuleFromMemory(okModule, false)
	require.True(t, ok)
	require.NoError(t, cm.mapCode())

	for _, offset := range cm.functionOffsets {
		require.True(t, offset&15 == 0)
	}

	for _, ptr := range cm.entryPreamblesPtrs {
		require.True(t, uintptr(unsafe.Pointer(ptr))&15 == 0)
	}

	shared := cm.sharedFunctions
	require.True(t, uintptr(unsafe.Pointer(shared.memoryGrowAddress))&15 == 0)
	require.True(t, uintptr(unsafe.Pointer(shared.checkModuleExitCodeAddress))&15 == 0)
	require.True(t, uintptr(unsafe.Pointer(shared.stackGrowAddress))&15 == 0)
	require.True(t, uintptr(unsafe.Pointer(shared.tableGrowAddress))&15 == 0)
	require.True(t, uintptr(unsafe.Pointer(shared.refFuncAddress))&15 == 0)
	require.True(t, uintptr(unsafe.Pointer(shared.memoryWait32Address))&15 == 0)
	require.True(t, uintptr(unsafe.Pointer(shared.memoryWait64Address))&15 == 0)
	require.True(t, uintptr(unsafe.Pointer(shared.memoryNotifyAddress))&15 == 0)
	for _, trampoline := range shared.listenerTrampolines {
		require.True(t, uintptr(unsafe.Pointer(trampoline.before))&15 == 0)
		require.True(t, uintptr(unsafe.Pointer(trampoline.after))&15 == 0)
	}
}

func TestEngine_sortedCompiledModules(t *testing.T) {
	requireEqualExisting := func(t *testing.T, e *engine, expected []uintptr) {
		actual := make([]uintptr, 0)
		for _, cm := range e.sortedCompiledModules {
			actual = append(actual, uintptr(unsafe.Pointer(&cm.executable[0])))
		}
		require.Equal(t, expected, actual)
	}

	var cms []struct {
		cm   *compiledModule
		addr uintptr
	}
	for i := 0; i < 4; i++ {
		cm := &compiledModule{executables: &executables{executable: make([]byte, 100)}}
		cms = append(cms, struct {
			cm   *compiledModule
			addr uintptr
		}{cm, uintptr(unsafe.Pointer(&cm.executables.executable[0]))})
	}

	sort.Slice(cms, func(i, j int) bool {
		return cms[i].addr < cms[j].addr
	})
	cm1, addr1 := cms[0].cm, cms[0].addr
	cm2, addr2 := cms[1].cm, cms[1].addr
	cm3, addr3 := cms[2].cm, cms[2].addr
	cm4, addr4 := cms[3].cm, cms[3].addr

	t.Run("add", func(t *testing.T) {
		e := &engine{}
		e.addCompiledModuleToSortedList(cm1)
		e.addCompiledModuleToSortedList(cm4)
		e.addCompiledModuleToSortedList(cm2)
		e.addCompiledModuleToSortedList(cm3)
		requireEqualExisting(t, e, []uintptr{addr1, addr2, addr3, addr4})
	})
	t.Run("delete", func(t *testing.T) {
		e := &engine{}
		e.addCompiledModuleToSortedList(cm1)
		e.addCompiledModuleToSortedList(cm4)
		e.addCompiledModuleToSortedList(cm2)
		e.addCompiledModuleToSortedList(cm3)
		e.deleteCompiledModuleFromSortedList(cm4)
		require.Equal(t, 3, len(e.sortedCompiledModules))
		requireEqualExisting(t, e, []uintptr{addr1, addr2, addr3})
		e.deleteCompiledModuleFromSortedList(cm2)
		requireEqualExisting(t, e, []uintptr{addr1, addr3})
		e.deleteCompiledModuleFromSortedList(cm1)
		requireEqualExisting(t, e, []uintptr{addr3})
		e.deleteCompiledModuleFromSortedList(cm3)
		requireEqualExisting(t, e, []uintptr{})
	})

	t.Run("OfAddr", func(t *testing.T) {
		e := &engine{}
		e.addCompiledModuleToSortedList(cm1)
		e.addCompiledModuleToSortedList(cm4)
		e.addCompiledModuleToSortedList(cm2)
		e.addCompiledModuleToSortedList(cm3)

		require.Equal(t, nil, e.compiledModuleOfAddr(0))
		require.Equal(t, unsafe.Pointer(cm1), unsafe.Pointer(e.compiledModuleOfAddr(addr1)))
		require.Equal(t, unsafe.Pointer(cm1), unsafe.Pointer(e.compiledModuleOfAddr(addr1+10)))
		require.Equal(t, unsafe.Pointer(cm2), unsafe.Pointer(e.compiledModuleOfAddr(addr2)))
		require.Equal(t, unsafe.Pointer(cm2), unsafe.Pointer(e.compiledModuleOfAddr(addr2+50)))
		require.Equal(t, unsafe.Pointer(cm3), unsafe.Pointer(e.compiledModuleOfAddr(addr3)))
		require.Equal(t, unsafe.Pointer(cm3), unsafe.Pointer(e.compiledModuleOfAddr(addr3+1)))
		require.Equal(t, unsafe.Pointer(cm3), unsafe.Pointer(e.compiledModuleOfAddr(addr3+2)))
		require.Equal(t, unsafe.Pointer(cm4), unsafe.Pointer(e.compiledModuleOfAddr(addr4+1)))
		require.Equal(t, unsafe.Pointer(cm4), unsafe.Pointer(e.compiledModuleOfAddr(addr4+10)))
		e.deleteCompiledModuleFromSortedList(cm1)
		require.Equal(t, nil, e.compiledModuleOfAddr(addr1))
		require.Equal(t, nil, e.compiledModuleOfAddr(addr1+1))
		require.Equal(t, nil, e.compiledModuleOfAddr(addr1+99))
		e.deleteCompiledModuleFromSortedList(cm4)
		require.Equal(t, nil, e.compiledModuleOfAddr(addr4))
		require.Equal(t, nil, e.compiledModuleOfAddr(addr4+10))
	})
}

func TestCompiledModule_functionIndexOf(t *testing.T) {
	const executableAddr = 0xaaaa
	var executable []byte
	{
		//nolint:staticcheck
		hdr := (*reflect.SliceHeader)(unsafe.Pointer(&executable))
		hdr.Data = executableAddr
		hdr.Len = 0xffff
		hdr.Cap = 0xffff
	}

	cm := &compiledModule{
		executables:     &executables{executable: executable},
		functionOffsets: []int{0, 500, 1000, 2000},
	}
	require.Equal(t, wasm.Index(0), cm.functionIndexOf(executableAddr))
	require.Equal(t, wasm.Index(0), cm.functionIndexOf(executableAddr+499))
	require.Equal(t, wasm.Index(1), cm.functionIndexOf(executableAddr+500))
	require.Equal(t, wasm.Index(1), cm.functionIndexOf(executableAddr+999))
	require.Equal(t, wasm.Index(2), cm.functionIndexOf(executableAddr+1000))
	require.Equal(t, wasm.Index(2), cm.functionIndexOf(executableAddr+1500))
	require.Equal(t, wasm.Index(2), cm.functionIndexOf(executableAddr+1999))
	require.Equal(t, wasm.Index(3), cm.functionIndexOf(executableAddr+2000))
}

func Test_checkAddrInBytes(t *testing.T) {
	bytes := []byte{0, 1, 2, 3, 4, 5, 6, 7}
	begin := uintptr(unsafe.Pointer(&bytes[0]))
	end := uintptr(unsafe.Pointer(&bytes[len(bytes)-1]))

	require.True(t, checkAddrInBytes(begin, bytes))
	require.True(t, checkAddrInBytes(end, bytes))
	require.False(t, checkAddrInBytes(begin-1, bytes))
	require.False(t, checkAddrInBytes(end+1, bytes))
}

func TestEngine_WasmModulesShareCompiledModule(t *testing.T) {
	ctx := context.Background()
	e := NewEngine(ctx, 0, nil).(*engine)

	m := &wasm.Module{
		TypeSection:     []wasm.FunctionType{{}},
		FunctionSection: []wasm.Index{0},
		CodeSection: []wasm.Code{
			{Body: []byte{wasm.OpcodeEnd}},
		},
		ID: wasm.ModuleID{},
	}

	err := e.CompileModule(ctx, m, nil)
	require.NoError(t, err)

	cm1, ok := e.compiledModules[m.ID]
	require.True(t, ok)
	require.Equal(t, 1, cm1.refCount)

	err = e.CompileModule(ctx, m, nil)
	require.NoError(t, err)
	cm2, ok := e.compiledModules[m.ID]
	require.True(t, ok)
	require.Equal(t, 2, cm2.refCount)
	require.Equal(t, cm1, cm2)

	// Closing one of the compiled modules should decrease the ref count
	// but not remove the compiled module from the engine.
	e.DeleteCompiledModule(m)
	cm3, ok := e.compiledModules[m.ID]
	require.True(t, ok)
	require.Equal(t, 1, cm3.refCount)
	require.Equal(t, cm1, cm3)

	// Closing the last compiled module should remove it from the engine.
	e.DeleteCompiledModule(m)
	_, ok = e.compiledModules[m.ID]
	require.False(t, ok)
}

// TestEngine_CompileModule_concurrent compiles modules of differing shapes from several
// goroutines at once and requires the machine code to be identical to compiling them one at a
// time. Compilation state (machine, ssa.Builder, backend.Compiler) is recycled through
// compileUnits, so this is what catches a unit reaching two goroutines at once, or carrying the
// previous module's ssa.SignatureID-keyed ABI cache into the next one. Run it under -race.
func TestEngine_CompileModule_concurrent(t *testing.T) {
	ctx := context.Background()

	// Shapes differ in arity and register class so that a stale ABI would misplace arguments,
	// and the widest one spills arguments to the stack.
	mods := []*wasm.Module{
		{
			TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeI32, wasm.ValueTypeI32}, Results: []wasm.ValueType{wasm.ValueTypeI32}}},
			FunctionSection: []wasm.Index{0},
			CodeSection:     []wasm.Code{{Body: []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeLocalGet, 1, wasm.OpcodeI32Add, wasm.OpcodeEnd}}},
		},
		{
			TypeSection:     []wasm.FunctionType{{Params: []wasm.ValueType{wasm.ValueTypeF64, wasm.ValueTypeF64}, Results: []wasm.ValueType{wasm.ValueTypeF64}}},
			FunctionSection: []wasm.Index{0},
			CodeSection:     []wasm.Code{{Body: []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeLocalGet, 1, wasm.OpcodeF64Add, wasm.OpcodeEnd}}},
		},
		{
			TypeSection: []wasm.FunctionType{{
				Params: []wasm.ValueType{
					wasm.ValueTypeI64, wasm.ValueTypeI64, wasm.ValueTypeI64, wasm.ValueTypeI64,
					wasm.ValueTypeI64, wasm.ValueTypeI64, wasm.ValueTypeI64, wasm.ValueTypeI64,
					wasm.ValueTypeI64, wasm.ValueTypeI64, wasm.ValueTypeI64, wasm.ValueTypeI64,
				},
				Results: []wasm.ValueType{wasm.ValueTypeI64},
			}},
			FunctionSection: []wasm.Index{0},
			CodeSection:     []wasm.Code{{Body: []byte{wasm.OpcodeLocalGet, 11, wasm.OpcodeEnd}}},
		},
		{
			TypeSection:     []wasm.FunctionType{{}},
			FunctionSection: []wasm.Index{0},
			CodeSection:     []wasm.Code{{Body: []byte{wasm.OpcodeEnd}}},
		},
	}
	// Same engine throughout: the shared-function trampolines the code refers to are per engine.
	e := NewEngine(ctx, api.CoreFeaturesV2, nil).(*engine)

	want := make([][]byte, len(mods))
	for i, m := range mods {
		cm, err := e.compileModule(ctx, m, nil)
		require.NoError(t, err)
		want[i] = append([]byte(nil), cm.unmapped.executable...)
	}

	got := make([][]byte, len(mods))
	errs := make([]error, len(mods))
	var wg sync.WaitGroup
	for i, m := range mods {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cm, err := e.compileModule(ctx, m, nil)
			if err != nil {
				errs[i] = err
				return
			}
			got[i] = append([]byte(nil), cm.unmapped.executable...)
		}()
	}
	wg.Wait()

	for i := range mods {
		require.NoError(t, errs[i])
		require.Equal(t, want[i], got[i])
	}
}
