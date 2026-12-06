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

//go:embed testdata/resource_export_alias.wasm
var resourceExportAliasWasm []byte

// A resource's builtins tag its handles alike whichever of its names they are given.
func TestResource_ExportAliasNamesTheSameResource(t *testing.T) {
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)
	inst, err := Instantiate(ctx, r, resourceExportAliasWasm)
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close(ctx)
	out, err := inst.Call(ctx, "run")
	if err != nil {
		t.Fatalf("Call(run): %v", err)
	}
	if out[0] != uint32(42) {
		t.Fatalf("run = %v, want 42", out[0])
	}
}

//go:embed testdata/async/future_host_own_import.wasm
var futureHostOwnImportWasm []byte

// A future holding an own of a host resource crosses host imports declared in the host's own types, where a
// resource is named by its tag, each way: the guest writes one the host's import reads, and reads one the
// host created.
func TestFuture_NestedHostOwnThroughHostTypes(t *testing.T) {
	const tag, rep = 9, 7
	ctx := context.Background()
	r := wazy.NewRuntime(ctx)
	defer r.Close(ctx)

	// Host types: 0 future<1>, 1 result<2, u8>, 2 option<3>, 3 own<fields>.
	idx := func(i uint32) cbinary.TypeRef { return cbinary.TypeRef{TypeIndex: &i} }
	types := []cbinary.TypeDesc{
		cbinary.FutureDesc{Element: &[]cbinary.TypeRef{idx(1)}[0]},
		cbinary.ResultDesc{Ok: &[]cbinary.TypeRef{idx(2)}[0], Err: &cbinary.TypeRef{Primitive: "u8"}},
		cbinary.OptionDesc{Element: idx(3)},
		cbinary.OwnDesc{ResourceType: tag},
	}
	resolve := func(i uint32) cbinary.TypeDesc { return types[i] }

	var got abi.Value
	res := CopyResult(^uint32(0))
	sink := WithImportCustom("acme:api/host", "sink", func(_ context.Context, args []abi.Value) ([]abi.Value, error) {
		reader, ok := args[0].(*FutureReader)
		if !ok {
			t.Fatalf("sink arg is %T, want *FutureReader", args[0])
		}
		reader.Get(func(r CopyResult, v abi.Value) { res, got = r, v })
		return nil, nil
	}, cbinary.FuncDesc{Params: []cbinary.FuncParam{{Name: "f", Type: idx(0)}}}, resolve)
	make := WithImport("acme:api/host", "make", func(context.Context, []abi.Value) ([]abi.Value, error) {
		return []abi.Value{uint32(rep)}, nil
	}, nil, []cbinary.TypeDesc{cbinary.OwnDesc{ResourceType: tag}})
	var dropped []uint32
	dtor := WithHostResourceDtor(tag, func(_ context.Context, rep uint32) error {
		dropped = append(dropped, rep)
		return nil
	})
	inst, err := Instantiate(ctx, r, futureHostOwnImportWasm, sink, make, dtor, WithResourceTag("acme:api/host", "fields", tag))
	if err != nil {
		t.Fatalf("Instantiate: %v", err)
	}
	defer inst.Close(ctx)

	if _, err := inst.Call(ctx, "run"); err != nil {
		t.Fatalf("Call(run): %v", err)
	}
	if res != CopyCompleted {
		t.Fatalf("sink's Get = %v, want CopyCompleted", res)
	}
	if rv, ok := got.(abi.ResultValue); !ok || rv.IsErr || rv.Payload != uint32(rep) {
		t.Fatalf("sink got %#v, want ok(some(%d))", got, rep)
	}

	w, reader, err := inst.NewFutureOf(&[]cbinary.TypeRef{idx(1)}[0], resolve)
	if err != nil {
		t.Fatalf("NewFutureOf: %v", err)
	}
	w.Set(abi.ResultValue{Payload: uint32(rep + 1)}, func(CopyResult) {})
	out, err := inst.Call(ctx, "take", reader)
	if err != nil {
		t.Fatalf("Call(take): %v", err)
	}
	if out[0] != uint32(1) {
		t.Fatalf("take read option case %v, want 1 (some)", out[0])
	}
	if len(dropped) != 1 || dropped[0] != rep+1 {
		t.Fatalf("dropped %v, want [%d]: the guest's handle did not name the host's resource", dropped, rep+1)
	}
}
