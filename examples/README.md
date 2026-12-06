## wazy examples

The following example projects can help you practice WebAssembly with wazy:

* [allocation](allocation) - how to pass strings in and out of WebAssembly
  functions defined in Rust or TinyGo.
* [assemblyscript](../imports/assemblyscript/example) - how to configure
  special imports needed by AssemblyScript when not using WASI.
* [basic](basic) - how to use both WebAssembly and Go-defined functions.
* [import-go](import-go) - how to define, import and call a Go-defined function
  from a WebAssembly-defined function.
* [component](component) - how to run WebAssembly Component Model components,
  a WASI 0.2 `wasi:cli/command`, a component that uses the async ABI, and one
  that spawns a Component Model thread.
* [custom-wit](custom-wit) - how to define your own WIT interface and implement
  it host-side in Go, including a resource, `option`, and a
  `result<list<string>, variant>`.
* [concurrent-instantiation](concurrent-instantiation) - how to instantiate multiple Wasm instances per Goroutine concurrently.
* [multiple-results](multiple-results) - how to return more than one result
  from WebAssembly or Go-defined functions.
* [multiple-runtimes](multiple-runtimes) - how to share compilation caches across multiple runtimes.
* [unkernel](unkernel) - how to boot Linux compiled to WebAssembly: a host for
  [unkernel](https://github.com/pithings/unkernel) that runs each kernel task on
  a goroutine and installs the modules its JIT compiles into the kernel's table.
* [wasi](../imports/wasi_snapshot_preview1/example) - how to use I/O in your
  WebAssembly modules using WASI (WebAssembly System Interface).

Please [open an issue](https://github.com/samyfodil/wazy/issues/new) if you
would like to see another example.
