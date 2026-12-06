## unkernel example

This example boots [unkernel](https://github.com/pithings/unkernel), the Linux kernel compiled to
WebAssembly, with this terminal as its console. The kernel runs an aarch64 userland on an emulator
linked into it, and that emulator compiles hot guest code to small WebAssembly modules, which the host
compiles and installs as it goes.

```bash
$ make -C ../.. build.unkernel  # fetches testdata/unkernel.wasm
$ go run . testdata/unkernel.wasm
...
base ~ # uname -sm
Linux aarch64
base ~ # poweroff
```

`poweroff` shuts the guest down, and Ctrl-] quits at any time. `-mem` sets the guest's memory in MiB
(512 by default), `-jit=false` keeps the emulator from compiling, and arguments after the kernel are
added to its command line. `go test` boots it with the emulator compiling and without.

### The host

unkernel ships a JavaScript host for Node and the browser. [kernel.go](kernel.go), [wasi.go](wasi.go)
and [jit.go](jit.go) are a host for it in Go, on wazy's public API:

* **Tasks.** JavaScript needs JSPI to suspend a kernel task's stack. Here each task is a goroutine
  running its own call into the kernel: `wasm_switch_to` parks the task leaving and resumes the one
  arriving, and a host function that waits simply blocks.
* **WASI.** The kernel imports a small part of WASI preview 1: its command line, clocks, randomness,
  the console, and its initrd as a file.
* **Devices.** Every device the kernel probes for (disks, network, display, sound and so on) is
  absent.
* **The JIT.** A compiled block is a module that imports the kernel's memory and table. The host
  instantiates it and puts its function in the kernel's table with `api.Table.SetFunction`, keeping
  what the slot held to put back when the emulator frees the block.

### unkernel.wasm

`make build.unkernel` downloads the pinned `unkernel` npm package, checks it against the integrity npm
publishes for it, and extracts `dist/unkernel.wasm`. The kernel is GPL-2.0, so it is fetched rather
than committed. This directory is a Go module of its own, so `golang.org/x/term`, which puts the
terminal in raw mode, stays out of wazy's dependencies.
