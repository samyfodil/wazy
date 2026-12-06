package wasip3

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/samyfodil/wazy/component"
	"github.com/samyfodil/wazy/sys"
)

// stdioChunk is the most a stdio stream moves in one copy.
const stdioChunk = 64 << 10

// The cases of wasi:cli/types' error-code.
const (
	errCodeIO uint32 = iota
	errCodeIllegalByteSequence
	errCodePipe
)

// stdioTypes are the types wasi:cli's stdio interfaces share.
type stdioTypes struct {
	tbl     *component.TypeTable
	bytes   component.TypeRef // stream<u8>
	outcome component.TypeRef // result<_, error-code>
	done    component.TypeRef // future<result<_, error-code>>
}

func newStdioTypes() *stdioTypes {
	tbl := component.NewTypeTable()
	t := &stdioTypes{tbl: tbl, bytes: tbl.Stream(component.Prim("u8"))}
	t.outcome = tbl.Result(component.TypeRef{}, tbl.Enum("io", "illegal-byte-sequence", "pipe"))
	t.done = tbl.Future(t.outcome)
	return t
}

var (
	resultOk      = component.ResultValue{}
	resultErrCode = func(code uint32) component.ResultValue { return component.ResultValue{IsErr: true, Payload: code} }
)

func (h *host) cliOptions(v string) []component.Option {
	env := component.NewTypeTable()
	envFD := env.Func(nil, env.List(env.Tuple(component.Prim("string"), component.Prim("string"))))

	st := newStdioTypes()
	readFD := st.tbl.Func(nil, st.tbl.Tuple(st.bytes, st.done))
	writeFD := st.tbl.Func([]component.TypeRef{st.bytes}, st.done)

	envIface := iface("cli", "environment", v)
	exitIface := iface("cli", "exit", v)
	none := func(context.Context, []component.Value) ([]component.Value, error) {
		return []component.Value{nil}, nil
	}
	terminal := func(name, getter string) component.Option {
		tbl := component.NewTypeTable()
		fd := tbl.Func(nil, tbl.Option(tbl.Own(terminalTag)))
		return component.WithImportCustom(iface("cli", name, v), getter, none, fd, tbl.Resolver())
	}
	return []component.Option{
		component.WithImportCustom(envIface, "get-environment", h.getEnvironment, envFD, env.Resolver()),
		component.WithImport(envIface, "get-arguments", h.getArguments,
			nil, []component.TypeDesc{component.ListDesc{Element: component.Prim("string")}}),
		component.WithImport(envIface, "get-initial-cwd", h.getInitialCWD,
			nil, []component.TypeDesc{component.OptionDesc{Element: component.Prim("string")}}),

		component.WithImport(exitIface, "exit", exit, []component.TypeDesc{component.ResultDesc{}}, nil),
		component.WithImport(exitIface, "exit-with-code", exitWithCode, []component.TypeDesc{component.PrimitiveDesc{Prim: "u8"}}, nil),

		component.WithImportCustom(iface("cli", "stdin", v), "read-via-stream", h.readStdin(st), readFD, st.tbl.Resolver()),
		component.WithImportCustom(iface("cli", "stdout", v), "write-via-stream", h.writeVia(st, h.cfg.Stdout), writeFD, st.tbl.Resolver()),
		component.WithImportCustom(iface("cli", "stderr", v), "write-via-stream", h.writeVia(st, h.cfg.Stderr), writeFD, st.tbl.Resolver()),

		terminal("terminal-stdin", "get-terminal-stdin"),
		terminal("terminal-stdout", "get-terminal-stdout"),
		terminal("terminal-stderr", "get-terminal-stderr"),
	}
}

// terminalTag is the resource tag a terminal would be minted under. The host
// reports no terminal, so none ever is.
const terminalTag uint32 = 1

func (h *host) getEnvironment(context.Context, []component.Value) ([]component.Value, error) {
	out := make([]component.Value, 0, len(h.cfg.Env))
	for _, kv := range h.cfg.Env {
		k, val, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		out = append(out, []component.Value{k, val})
	}
	return []component.Value{out}, nil
}

func (h *host) getArguments(context.Context, []component.Value) ([]component.Value, error) {
	out := make([]component.Value, 0, 1+len(h.cfg.Args))
	out = append(out, "wazy")
	for _, a := range h.cfg.Args {
		out = append(out, a)
	}
	return []component.Value{out}, nil
}

func (h *host) getInitialCWD(context.Context, []component.Value) ([]component.Value, error) {
	if h.cfg.InitialCWD == "" {
		return []component.Value{nil}, nil
	}
	return []component.Value{h.cfg.InitialCWD}, nil
}

