package native

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"

	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/filecache"
	"github.com/samyfodil/wazy/internal/wasm"
)

// tierMagic starts every tier cache entry, and is part of its key: change it when the layout changes.
var tierMagic = []byte{'T', 'I', 'E', 'R', '1'}

// tierCacheKey returns the key of the file cache entry that keeps module's optimized code, next to the
// one keeping its compiled module.
func tierCacheKey(module *wasm.Module) (ret filecache.Key) {
	k := fileCacheKey(module)
	s := sha256.New()
	s.Write(k[:])
	s.Write(tierMagic)
	s.Sum(ret[:0])
	return
}

// saveTierCode has the file cache keep all of cm's optimized code, so that the next process to compile
// the module starts with it.
func (e *engine) saveTierCode(cm *compiledModule) {
	if e.fileCache == nil || filecache.ReadOnly(e.fileCache) {
		return
	}
	t := cm.tier
	t.mu.Lock()
	codes := t.code
	t.mu.Unlock()
	// A cache that fails to keep it costs only the next process its head start.
	if err := e.fileCache.Add(tierCacheKey(cm.module), bytes.NewReader(serializeTierCode(e.wazyVersion, codes))); err != nil && nativeapi.PrintTiering {
		fmt.Fprintf(os.Stderr, "tier: cache: %v\n", err)
	}
}

// loadTierCode returns the optimized code the file cache keeps for module, or nothing if it keeps none
// that fits it.
func (e *engine) loadTierCode(module *wasm.Module) []tierCode {
	if e.fileCache == nil {
		return nil
	}
	key := tierCacheKey(module)
	r, ok, err := e.fileCache.Get(key)
	if !ok || err != nil {
		return nil
	}
	b, err := io.ReadAll(r)
	r.Close()
	if err != nil {
		return nil
	}
	codes, err := deserializeTierCode(e.wazyVersion, module, b)
	if err != nil {
		if nativeapi.PrintTiering {
			fmt.Fprintf(os.Stderr, "tier: cache: %v\n", err)
		}
		if filecache.ReadOnly(e.fileCache) {
			return nil
		}
		// The next process tries again if this one cannot drop the entry.
		if err := e.fileCache.Delete(key); err != nil && nativeapi.PrintTiering {
			fmt.Fprintf(os.Stderr, "tier: cache: %v\n", err)
		}
		return nil
	}
	return codes
}

// serializeTierCode lays codes out as: tierMagic, the wazy version, the number of functions, then for
// each its index, code, calls and source offsets, and last a checksum of all that.
func serializeTierCode(wazyVersion string, codes []tierCode) []byte {
	b := append([]byte(nil), tierMagic...)
	u32 := func(v uint32) { b = binary.LittleEndian.AppendUint32(b, v) }
	u64 := func(v uint64) { b = binary.LittleEndian.AppendUint64(b, v) }
	u32(uint32(len(wazyVersion)))
	b = append(b, wazyVersion...)
	u32(uint32(len(codes)))
	for _, c := range codes {
		u32(c.index)
		u32(uint32(len(c.body)))
		b = append(b, c.body...)
		u32(uint32(len(c.rels)))
		for _, r := range c.rels {
			u64(uint64(r.Offset))
			u32(uint32(r.FuncRef))
			tail := byte(0)
			if r.IsTailCall {
				tail = 1
			}
			b = append(b, tail)
		}
		u32(uint32(len(c.srcInfos)))
		for _, s := range c.srcInfos {
			u64(uint64(s.ExecutableOffset))
			u64(uint64(s.SourceOffset))
		}
	}
	return binary.LittleEndian.AppendUint32(b, crc32.Checksum(b, crc))
}

var errTierCache = errors.New("tier cache entry does not fit the module")

// deserializeTierCode reads what serializeTierCode wrote, and fails unless it was written by this
// version of wazy for module.
func deserializeTierCode(wazyVersion string, module *wasm.Module, b []byte) ([]tierCode, error) {
	if len(b) < len(tierMagic)+4 || !bytes.Equal(b[:len(tierMagic)], tierMagic) {
		return nil, errTierCache
	}
	end := len(b) - 4
	if crc32.Checksum(b[:end], crc) != binary.LittleEndian.Uint32(b[end:]) {
		return nil, errTierCache
	}
	b = b[len(tierMagic):end]
	bad := false
	take := func(n uint64) []byte {
		if bad || n > uint64(len(b)) {
			bad = true
			return nil
		}
		v := b[:n]
		b = b[n:]
		return v
	}
	u32 := func() uint32 {
		if v := take(4); v != nil {
			return binary.LittleEndian.Uint32(v)
		}
		return 0
	}
	u64 := func() uint64 {
		if v := take(8); v != nil {
			return binary.LittleEndian.Uint64(v)
		}
		return 0
	}
	if string(take(uint64(u32()))) != wazyVersion {
		return nil, errTierCache
	}
	fns := uint32(len(module.CodeSection))
	importedFns := module.ImportFunctionCount
	// count reads a number of entries of size bytes each, which must fit in what is left.
	count := func(size int) int {
		n := u32()
		if uint64(n)*uint64(size) > uint64(len(b)) {
			bad = true
			return 0
		}
		return int(n)
	}
	codes := make([]tierCode, count(12))
	for k := range codes {
		c := &codes[k]
		c.index = u32()
		c.body = take(uint64(u32()))
		if c.index >= fns {
			return nil, errTierCache
		}
		c.rels = make([]backend.RelocationInfo, count(13))
		for i := range c.rels {
			r := &c.rels[i]
			r.Offset = int64(u64())
			r.FuncRef = ssa.FuncRef(u32())
			tail := take(1)
			r.IsTailCall = tail != nil && tail[0] == 1
			if r.Offset < 0 || r.Offset+4 > int64(len(c.body)) || uint32(r.FuncRef) < importedFns || uint32(r.FuncRef)-importedFns >= fns {
				return nil, errTierCache
			}
		}
		c.srcInfos = make([]backend.SourceOffsetInfo, count(16))
		for i := range c.srcInfos {
			c.srcInfos[i] = backend.SourceOffsetInfo{ExecutableOffset: int64(u64()), SourceOffset: ssa.SourceOffset(u64())}
		}
	}
	if bad || len(b) != 0 {
		return nil, errTierCache
	}
	return codes, nil
}
