// Command unkernel boots unkernel (https://github.com/pithings/unkernel), Linux compiled to
// WebAssembly, with this terminal as its console:
//
//	go run . unkernel.wasm
//
// Arguments after the kernel are appended to its command line. Ctrl-] quits; poweroff shuts the guest
// down.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"golang.org/x/term"
)

func main() {
	memoryMiB := flag.Uint("mem", 512, "guest memory in MiB")
	jit := flag.Bool("jit", true, "let the guest's aarch64 emulator compile hot code to WebAssembly")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "usage: unkernel [flags] unkernel.wasm [kernel arguments...]")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	bin, err := os.ReadFile(flag.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	c := config{
		kernel:    bin,
		cmdline:   flag.Args()[1:],
		memoryMiB: uint32(*memoryMiB),
		jit:       *jit,
		stdin:     os.Stdin,
		stdout:    os.Stdout,
		log:       os.Stderr,
	}
	if out := int(os.Stdout.Fd()); term.IsTerminal(out) {
		c.consoleSize = func() (cols, rows int, err error) { return term.GetSize(out) }
	}
	// The guest's terminal does the echoing and line editing, and Ctrl-C is for its programs.
	in := int(os.Stdin.Fd())
	restore := func() {}
	if term.IsTerminal(in) {
		if old, err := term.MakeRaw(in); err == nil {
			restore = func() { term.Restore(in, old) }
		}
	}

	code, err := run(context.Background(), c)
	restore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func run(ctx context.Context, c config) (int, error) {
	k, err := boot(ctx, c)
	if err != nil {
		return 0, err
	}
	defer k.close(ctx)
	return k.wait(), nil
}