// exit ends the call with a *sys.ExitError: there is no process to end.
func exit(_ context.Context, args []component.Value) ([]component.Value, error) {
	rv, ok := args[0].(component.ResultValue)
	if !ok {
		return nil, fmt.Errorf("wasi:cli/exit.exit: status is %T, not a result", args[0])
	}
	if rv.IsErr {
		return nil, sys.NewExitError(1)
	}
	return nil, sys.NewExitError(0)
}

func exitWithCode(_ context.Context, args []component.Value) ([]component.Value, error) {
	code, ok := args[0].(uint32)
	if !ok {
		return nil, fmt.Errorf("wasi:cli/exit.exit-with-code: status-code is %T, not a u8", args[0])
	}
	return nil, sys.NewExitError(code)
}

// writeVia is stdout's or stderr's write-via-stream: it copies what the guest
// writes to the stream into w, and completes the future it returns once the
// guest drops the stream, or with error-code.io once w fails.
func (h *host) writeVia(st *stdioTypes, w io.Writer) component.HostFunc {
	return func(_ context.Context, args []component.Value) ([]component.Value, error) {
		r, ok := args[0].(*component.StreamReader)
		if !ok {
			return nil, fmt.Errorf("write-via-stream: data is %T, not a stream", args[0])
		}
		fw, fr, err := h.inst.NewFutureOf(&st.outcome, st.tbl.Resolver())
		if err != nil {
			return nil, err
		}
		buf := make([]byte, stdioChunk)
		var next func(component.CopyResult, uint32)
		next = func(res component.CopyResult, n uint32) {
			if n > 0 {
				if _, err := w.Write(buf[:n]); err != nil {
					if res != component.CopyDropped {
						r.Close()
					}
					settle(fw, resultErrCode(errCodeIO))
					return
				}
			}
			if res == component.CopyDropped {
				settle(fw, resultOk)
				return
			}
			r.ReadBytes(buf, next)
		}
		r.ReadBytes(buf, next)
		return []component.Value{fr}, nil
	}
}

// settle completes a future with v, then drops the host's end.
func settle(fw *component.FutureWriter, v component.Value) {
	fw.Set(v, func(component.CopyResult) { fw.Close() })
}

// stdinReader is the host's stdin, shared by every stream read-via-stream
// returns: each carries on where the last left off.
type stdinReader struct {
	mu  sync.Mutex
	r   io.Reader
	eof bool
}

// read reads the next chunk, reporting io.EOF once there is no more.
func (s *stdinReader) read(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.r == nil || s.eof {
		return 0, io.EOF
	}
	n, err := s.r.Read(p)
	if err == io.EOF {
		s.eof = true
	}
	return n, err
}

// readStdin is stdin's read-via-stream: a stream of what Stdin holds, read on
// a goroutine of its own a chunk at a time, as the guest takes each, and a
// future that completes once the stream ends.
func (h *host) readStdin(st *stdioTypes) component.HostFunc {
	return func(context.Context, []component.Value) ([]component.Value, error) {
		u8 := component.Prim("u8")
		sw, sr, err := h.inst.NewStreamOf(&u8, nil)
		if err != nil {
			return nil, err
		}
		fw, fr, err := h.inst.NewFutureOf(&st.outcome, st.tbl.Resolver())
		if err != nil {
			return nil, err
		}
		p := &stdinPump{h: h, w: sw, done: fw}
		p.fill()
		return []component.Value{[]component.Value{sr, fr}}, nil
	}
}

type stdinPump struct {
	h    *host
	w    *component.StreamWriter
	done *component.FutureWriter
	buf  []byte
}

// fill reads the next chunk off the scheduler, then offers it to the guest.
func (p *stdinPump) fill() {
	post := p.h.inst.Hold()
	go func() {
		if p.buf == nil {
			p.buf = make([]byte, stdioChunk)
		}
		n, err := p.h.stdin.read(p.buf)
		post(func() error {
			if n > 0 {
				p.offer(p.buf[:n], err)
				return nil
			}
			p.end(err)
			return nil
		})
	}()
}

// offer writes chunk to the stream, then ends it with err or reads on.
func (p *stdinPump) offer(chunk []byte, err error) {
	p.w.WriteBytes(chunk, func(res component.CopyResult, n uint32) {
		switch {
		case res == component.CopyDropped:
			settle(p.done, resultOk)
		case int(n) < len(chunk):
			p.offer(chunk[n:], err)
		case err != nil:
			p.end(err)
		default:
			p.fill()
		}
	})
}

// end closes the stream: cleanly at EOF, with error-code.io otherwise.
func (p *stdinPump) end(err error) {
	p.w.Close()
	if err == nil || err == io.EOF {
		settle(p.done, resultOk)
		return
	}
	settle(p.done, resultErrCode(errCodeIO))
}
