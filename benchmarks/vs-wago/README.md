# wazy vs wago: the host boundary

A self-contained Go module that measures what a guest pays to call Go, and Go
to call a guest, on wazy and on [wago](https://github.com/wago-org/wago).

- `BenchmarkHostCalls`: an export calls one host function 1000 times, for
  each shape in `testdata/hostcalls.wat`: no arguments, `i32`, `i64`, mixed
  `i64 f64 i32`, eight arguments, reading 64 bytes of guest memory, writing 64
  bytes, and `mixed`, a plugin-like loop of three host calls and a checksum.
  Each runtime runs with its typed host functions and with its raw ones, and
  calls the export through its fastest repeated-call path (wazy's
  `CallWithStack`, wago's `PreparedSession`). `ns/call` is per host call.
- `BenchmarkSingleImport`: the same `i32` add loop in a guest whose only import
  is that function, where wago's `PreparedSession` takes a dedicated lane.
- `BenchmarkGoToGuest`: Go calling an export that returns its argument.

The tests check every export's result against a Go model on both runtimes.

```sh
go test -run XXX -bench . -count 6 -benchtime 2000x
```

wago's amd64 code uses AVX, so on a CPU without it (an Atom C3558, for one) it
stops with SIGILL at the first `f64.convert_i32_s`.
