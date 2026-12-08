package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
)

// The guest's aarch64 emulator, kwemu, compiles a hot block of guest code to a module that imports the
// kernel's memory and table as env.memory and env.table and exports the block as f. The host installs
// f in a slot of the kernel's table, where the emulator calls it, and puts back what the slot held when
// the emulator frees the block.

// What kw_host_jit_caps reports: blocks may use a 32-bit memory, the table and SIMD.
const (
	capAvailable = 1 << 0
	capMem32     = 1 << 1
	capTable     = 1 << 4
	capSIMD      = 1 << 5
)

const warm = 1 // a kw_host_jit_compile flag: call the block once before installing it.

type jit struct {
	env    api.Module // re-exports the kernel's memory and table as memory and table
	table  api.Table
	saved  map[uint32]api.Function // what a slot held before its first block
	blocks map[uint32]api.Module

	compiled, failed int
}

func (k *kernel) startJIT() error {
	table := k.mod.ExportedTable("__indirect_function_table")
	if table == nil {
		k.logf("the kernel exports no __indirect_function_table: JIT off")
		return nil
	}
	env, err := k.r.InstantiateWithConfig(k.ctx, jitEnvModule(), wazy.NewModuleConfig().WithName(""))
	if err != nil {
		return err
	}
	k.jit = &jit{env: env, table: table, saved: map[uint32]api.Function{}, blocks: map[uint32]api.Module{}}
	return nil
}

func (k *kernel) jitCaps(_ context.Context, _ api.Module, s []uint64) {
	s[0] = 0
	if k.jit != nil {
		s[0] = capAvailable | capMem32 | capTable | capSIMD
	}
}

// jitCompile is kw_host_jit_compile(ptr, len, slot, flags): it returns 0 once the block at ptr is in
// slot, or -1.
func (k *kernel) jitCompile(ctx context.Context, _ api.Module, s []uint64) {
	ptr, n, slot, flags := uint32(s[0]), uint32(s[1]), uint32(s[2]), uint32(s[3])
	s[0] = api.EncodeI32(-1)
	j := k.jit
	if j == nil {
		return
	}
	if err := j.install(ctx, k, ptr, n, slot, flags); err != nil {
		if j.failed++; j.failed <= 5 {
			k.logf("jit: slot %d: %v", slot, err)
		}
		return
	}
	j.compiled++
	s[0] = 0
}

func (j *jit) install(ctx context.Context, k *kernel, ptr, n, slot, flags uint32) error {
	if _, ok := j.saved[slot]; !ok && (slot == 0 || j.table.Function(slot) == nil) {
		return errors.New("no function to replace")
	}
	if n == 0 || n > 1<<20 {
		return fmt.Errorf("a block of %d bytes", n)
	}
	// The emulator reuses the buffer, so the runtime gets a copy.
	cm, err := k.r.CompileModule(ctx, bytes.Clone(k.bytes(ptr, n)))
	if err != nil {
		return err
	}
	defer cm.Close(ctx)
	m, err := k.r.InstantiateModule(api.WithImportResolver(ctx, func(string) api.Module { return j.env }), cm,
		wazy.NewModuleConfig().WithName(""))
	if err != nil {
		return err
	}
	f := m.ExportedFunction("f")
	if f == nil {
		m.Close(ctx)
		return errors.New("the block exports no f")
	}
	if flags&warm != 0 {
		if _, err := f.Call(ctx, 0, 0, 0, 0); err != nil {
			m.Close(ctx)
			return err
		}
	}
	prev := j.table.Function(slot)
	if !j.table.SetFunction(slot, f) {
		m.Close(ctx)
		return errors.New("the table refused the block")
	}
	if _, ok := j.saved[slot]; !ok {
		j.saved[slot] = prev
	}
	if old := j.blocks[slot]; old != nil {
		old.Close(ctx)
	}
	j.blocks[slot] = m
	return nil
}

// jitFree is kw_host_jit_free(slot): it puts back what slot held before its first block.
func (k *kernel) jitFree(ctx context.Context, _ api.Module, s []uint64) {
	j, slot := k.jit, uint32(s[0])
	if j == nil {
		return
	}
	orig, ok := j.saved[slot]
	if !ok {
		return
	}
	j.table.SetFunction(slot, orig)
	delete(j.saved, slot)
	j.blocks[slot].Close(ctx)
	delete(j.blocks, slot)
}

// jitEnvModule is:
//
//	(module
//	  (import "env" "memory" (memory 0))
//	  (import "vmlinux" "__indirect_function_table" (table 0 funcref))
//	  (export "memory" (memory 0))
//	  (export "table" (table 0)))
func jitEnvModule() []byte {
	var imports, exports []byte
	imports = append(append(append(imports, 2), name("env")...), name("memory")...)
	imports = append(imports, 2, 0, 0) // memory, no maximum, minimum 0
	imports = append(append(imports, name("vmlinux")...), name("__indirect_function_table")...)
	imports = append(imports, 1, 0x70, 0, 0) // funcref table, no maximum, minimum 0
	exports = append(append(exports, 2), name("memory")...)
	exports = append(exports, 2, 0)
	exports = append(exports, name("table")...)
	exports = append(exports, 1, 0)
	m := append([]byte("\x00asm\x01\x00\x00\x00"), section(2, imports)...)
	return append(m, section(7, exports)...)
}

func name(s string) []byte {
	return append([]byte{byte(len(s))}, s...)
}
