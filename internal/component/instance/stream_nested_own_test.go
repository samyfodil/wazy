package instance

import (
	"context"
	_ "embed"
	"encoding/binary"
	"testing"

	"github.com/samyfodil/wazy"
	"github.com/samyfodil/wazy/internal/component/abi"
	cbinary "github.com/samyfodil/wazy/internal/component/binary"
)

//go:embed testdata/async/future_nested_own.wasm
var futureNestedOwnWasm []byte

//go:embed testdata/async/future_nested_own_new.wasm
var futureNestedOwnNewWasm []byte

// nestedOwnElem is result<option<own<0>>, u8>, wasi:http 0.3's trailers shape, as types 0..2 of a resolver.
func nestedOwnElem() (cbinary.TypeDesc, abi.Resolver) {
	idx := func(i uint32) cbinary.TypeRef { return cbinary.TypeRef{TypeIndex: &i} }
	opt, own := idx(1), idx(2)
	types := []cbinary.TypeDesc{
		cbinary.ResultDesc{Ok: &opt, Err: &cbinary.TypeRef{Primitive: "u8"}},
		cbinary.OptionDesc{Element: own},
		cbinary.OwnDesc{ResourceType: 0},
	}
	return types[0], func(i uint32) cbinary.TypeDesc { return types[i] }
}

// A copy moves each own nested in an element out of the writer's table and into the reader's, as it does one
// at the top level.
func TestGuestBuffer_NestedOwnMoves(t *testing.T) {
	_, mod := memModule(t)
	elem, resolve := nestedOwnElem()
	writer := &Instance{resources: newHandleTable()}
	reader := &Instance{resources: newHandleTable()}
	h := writer.resources.NewOwn(0, 42)

	mem := mod.Memory()
	mem.WriteByte(0, 0)
	mem.WriteByte(4, 1)
	mem.WriteUint32Le(8, h)
	src, err := newGuestBuffer(writer, mod, abi.Realloc{}, resolve, elem, 12, 4, false, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := newGuestBuffer(reader, mod, abi.Realloc{}, resolve, elem, 12, 4, false, 16, 1)
	if err != nil {
		t.Fatal(err)
	}
	vs, err := src.read(1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.resources.Rep(0, h); err == nil {
		t.Fatal("the writer still holds the handle it wrote")
	}
	if err := dst.write(vs); err != nil {
		t.Fatal(err)
	}
	b, _ := mem.Read(16, 12)
	if b[0] != 0 || b[4] != 1 {
		t.Fatalf("read back %v, want ok(some(_))", b)
	}
	if rep, err := reader.resources.TakeOwn(0, binary.LittleEndian.Uint32(b[8:])); err != nil || rep != 42 {
		t.Fatalf("the reader's handle names (%d, %v), want (42, nil)", rep, err)
	}

	// A handle the writer does not own fails the copy.
	mem.WriteUint32Le(8, h)
	src, err = newGuestBuffer(writer, mod, abi.Realloc{}, resolve, elem, 12, 4, false, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.read(1); err == nil {
		t.Fatal("read of a handle the writer no longer holds succeeded")
	}
}

// issue #137: a guest writes a future whose value holds an own below the top level, and the host reads it.
func TestFuture_NestedOwnGuestToHost(t *testing.T) {
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)

	inst, err := Instantiate(ctx, r, futureNestedOwnNewWasm)
	if err != nil {
		t.Fatalf("Instantiate the reproducer: %v", err)
	}
	if _, err := inst.Call(ctx, "f"); err != nil {
		t.Fatalf("Call(f): %v", err)
	}
	inst.Close(ctx)

	inst, err = Instantiate(ctx, r, futureNestedOwnWasm)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close(ctx)
	out, err := inst.Call(ctx, "run")
	if err != nil {
		t.Fatalf("Call(run): %v", err)
	}
	reader, ok := out[0].(*FutureReader)
	if !ok {
		t.Fatalf("run returned %T, want *FutureReader", out[0])
	}
	var got abi.Value
	res := CopyResult(^uint32(0))
	reader.Get(func(r CopyResult, v abi.Value) { res, got = r, v })
	if res != CopyCompleted {
		t.Fatalf("host Get = %v, want CopyCompleted", res)
	}
	if rv, ok := got.(abi.ResultValue); !ok || rv.IsErr || rv.Payload != uint32(42) {
		t.Fatalf("host got %#v, want ok(some(42))", got)
	}
	if _, err := inst.Call(ctx, "rep"); err == nil {
		t.Fatal("the guest's handle still names its resource after the future moved it")
	}
}

//go:embed testdata/async/future_nested_host_own.wasm
var futureNestedHostOwnWasm []byte

// The own nested in the future is of a resource the host provides, which is the shape wasi:http 0.3's trailers
// future has.
func TestFuture_NestedHostOwnGuestToHost(t *testing.T) {
	const tag, rep = 9, 7
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)
	make := WithImport("acme:api/host", "make", func(context.Context, []abi.Value) ([]abi.Value, error) {
		return []abi.Value{uint32(rep)}, nil
	}, nil, []cbinary.TypeDesc{cbinary.OwnDesc{ResourceType: tag}})
	inst, err := Instantiate(ctx, r, futureNestedHostOwnWasm, make, WithResourceTag("acme:api/host", "fields", tag))
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close(ctx)
	out, err := inst.Call(ctx, "run")
	if err != nil {
		t.Fatalf("Call(run): %v", err)
	}
	reader, ok := out[0].(*FutureReader)
	if !ok {
		t.Fatalf("run returned %T, want *FutureReader", out[0])
	}
	var got abi.Value
	res := CopyResult(^uint32(0))
	reader.Get(func(r CopyResult, v abi.Value) { res, got = r, v })
	if res != CopyCompleted {
		t.Fatalf("host Get = %v, want CopyCompleted", res)
	}
	if rv, ok := got.(abi.ResultValue); !ok || rv.IsErr || rv.Payload != uint32(rep) {
		t.Fatalf("host got %#v, want ok(some(%d))", got, rep)
	}
	if _, err := inst.Call(ctx, "drop"); err == nil {
		t.Fatal("the guest's handle still names its resource after the future moved it")
	}
}
