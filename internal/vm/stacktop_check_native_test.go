//go:build amd64 || arm64

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// nativeExitTableUnchecked is nativeExitTable as the package's inits made
// it (regTableUnchecked).
var nativeExitTableUnchecked [256]regHandler

// The Go handlers native code calls without leaving (nativeCallH) are not
// regTable's: the exit table copied them before the checks were put there,
// and a call's callee other than its site cached has a function of its own
// (nativeCallMiss). Each runs after checkedHandler's checks too. A typed
// context's exits call regTypedTable's.
func init() {
	nativeExitTableUnchecked = nativeExitTable
	checkHandlers(&nativeExitTable)
	for op, h := range nativeExitTable {
		if h != nil {
			nativeExitTable[op] = checkedExit(h)
		}
	}
	nativeCallMissFn = checkedExit(checkedHandler(nativeCallMissFn))
	nativeCallMissTypedFn = checkedExit(checkedHandler(nativeCallMissTypedFn))
}

// checkedExit is h after checkLoopsCode, whose context has just left.
func checkedExit(h regHandler) regHandler {
	return func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
		checkLoopsCode(st)
		return h(regs, w, pc, st)
	}
}

// The checks run at the exits native code calls itself: an exit's handler
// that leaves the stack's top below its frame's registers fails at the
// next exit, a call's miss and an instruction's alike, and no later.
func TestNativeExitsChecked(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, src, at string
		// turn is the delete, of those native code calls Go for, that
		// lowers the top. The call's is in f's second run, where the
		// call's site has cached another callee: its second, the first
		// leaving native code for Go to make the frame's state, and the
		// store after it going back there.
		turn int
	}{
		{"instruction", `function f(o, k) { delete o[k]; return o + 1 } f({ a: 1 }, "a")`, "add_imm", 1},
		{"call miss", `function g(x) { return x } function h(x) { return [x] } function f(o, k, c) { delete o[k]; o.b = 1; delete o[k]; return c(o) } f({ a: 1 }, "a", g); f({ a: 1 }, "a", h)`, "call_w", 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			run := func(lower bool) (msg string) {
				exits, deletes := nativeExitTable, 0
				h := exits[bytecode.RDelete]
				exits[bytecode.RDelete] = func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
					pc = h(regs, w, pc, st)
					if deletes++; lower && deletes == c.turn {
						st.r.stackTop = st.wb
					}
					return pc
				}
				setTestSwitch(t, func(c *testConfig) { c.exits = &exits })
				r := newTestRuntime(t, Config{}.withNative(true))
				defer func() {
					if e := recover(); e != nil {
						msg = fmt.Sprint(e)
					}
					if deletes != c.turn {
						t.Errorf("%d deletes' exits called, want %d", deletes, c.turn)
					}
				}()
				if _, err := r.Run(compileForTest(t, c.src)); err != nil {
					t.Error(err)
				}
				return ""
			}
			if msg := run(false); msg != "" {
				t.Errorf("the checks said %q of code that breaks nothing", msg)
			}
			if msg := run(true); !strings.HasPrefix(msg, "vm: the stack's top ") || !strings.HasSuffix(msg, " at "+c.at) {
				t.Errorf("the checks said %q, want the stack's top at %s", msg, c.at)
			}
		})
	}
}
