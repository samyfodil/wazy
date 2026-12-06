package wasip3

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	mrand "math/rand/v2"

	"github.com/samyfodil/wazy/component"
)

// maxRandomBytes caps one get-random-bytes: max-len is the guest's, and the
// host is not obliged to allocate whatever it asks.
const maxRandomBytes = 1 << 20

func randomOptions(v string) []component.Option {
	u64 := []component.TypeDesc{component.PrimitiveDesc{Prim: "u64"}}
	bytes := []component.TypeDesc{component.ListDesc{Element: component.Prim("u8")}}
	secure := iface("random", "random", v)
	insecure := iface("random", "insecure", v)
	return []component.Option{
		component.WithImport(secure, "get-random-bytes", randomBytes(rand.Read), u64, bytes),
		component.WithImport(secure, "get-random-u64", randomU64(rand.Read), nil, u64),
		component.WithImport(insecure, "get-insecure-random-bytes", randomBytes(insecureRead), u64, bytes),
		component.WithImport(insecure, "get-insecure-random-u64", randomU64(insecureRead), nil, u64),
		component.WithImport(iface("random", "insecure-seed", v), "get-insecure-seed", insecureSeed,
			nil, []component.TypeDesc{component.TupleDesc{Elements: []component.TypeRef{component.Prim("u64"), component.Prim("u64")}}}),
	}
}

func insecureRead(p []byte) (int, error) {
	for i := 0; i < len(p); i += 8 {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], mrand.Uint64())
		copy(p[i:], b[:])
	}
	return len(p), nil
}

func randomBytes(read func([]byte) (int, error)) component.HostFunc {
	return func(_ context.Context, args []component.Value) ([]component.Value, error) {
		n, ok := args[0].(uint64)
		if !ok {
			return nil, fmt.Errorf("get-random-bytes: max-len is %T, not a u64", args[0])
		}
		b := make([]byte, min(n, maxRandomBytes))
		if _, err := read(b); err != nil {
			return nil, err
		}
		return []component.Value{b}, nil
	}
}

func randomU64(read func([]byte) (int, error)) component.HostFunc {
	return func(context.Context, []component.Value) ([]component.Value, error) {
		var b [8]byte
		if _, err := read(b[:]); err != nil {
			return nil, err
		}
		return []component.Value{binary.LittleEndian.Uint64(b[:])}, nil
	}
}

func insecureSeed(context.Context, []component.Value) ([]component.Value, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	return []component.Value{[]component.Value{binary.LittleEndian.Uint64(b[:8]), binary.LittleEndian.Uint64(b[8:])}}, nil
}
