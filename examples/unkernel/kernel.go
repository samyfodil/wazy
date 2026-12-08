package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/api"
)

// The JavaScript host runs each kernel task on a stack that JSPI suspends. Here a task is a goroutine
// running its own call into the kernel: wasm_switch_to parks the task leaving and resumes the one
// arriving, so one task runs at a time, and a host function that waits simply blocks.

type config struct {
	kernel      []byte
	cmdline     []string
	memoryMiB   uint32
	jit         bool
	stdin       io.Reader
	stdout, log io.Writer
	// consoleSize reports the terminal's size, or nil when there is no terminal.
	consoleSize func() (cols, rows int, err error)
}

// errTaskDead and errExited unwind a task's call: the first when its task has died, the second when the
// kernel has stopped.
var (
	errTaskDead = errors.New("task dead")
	errExited   = errors.New("kernel exited")
)

// irqInput is the interrupt bit for console input, and for a change of the console's size.
const irqInput = 2

type kernel struct {
	c      config
	r      wazy.Runtime
	mod    api.Module
	mem    api.Memory
	start  time.Time
	tasks  sync.WaitGroup
	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
	code   int

	irq     uint32
	pending atomic.Uint32
	wake    chan struct{}

	inMu  sync.Mutex
	input []byte

	mu     sync.Mutex
	parked map[uint64]chan uint64

	args   [][]byte
	initrd []byte
	files  map[uint32]*file
	stderr []byte

	jit *jit
}

func boot(ctx context.Context, c config) (*kernel, error) {
	k := &kernel{
		c:      c,
		r:      wazy.NewRuntimeWithConfig(ctx, wazy.NewRuntimeConfig().WithCustomSections(true)),
		wake:   make(chan struct{}, 1),
		parked: map[uint64]chan uint64{},
		files:  map[uint32]*file{},
	}
	k.ctx, k.cancel = context.WithCancel(ctx)
	if err := k.load(); err != nil {
		k.cancel()
		k.r.Close(ctx)
		return nil, err
	}
	go k.readInput()
	k.start = time.Now()
	k.task("_start")
	return k, nil
}

func (k *kernel) load() error {
	cm, err := k.r.CompileModule(k.ctx, k.c.kernel)
	if err != nil {
		return err
	}
	var cmdline []string
	for _, s := range cm.CustomSections() {
		switch s.Name() {
		case "unkernel.initrd":
			k.initrd = s.Data()
		case "unkernel.cmdline":
			cmdline = append(cmdline, string(s.Data()))
		}
	}
	k.args = [][]byte{[]byte("vmlinux\x00")}
	if cmdline = append(cmdline, k.c.cmdline...); len(cmdline) > 0 {
		k.args = append(k.args, []byte(strings.Join(cmdline, " ")+"\x00"))
	}

	mems := cm.ImportedMemories()
	if len(mems) != 1 {
		return fmt.Errorf("the kernel imports %d memories, not one", len(mems))
	}
	pages := k.c.memoryMiB << 4
	lo := mems[0].Min()
	if hi, hasMax := mems[0].Max(); pages < lo || hasMax && pages > hi {
		return fmt.Errorf("the kernel takes %d to %d MiB of memory, not %d", (lo+15)>>4, hi>>4, k.c.memoryMiB)
	}
	if _, err = k.r.InstantiateWithConfig(k.ctx, memoryModule(pages), wazy.NewModuleConfig().WithName("env")); err != nil {
		return err
	}

	builders := map[string]wazy.HostModuleBuilder{}
	provided := map[string]map[string]api.GoModuleFunc{"unkernel": k.unkernelImports(), "wasi_snapshot_preview1": k.wasiImports()}
	for _, d := range cm.ImportedFunctions() {
		module, name, _ := d.Import()
		b := builders[module]
		if b == nil {
			b = k.r.NewHostModuleBuilder(module)
			builders[module] = b
		}
		fn := provided[module][name]
		if v, ok := unavailable[name]; fn == nil && ok && module == "unkernel" {
			fn = answer(v, d.ResultTypes())
		} else if fn == nil {
			fn = k.missing(module, name, len(d.ResultTypes()))
		}
		b.NewFunctionBuilder().WithGoModuleFunction(fn, d.ParamTypes(), d.ResultTypes()).Export(name)
	}
	for _, b := range builders {
		if _, err := b.Instantiate(k.ctx); err != nil {
			return err
		}
	}

	if k.mod, err = k.r.InstantiateModule(k.ctx, cm, wazy.NewModuleConfig().WithName("vmlinux").WithStartFunctions()); err != nil {
		return err
	}
	k.mem = k.mod.Memory()
	if g := k.mod.ExportedGlobal("wasm_host_irqs"); g != nil {
		k.irq = uint32(g.Get())
	}
	if k.c.jit {
		return k.startJIT()
	}
	return nil
}

