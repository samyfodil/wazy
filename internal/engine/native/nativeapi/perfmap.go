package nativeapi

import (
	"fmt"
	"os"
	"strconv"
	"sync"
)

var PerfMap *Perfmap

func init() {
	if PerfMapEnabled {
		pid := os.Getpid()
		filename := "/tmp/perf-" + strconv.Itoa(pid) + ".map"

		fh, err := os.OpenFile(filename, os.O_APPEND|os.O_RDWR|os.O_CREATE, 0o644)
		if err != nil {
			panic(err)
		}

		PerfMap = &Perfmap{fh: fh}
	}
}

// Perfmap holds perfmap entries to be flushed into a perfmap file.
type Perfmap struct {
	entries []entry
	// entriesMux guards entries, which a module's compile workers add to at once.
	entriesMux sync.Mutex
	mux        sync.Mutex
	fh         *os.File
}

type entry struct {
	index  int
	offset int64
	size   uint64
	name   string
}

func (f *Perfmap) Lock() {
	f.mux.Lock()
}

func (f *Perfmap) Unlock() {
	f.mux.Unlock()
}

// AddModuleEntry adds a perfmap entry into the perfmap file.
// index is the index of the function in the module, offset is the offset of the function in the module,
// size is the size of the function, and name is the name of the function.
//
// Note that the entries are not flushed into the perfmap file until Flush is called,
// and the entries are module-scoped; Perfmap must be locked until Flush is called.
func (f *Perfmap) AddModuleEntry(index int, offset int64, size uint64, name string) {
	f.entriesMux.Lock()
	defer f.entriesMux.Unlock()
	f.entries = append(f.entries, entry{index: index, offset: offset, size: size, name: name})
}

// Flush writes the perfmap entries into the perfmap file where the entries are adjusted by the given `addr` and `functionOffsets`.
func (f *Perfmap) Flush(addr uintptr, functionOffsets []int) {
	defer func() {
		_ = f.fh.Sync()
	}()

	for _, e := range f.entries {
		if _, err := f.fh.WriteString(fmt.Sprintf("%x %s %s\n",
			uintptr(e.offset)+addr+uintptr(functionOffsets[e.index]),
			strconv.FormatUint(e.size, 16),
			e.name,
		)); err != nil {
			panic(err)
		}
	}
	f.entries = f.entries[:0]
}

// ClearFunction drops the entries not yet flushed for the function at index, whose code is being laid out
// again. Other functions' entries stay: a module's are flushed together.
func (f *Perfmap) ClearFunction(index int) {
	f.entriesMux.Lock()
	defer f.entriesMux.Unlock()
	kept := f.entries[:0]
	for _, e := range f.entries {
		if e.index != index {
			kept = append(kept, e)
		}
	}
	f.entries = kept
}

// Entries are entries taken from a Perfmap for code that is not at its address yet: see Take.
type Entries []entry

// Take removes the entries not yet flushed and returns them, for code compiled apart from a module's
// executable, whose address is known only once it is mapped: see WriteAt. Perfmap must be locked from
// the compile to Take, as until Flush.
func (f *Perfmap) Take() Entries {
	f.entriesMux.Lock()
	defer f.entriesMux.Unlock()
	es := Entries(append([]entry(nil), f.entries...))
	f.entries = f.entries[:0]
	return es
}

// WriteAt writes entries Take returned for one function's code, now at addr.
func (f *Perfmap) WriteAt(es Entries, addr uintptr) {
	for _, e := range es {
		f.AddEntry(addr+uintptr(e.offset), e.size, e.name)
	}
}

// AddEntry writes a perfmap entry directly into the perfmap file, not using the entries.
func (f *Perfmap) AddEntry(addr uintptr, size uint64, name string) {
	_, err := f.fh.WriteString(fmt.Sprintf("%x %s %s\n",
		addr,
		strconv.FormatUint(size, 16),
		name,
	))
	if err != nil {
		panic(err)
	}
}
