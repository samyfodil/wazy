package leb128

import (
	"bytes"
	"math"
	"testing"

	"github.com/samyfodil/wazy/internal/testing/require"
)

func TestSignedLEB128ChecksTopUnusedBit(t *testing.T) {
	for _, raw := range [][]byte{
		{0xff, 0xff, 0xff, 0xff, 0x3f},
		{0xff, 0xff, 0xff, 0xff, 0x47},
		{0x80, 0x80, 0x80, 0x80, 0x40},
	} {
		_, _, err := LoadInt32(raw)
		require.Error(t, err)
		_, _, err = DecodeInt32(bytes.NewReader(raw))
		require.Error(t, err)
	}

	for _, v := range []int32{math.MinInt32, -1, 0, 1, math.MaxInt32} {
		enc := EncodeInt32(v)
		got, _, err := LoadInt32(enc)
		require.NoError(t, err)
		require.Equal(t, v, got)
	}

	bad33 := []byte{0x80, 0x80, 0x80, 0x80, 0x40}
	_, _, err := LoadInt33AsInt64(bad33)
	require.Error(t, err)
	_, _, err = DecodeInt33AsInt64(bytes.NewReader(bad33))
	require.Error(t, err)

	bad64 := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x3f}
	_, _, err = LoadInt64(bad64)
	require.Error(t, err)
	_, _, err = DecodeInt64(bytes.NewReader(bad64))
	require.Error(t, err)

	for _, v := range []int64{math.MinInt64, -1, 0, 1, math.MaxInt64} {
		enc := EncodeInt64(v)
		got, _, err := LoadInt64(enc)
		require.NoError(t, err)
		require.Equal(t, v, got)
	}
}