// wait returns the kernel's exit code once it stops.
func (k *kernel) wait() int {
	<-k.ctx.Done()
	if k.code == 253 {
		k.logf("kernel panic: %s", bytes.TrimSpace(k.stderr))
	}
	return k.code
}

// close waits for every task's call to unwind, and closes what the kernel ran on.
func (k *kernel) close(ctx context.Context) {
	k.exit(0)
	k.tasks.Wait()
	k.r.Close(ctx)
}

// exit stops the kernel with code, if it has not stopped already. It cancels the context its tasks
// call with, which ends a call running wasm, and wakes a task parked in a host function.
func (k *kernel) exit(code int) {
	k.once.Do(func() {
		k.code = code
		k.cancel()
	})
}

// task calls fn, an export of the kernel, on a goroutine of its own.
func (k *kernel) task(fn string, params ...uint64) {
	k.tasks.Add(1)
	go func() {
		defer k.tasks.Done()
		_, err := k.mod.ExportedFunction(fn).Call(k.ctx, params...)
		if !errors.Is(err, errTaskDead) && k.ctx.Err() == nil {
			k.logf("%s returned: %v", fn, err)
			k.exit(255)
		}
	}()
}

// switchTo is wasm_switch_to(prev, next, isNew, prevDead): it parks the task prev, unless it has died,
// and runs next, which is a new task if isNew. It returns, to prev, the task that resumes it.
func (k *kernel) switchTo(_ context.Context, _ api.Module, s []uint64) {
	prev, next, isNew, prevDead := s[0], s[1], uint32(s[2]) != 0, uint32(s[3]) != 0
	var resumed chan uint64
	k.mu.Lock()
	if !prevDead {
		resumed = make(chan uint64, 1)
		k.parked[prev] = resumed
	}
	resume := k.parked[next]
	delete(k.parked, next)
	k.mu.Unlock()
	switch {
	case isNew:
		k.task("ret_from_fork", prev, next)
	case resume == nil:
		k.logf("switch to unknown task %#x", next)
		k.exit(255)
	default:
		resume <- prev
	}
	if prevDead {
		panic(errTaskDead)
	}
	select {
	case s[0] = <-resumed:
	case <-k.ctx.Done():
		panic(errExited)
	}
}

// flushIRQ moves the interrupt bits other goroutines raised into the kernel's word. It runs on the task
// running wasm, so the kernel's own updates of the word never race it.
func (k *kernel) flushIRQ() {
	if k.ctx.Err() != nil {
		panic(errExited)
	}
	if bits := k.pending.Swap(0); bits != 0 && k.irq != 0 {
		v, _ := k.mem.ReadUint32Le(k.irq)
		k.mem.WriteUint32Le(k.irq, v|bits)
	}
}

