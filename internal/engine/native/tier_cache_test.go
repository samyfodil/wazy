package native

import (
	"testing"

	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

func TestTierCodeSerialization(t *testing.T) {
	module := &wasm.Module{ImportFunctionCount: 1, CodeSection: make([]wasm.Code, 3)}
	codes := []tierCode{
		{
			index: 2, body: []byte{1, 2, 3, 4, 5, 6, 7, 8},
			rels:     []backend.RelocationInfo{{Offset: 4, FuncRef: 1}, {Offset: 0, FuncRef: 3, IsTailCall: true}},
			srcInfos: []backend.SourceOffsetInfo{{ExecutableOffset: 4, SourceOffset: 100}},
		},
		{index: 0, body: []byte{9, 9, 9, 9}},
	}
	b := serializeTierCode("v1", codes)
	got, err := deserializeTierCode("v1", module, b)
	require.NoError(t, err)
	require.Equal(t, len(codes), len(got))
	for i := range codes {
		require.Equal(t, codes[i].index, got[i].index)
		require.Equal(t, codes[i].body, got[i].body)
		require.Equal(t, len(codes[i].rels), len(got[i].rels))
		for j := range codes[i].rels {
			require.Equal(t, codes[i].rels[j], got[i].rels[j])
		}
		require.Equal(t, len(codes[i].srcInfos), len(got[i].srcInfos))
		for j := range codes[i].srcInfos {
			require.Equal(t, codes[i].srcInfos[j], got[i].srcInfos[j])
		}
	}

	t.Run("another version", func(t *testing.T) {
		_, err := deserializeTierCode("v2", module, b)
		require.Equal(t, errTierCache, err)
	})
	t.Run("truncated", func(t *testing.T) {
		for n := range len(b) {
			_, err := deserializeTierCode("v1", module, b[:n])
			require.Equal(t, errTierCache, err)
		}
	})
	t.Run("corrupted", func(t *testing.T) {
		for i := range b {
			c := append([]byte(nil), b...)
			c[i] ^= 0x40
			_, err := deserializeTierCode("v1", module, c)
			require.Equal(t, errTierCache, err)
		}
	})
	t.Run("another module", func(t *testing.T) {
		_, err := deserializeTierCode("v1", &wasm.Module{ImportFunctionCount: 1, CodeSection: make([]wasm.Code, 2)}, b)
		require.Equal(t, errTierCache, err)
	})
}
