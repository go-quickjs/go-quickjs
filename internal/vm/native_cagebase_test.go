//go:build quickjs_jit && !android && !ios && amd64 && (linux || windows) && !quickjs_nativelayout

package vm

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// cageCheckEnv has every native context of the process dispatch through
// copies of the handlers' tables whose entries ask, before they go on in the
// handler, whether R14 holds the cage's base, as the handlers take it to
// (nativegen's cageReg), and stop the process where it does not. A jump
// from anywhere is seen so that goes through a table: another handler's, a
// return of Go's, baseline code's and a level's of optimized code. What
// jumps by an address of its own -- a handler to one laid next to it, baseline
// code to one of the plain dispatcher -- is not.
const cageCheckEnv = "QJS_TEST_CAGEBASE"

// cageCheckCode keeps the copies' code.
var cageCheckCode *jit.RawCode

func init() {
	if os.Getenv(cageCheckEnv) == "" {
		return
	}
	// words is past every table's slots.
	const words = 1024
	copyOf := func(addr uintptr) *[words]uintptr {
		t := *(*[words]uintptr)(nativePtr(&addr))
		return &t
	}
	plain, feedback, typed := copyOf(nativePlain.addr), copyOf(nativeFeedback.addr), copyOf(nativeTyped.addr)
	bl, typedBL := copyOf(nativeBaselineTable), copyOf(nativeTypedBaselineTable)
	entries := slices.Concat(plain[:256], feedback[:256], typed[:256],
		bl[blHandlerBase:][:256], typedBL[blTypedHandlerBase:][:256])
	a := new(amd64.Asm)
	at := map[uintptr]amd64.Label{} // one for a handler, which several tables name
	for _, to := range entries {
		if _, ok := at[to]; ok {
			continue
		}
		ok, word := a.NewLabel(), a.NewLabel()
		a.Align(16)
		l := a.NewLabel()
		at[to] = l
		a.Bind(l)
		a.CmpMem(amd64.R14, amd64.RDI, int32(unsafe.Offsetof(nativeCtx{}.cageBase)), true)
		a.Jcc(amd64.CondE, ok)
		a.Ud2()
		a.Bind(ok)
		a.JmpLabelMem(word)
		a.Align(8)
		a.Bind(word)
		a.Quad(uint64(to))
	}
	code, err := a.Finish()
	if err != nil {
		panic(err)
	}
	if cageCheckCode, err = jit.PlaceRaw(jit.NewArena(), code); err != nil {
		panic(err)
	}
	for i, to := range entries {
		p := cageCheckCode.Base() + uintptr(a.Offset(at[to]))
		if entries[i] == nativeExitAddr {
			p = nativeExitAddr // by which Go tells an operation of no handler
		}
		switch k := i % 256; i / 256 {
		case 0:
			plain[k] = p
		case 1:
			feedback[k] = p
		case 2:
			typed[k] = p
		case 3:
			bl[blHandlerBase+k] = p
		case 4:
			typedBL[blTypedHandlerBase+k] = p
		}
	}
	addr := func(t *[words]uintptr) uintptr { return uintptr(unsafe.Pointer(t)) }
	// The interpreter's tables name the baseline ones and the other way
	// round, each in the slot by the handlers' base.
	feedback[blHandlerBase-1], bl[blHandlerBase-1], bl[blHandlerBase+256] = addr(bl), addr(bl), addr(feedback)
	typedBL[blTypedHandlerBase+256] = addr(typed)
	nativePlain.addr, nativeFeedback.addr, nativeTyped.addr = addr(plain), addr(feedback), addr(typed)
	nativeBaselineTable, nativeTypedBaselineTable = addr(bl), addr(typedBL)
	blLayout.BLTable = uint64(nativeBaselineTable)
	cageCheckTables = []*[words]uintptr{plain, feedback, typed, bl, typedBL}
}

// cageCheckTables keeps the copies, which native code has the addresses of.
var cageCheckTables []*[1024]uintptr

// TestNativeCageBase runs the tests of the native handlers, of the baseline
// tier and of the ways between the tiers with each dispatch asked whether the
// register the handlers have the cage's base in holds it.
func TestNativeCageBase(t *testing.T) {
	t.Parallel()
	if os.Getenv(cageCheckEnv) != "" {
		t.Skip("in the process that checks")
	}
	if !regNativeDefault {
		t.Skip("no native handlers")
	}
	// Not the baseline compiler's allocations, of which a build with checkptr
	// has some: its code never runs. Nor four tests that took two fifths of the
	// time, of depths and lengths and stack traces: with any one of the loads of
	// the register taken out they stop only where ten or more of the others do too.
	cmd := exec.Command(os.Args[0], "-test.short", "-test.count=1", "-test.skip=^("+
		"TestBaselineCompileOffHeap|TestJITGeneratorRecursionDepth|TestJITGeneratorUnderLoopFrames|TestJITTypedLayout|TestJITTypedOwnLength)$",
		"-test.run=^(TestRegNative|TestNative|TestBaseline|TestJITBridge|TestJITTyped|TestJITGenerator|TestJITDifferentialRandom)")
	// Without the collector's stress, where the parent has it: what is asked
	// here is of the ways into the handlers, and the tests run under it anyway.
	for _, v := range os.Environ() {
		if name, _, _ := strings.Cut(v, "="); name != "QJS_GC_STEPS" && name != "QJS_GC_STRESS" {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, cageCheckEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "PASS") {
		t.Fatalf("%v\n%s", err, out[:min(len(out), 8000)])
	}
}
