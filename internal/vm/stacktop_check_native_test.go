//go:build amd64 || arm64

package vm

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"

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
	checked := func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
		checkLoopsCode(st)
		return h(regs, w, pc, st)
	}
	listHoldsNothing(checked)
	return checked
}

// checkLoopsCode panics where the native context whose top frame st is has
// another code than the frame's for its codeBase, or an ip outside it -- the
// handlers and Go read an instruction at ip, and take its place by codeBase
// -- or where the call one of its two topmost frames' records names lies
// outside the code of the closure it names (checkRecordsCall).
func checkLoopsCode(st *regState) {
	if st == nil || st.r == nil || st.c == nil {
		return
	}
	c := st.native
	if c == nil || c.depth != 0 {
		if c = nil; loopOf != nil {
			c = loopOf(st)
		}
	}
	if c == nil {
		return
	}
	base := uintptr(st.c.code)
	if c.codeBase != base || c.ip < base || c.ip >= base+uintptr(len(st.c.rc.Code))*8 {
		panic(fmt.Sprintf("vm: the native context's code %#x and ip %#x, the top frame's code at %#x, %d instructions", c.codeBase, c.ip, base, len(st.c.rc.Code)))
	}
	for wb, d := st.wb, c.depth; d > max(0, c.depth-2); d-- {
		checkRecordsCall(st.r, wb)
		wb = int((uintptr(st.r.stack[wb-1]) - uintptr(unsafe.Pointer(&st.r.stack[0]))) / unsafe.Sizeof(Value(0)))
	}
}

// checkRecordsCall panics where the call the frame record of the window at
// wb names lies outside the code of the closure it names.
func checkRecordsCall(r *Runtime, wb int) {
	cl := r.nativeRecordClos(wb)
	if cl == nil || cl.closureCode == nil {
		return
	}
	at := uintptr(r.stack[wb-2])
	in := false
	for _, c := range []*regCode{cl.reg, cl.regTyped} {
		in = in || c != nil && at >= uintptr(c.code) && at < uintptr(c.code)+uintptr(len(c.rc.Code))*8
	}
	if !in {
		panic(fmt.Sprintf("vm: a frame record's call at %#x, not in the code of %s, which it names", at, cl.fn.Name))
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
						countErrorf(t, "%d deletes' exits called, want %d", deletes, c.turn)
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
			if msg := run(true); !strings.HasPrefix(msg, "vm: the stack's top ") {
				t.Errorf("the checks said %q, want the stack's top at %s", msg, c.at)
			} else if !strings.HasSuffix(msg, " at "+c.at) {
				countErrorf(t, "the checks said %q, want the stack's top at %s", msg, c.at)
			}
		})
	}
}

// A return's caller gets the Go frame before the callee's, or, where the
// callee's was the first of its block, the one the depth names, whatever kind
// the two frames are: at each level an instruction Go runs follows the call,
// and the checks compare the context's frame with the runtime's top one there.
// Frames past three blocks are used, so that every kind crosses a block's end.
func TestNativeReturnsFrame(t *testing.T) {
	t.Parallel()
	const deep = 3*frameBlockSize + 7
	for _, c := range []struct{ name, src, want string }{
		{"call", `function f(n) { var o = { a: n }; var x = n ? f(n - 1) : 0; delete o.a; return x + 1 }`, "@"},
		{"method", `var m = { f(n) { var o = { a: n }; var x = n ? this.f(n - 1) : 0; delete o.a; return x + 1 } }; function f(n) { return m.f(n) }`, "@"},
		{"arguments", `function f(n) { var o = { a: n }; var x = n ? f(arguments[0] - 1, 1, 2) : 0; delete o.a; return x + arguments.length - (arguments.length > 1 ? 2 : 0) }`, "@"},
		{"captures", `var keep = []; function f(n) { var o = { a: n }; if (!(n % 50)) keep.push(() => n); var x = n ? f(n - 1) : 0; delete o.a; return x + 1 }`, "@"},
		{"construct", `function C(n) { var o = { a: n }; this.x = n ? new C(n - 1).x + 1 : 1; delete o.a } function f(n) { return new C(n).x }`, "@"},
		{"super", `class A { constructor(n) { var o = { a: n }; this.x = n ? new B(n - 1).x + 1 : 1; delete o.a } } class B extends A { constructor(n) { var o = { a: n }; super(n); delete o.a } } function f(n) { return new B(n).x }`, "@"},
		{"apply", `function f(n) { var o = { a: n }; var x = n ? f.apply(null, [n - 1]) : 0; delete o.a; return x + 1 }`, "@"},
		{"generator", `function* g(n) { var o = { a: n }; yield 1; delete o.a; yield 2 } function f(n) { var o = { a: n }, x = 0; for (var v of g(n)) x += v; delete o.a; return (n ? f(n - 1) : 0) + x - 2 }`, "@"},
		{"throw", `function f(n) { var o = { a: n }; var x; try { x = n ? f(n - 1) : 0; if (n % 3 == 0) throw x; } catch (e) { x = e } delete o.a; return x + 1 }`, "@"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{}.withNative(true))
			v, err := r.Run(compileForTest(t, fmt.Sprintf("%s\nfor (var i = 0; i < 4; i++) f(%d + i); String(f(%d))", c.src, deep, deep)))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := r.strGo(v.String()), fmt.Sprint(deep+1); got != want {
				t.Errorf("f(%d) is %s, want %s", deep, got, want)
			}
		})
	}
	// The check fails where the frame is another.
	t.Run("another", func(t *testing.T) {
		t.Parallel()
		exits, deletes := nativeExitTable, 0
		h := exits[bytecode.RDelete]
		exits[bytecode.RDelete] = func(regs *[1 << 16]Value, w bytecode.RInstr, pc int, st *regState) int {
			pc = h(regs, w, pc, st)
			if deletes++; deletes == 2 {
				st.r.frameDepth++
			}
			return pc
		}
		setTestSwitch(t, func(c *testConfig) { c.exits = &exits })
		r := newTestRuntime(t, Config{}.withNative(true))
		msg := ""
		func() {
			defer func() {
				if e := recover(); e != nil {
					msg = fmt.Sprint(e)
					r.frameDepth--
				}
			}()
			if _, err := r.Run(compileForTest(t, `function g(o, k) { delete o[k]; delete o[k]; delete o[k]; return 1 } function f(o) { return g(o, "a") } f({ a: 1 })`)); err != nil {
				t.Error(err)
			}
		}()
		if !strings.HasPrefix(msg, "vm: the frame of delete ") {
			t.Errorf("the check said %q of another frame, after %d deletes", msg, deletes)
		}
	})
}