func (k *kernel) raise(bits uint32) {
	k.pending.Or(bits)
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// readInput queues what arrives on stdin for the console, and stops the kernel on Ctrl-].
func (k *kernel) readInput() {
	buf := make([]byte, 4096)
	for {
		n, err := k.c.stdin.Read(buf)
		if bytes.IndexByte(buf[:n], 0x1d) >= 0 {
			k.logf("Ctrl-] pressed, exiting")
			k.exit(0)
			return
		}
		if n > 0 {
			k.inMu.Lock()
			k.input = append(k.input, buf[:n]...)
			k.inMu.Unlock()
			k.raise(irqInput)
		}
		if err != nil {
			return
		}
	}
}

func (k *kernel) logf(format string, args ...any) {
	// The terminal is raw while the kernel runs, so a line ends in \r\n.
	msg := strings.ReplaceAll(fmt.Sprintf(format, args...), "\n", "\r\n")
	fmt.Fprintf(k.c.log, "[host] %s\r\n", msg)
}

// unavailable answers each device probe the kernel makes with the device absent: ENODEV, or for the
// network and virtio slots what the JavaScript host answers when it has none.
var unavailable = map[string]int64{
	"wasm_driver_block_info":   -19,
	"wasm_driver_bt_init":      -19,
	"wasm_driver_camera_init":  -19,
	"wasm_driver_fb_init":      -19,
	"wasm_driver_input_init":   -19,
	"wasm_driver_serial_init":  -19,
	"wasm_driver_shm_init":     -19,
	"wasm_driver_sound_init":   -19,
	"wasm_driver_usb_init":     -19,
	"wasm_driver_vsock_init":   -19,
	"wasm_driver_net_init":     -1,
	"wasm_driver_virtio_init":  0,
	"wasm_snapshot_point":      -16, // EBUSY: no snapshot was asked for.
	"wasm_driver_console_size": 0,   // There is no terminal.
}

func (k *kernel) unkernelImports() map[string]api.GoModuleFunc {
	m := map[string]api.GoModuleFunc{
		"wasm_switch_to": k.switchTo,
		"wasm_dump_stacktrace": func(_ context.Context, _ api.Module, s []uint64) {
			if s[1] > 0 {
				k.mem.WriteByte(uint32(s[0]), 0)
			}
		},
		"kw_host_jit_caps":    k.jitCaps,
		"kw_host_jit_compile": k.jitCompile,
		"kw_host_jit_free":    k.jitFree,
	}
	if size := k.c.consoleSize; size != nil {
		m["wasm_driver_console_size"] = func(_ context.Context, _ api.Module, s []uint64) {
			s[0] = 0
			if cols, rows, err := size(); err == nil {
				s[0] = uint64(min(rows, 0xffff)<<16 | min(cols, 0xffff))
			}
		}
	}
	return m
}

func answer(v int64, results []api.ValueType) api.GoModuleFunc {
	r := api.EncodeI64(v)
	if results[0] == api.ValueTypeI32 {
		r = api.EncodeI32(int32(v))
	}
	return func(_ context.Context, _ api.Module, s []uint64) { s[0] = r }
}

// missing stands in for an import this host does not provide: a newer kernel's, which a kernel
// probing for it should find absent.
func (k *kernel) missing(module, name string, results int) api.GoModuleFunc {
	var once sync.Once
	return func(_ context.Context, _ api.Module, s []uint64) {
		once.Do(func() { k.logf("the kernel called %s.%s, which this host does not provide", module, name) })
		clear(s[:results])
	}
}

// memoryModule is (module (memory (export "memory") pages pages)): the kernel imports its memory, and
// its size is the guest's RAM.
func memoryModule(pages uint32) []byte {
	limits := binary.AppendUvarint(binary.AppendUvarint([]byte{1, 1}, uint64(pages)), uint64(pages))
	m := append([]byte("\x00asm\x01\x00\x00\x00"), section(5, limits)...)
	return append(m, section(7, []byte{1, 6, 'm', 'e', 'm', 'o', 'r', 'y', 2, 0})...)
}

// section encodes a module section of id, whose body is shorter than 128 bytes.
func section(id byte, body []byte) []byte {
	return append([]byte{id, byte(len(body))}, body...)
}
