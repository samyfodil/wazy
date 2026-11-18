package frontend

import (
	"testing"

	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

func TestVsRunLoads(t *testing.T) {
	load := []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Load, 2, 0x80, 0x01} // offset 128, two LEB bytes
	var run []byte
	for range 3 {
		run = append(run, load...)
		run = append(run, wasm.OpcodeI32Add, wasm.OpcodeNop)
	}
	run = append(run, wasm.OpcodeI32Const, 0x7f, wasm.OpcodeDrop, wasm.OpcodeLocalTee, 1, wasm.OpcodeLocalSet, 2)

	for _, tc := range []struct {
		name  string
		body  []byte
		pc    int
		end   int
		loads int
	}{
		{name: "stops before a branch", body: append(append([]byte{}, run...), wasm.OpcodeBr, 0), end: len(run), loads: 3},
		{name: "runs to the body's end", body: append(append([]byte{}, run...), load...), end: len(run) + len(load), loads: 4},
		{name: "from inside the run", body: append(append([]byte{}, run...), load...), pc: len(load), end: len(run) + len(load), loads: 3},
		{name: "an i64 op ends it", body: append(append(append([]byte{}, load...), wasm.OpcodeI64Add), load...), end: len(load), loads: 1},
		{name: "a multi-memory load ends it", body: []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeI32Load, 0x42, 0, 0}, end: 2},
		{name: "a truncated immediate ends it", body: []byte{wasm.OpcodeLocalGet, 0, wasm.OpcodeLocalGet, 0x80}, end: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			end, loads := vsRunLoads(tc.body, tc.pc)
			require.Equal(t, tc.end, end)
			require.Equal(t, tc.loads, loads)
		})
	}
}
