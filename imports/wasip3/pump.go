package wasip3

import (
	"io"

	"github.com/samyfodil/wazy/component"
)

// pump writes what read gives to w, a chunk at a time. Each read runs off
// the scheduler, so a slow source holds up no guest. end runs once: with
// read's error, or nil at the source's end or once the guest drops the
// stream.
type pump struct {
	inst *component.Instance
	read func([]byte) (int, error)
	w    *component.StreamWriter
	end  func(err error)
	buf  []byte
}

func (p *pump) start() {
	p.buf = make([]byte, stdioChunk)
	p.fill()
}

func (p *pump) fill() {
	post := p.inst.Hold()
	go func() {
		n, err := p.read(p.buf)
		post(func() error {
			if n > 0 {
				p.offer(p.buf[:n], err)
			} else {
				p.finish(err)
			}
			return nil
		})
	}()
}

func (p *pump) offer(chunk []byte, err error) {
	p.w.WriteBytes(chunk, func(res component.CopyResult, n uint32) {
		switch {
		case res == component.CopyDropped:
			p.finish(nil)
		case int(n) < len(chunk):
			p.offer(chunk[n:], err)
		case err != nil:
			p.finish(err)
		default:
			p.fill()
		}
	})
}

func (p *pump) finish(err error) {
	p.w.Close()
	if err == io.EOF {
		err = nil
	}
	p.end(err)
}

// drain hands what the guest writes to r to write, until the guest drops r;
// then end runs with nil. If write fails, r is closed and end runs with the
// error.
func drain(r *component.StreamReader, write func([]byte) error, end func(err error)) {
	drainAsync(r, func(p []byte, done func(error)) { done(write(p)) }, end)
}

// drainAsync is drain for a write that reports later, as one run off the
// scheduler does. The next read waits for it.
func drainAsync(r *component.StreamReader, write func(p []byte, done func(error)), end func(err error)) {
	buf := make([]byte, stdioChunk)
	var next func(component.CopyResult, uint32)
	next = func(res component.CopyResult, n uint32) {
		after := func(err error) {
			switch {
			case err != nil:
				if res != component.CopyDropped {
					r.Close()
				}
				end(err)
			case res == component.CopyDropped:
				end(nil)
			default:
				r.ReadBytes(buf, next)
			}
		}
		if n == 0 {
			after(nil)
			return
		}
		write(buf[:n], after)
	}
	r.ReadBytes(buf, next)
}

// newStream and newFuture make a host-written stream or future of a type
// this package built, which only a bug here can leave unresolvable.
func newStream(inst *component.Instance, elem *component.TypeRef, r component.Resolver) (*component.StreamWriter, *component.StreamReader) {
	w, rd, err := inst.NewStreamOf(elem, r)
	if err != nil {
		panic("wasip3: " + err.Error())
	}
	return w, rd
}

func newFuture(inst *component.Instance, elem *component.TypeRef, r component.Resolver) (*component.FutureWriter, *component.FutureReader) {
	w, rd, err := inst.NewFutureOf(elem, r)
	if err != nil {
		panic("wasip3: " + err.Error())
	}
	return w, rd
}
