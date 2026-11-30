package backend_test

import (
	"context"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/samyfodil/wazy/api"
	"github.com/samyfodil/wazy/internal/engine/native/backend"
	"github.com/samyfodil/wazy/internal/engine/native/frontend"
	"github.com/samyfodil/wazy/internal/engine/native/nativeapi"
	"github.com/samyfodil/wazy/internal/engine/native/ssa"
	"github.com/samyfodil/wazy/internal/engine/native/testcases"
	"github.com/samyfodil/wazy/internal/testing/require"
	"github.com/samyfodil/wazy/internal/wasm"
)

// finalized compiles m's first function and returns its finalized machine code.
func finalized(t *testing.T, m *wasm.Module) string {
	require.NoError(t, m.Validate(api.CoreFeaturesV2))
	ssab := ssa.NewBuilder()
	offset := nativeapi.NewModuleContextOffsetData(m, false)
	fc := frontend.NewFrontendCompiler(m, ssab, &offset, false, false)
	machine := newMachine()
	machine.DisableStackCheck()
	be := backend.NewCompiler(context.Background(), machine, ssab)
	code := &m.CodeSection[0]
	fc.Init(0, m.FunctionSection[0], &m.TypeSection[m.FunctionSection[0]], code.LocalTypes, code.Body, false, 0)
	fc.LowerToSSA()
	ssab.RunPasses()
	be.Lower()
	be.RegAlloc()
	require.NoError(t, be.Finalize(context.Background()))
	return be.Format()
}

// TestStackPhiPassedToItself compiles a loop carrying more values than there are registers, each trip
// passing all but one of them back to themselves, and checks that none is reloaded from its stack slot
// only to be stored straight back, nor, on entering the loop, copied from one slot to another.
func TestStackPhiPassedToItself(t *testing.T) {
	// Each pattern captures the register, then the slot.
	var load, store *regexp.Regexp
	switch runtime.GOARCH {
	case "amd64":
		load = regexp.MustCompile(`^\tmovq (?P<slot>-?\d+\(%rsp\)), (?P<reg>%\w+)$`)
		store = regexp.MustCompile(`^\tmov\.q (?P<reg>%\w+), (?P<slot>-?\d+\(%rsp\))$`)
	case "arm64":
		load = regexp.MustCompile(`^\tldr (?P<reg>\w+), (?P<slot>\[sp, #0x[0-9a-f]+\])$`)
		store = regexp.MustCompile(`^\tstr (?P<reg>\w+), (?P<slot>\[sp, #0x[0-9a-f]+\])$`)
	default:
		t.Skip()
	}
	regSlot := func(re *regexp.Regexp, line string) string {
		m := re.FindStringSubmatch(line)
		if m == nil {
			return ""
		}
		return m[re.SubexpIndex("reg")] + " " + m[re.SubexpIndex("slot")]
	}
	code := finalized(t, testcases.DispatchLoop.Module)
	lines := strings.Split(code, "\n")
	label := regexp.MustCompile(`^L\d+ \(SSA Block: blk(\d+)\):$`)
	var stores, roundTrips, slotToSlot int
	inEntry := false
	for i := 1; i < len(lines); i++ {
		if m := label.FindStringSubmatch(strings.TrimSpace(lines[i])); m != nil {
			inEntry = m[1] == "0"
		}
		s := regSlot(store, lines[i])
		if s == "" {
			continue
		}
		stores++
		l := regSlot(load, lines[i-1])
		switch {
		case l == s:
			roundTrips++
		case inEntry && l != "" && strings.Fields(l)[0] == strings.Fields(s)[0]:
			slotToSlot++
		}
	}
	require.True(t, stores > 0, "the values should not all fit in registers:\n%s", code)
	require.Equal(t, 0, roundTrips, "%s", code)
	// The values computed before the loop spill to the slots of the loop's parameters they start, so the
	// entry block copies none from a slot of its own into one of those.
	require.Equal(t, 0, slotToSlot, "%s", code)
}
