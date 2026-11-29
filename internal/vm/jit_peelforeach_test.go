//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// regPeelForEachSrc is a test function for each built-in loop the code
// makes of a call (forEachCall) -- forEach, some, every, find, findIndex,
// map, filter and reduce, of an Array and of an Int32Array -- and each
// thing its callback may do at a turn the call's argument names: the
// first, which the code peels (peelForEach), or a later one, or none. The
// callback reads a binding its maker captured, which the peeled turn
// unboxes for the loop; and shrinks the array, whose length the loop read
// once, an index past the new length skipped as having no element; grows
// it, the new elements not visited; deletes the next element, a hole
// skipped; throws, no turn after it run; or reads its this, the call's
// thisArg. A typed array's callback detaches its buffer instead of
// shrinking or deleting, from main's ninth run on, by code compiled
// before it did. Each answer is the turns' log, the result and the array
// as the loop left it.
func regPeelForEachSrc() (string, []string) {
	var src strings.Builder
	src.WriteString(`
function show(v) { return v === undefined ? "u" : typeof v === "object" && v !== null ? "[" + Array.prototype.join.call(v, ",") + "]" : String(v) }
function plainOf() { return [3, 1, 4, 1, 5, 9, 2, 6] }
function typedOf() { return new Int32Array([3, 1, 4, 1, 5, 9, 2, 6]) }
var detachOn = false;
`)
	type act struct{ name, plain, typed string }
	acts := []act{
		{"none", "", ""},
		{"shrink", "a.length = 2;", "if (detachOn) a.buffer.transfer();"},
		{"grow", "a.push(7, 7);", "if (detachOn) a.buffer.transfer(64);"},
		{"del", "delete a[i + 1];", "if (detachOn) { a.buffer.transfer(); }"},
		{"throw", `throw new RangeError("at " + i);`, `throw new RangeError("at " + i);`},
		{"this", "this.s += x * lim;", "this.s += x * lim;"},
	}
	type method struct{ name, init string }
	methods := []method{{"forEach", ""}, {"some", ""}, {"every", ""}, {"find", ""}, {"findIndex", ""}, {"map", ""}, {"filter", ""}, {"reduce", "0"}}
	var names []string
	for _, m := range methods {
		for _, kind := range []string{"plain", "typed"} {
			for _, a := range acts {
				name := fmt.Sprintf("t_%s_%s_%s", m.name, kind, a.name)
				names = append(names, name)
				body := a.plain
				if kind == "typed" {
					body = a.typed
				}
				// The callback's result: true at elements above the
				// captured bound, a running sum for reduce.
				result := "x > lim - 4"
				params := "x, i"
				if m.name == "reduce" {
					params, result = "acc, x, i", "acc + x * lim"
				}
				call := "a." + m.name + "(function (" + params + ") { \"use strict\"; st.n = (st.n * 31 + i + 1) % 1000003; if (i === at) { " + body + " } return " + result + " }"
				switch {
				case m.name == "reduce":
					call += ", " + m.init + ")"
				case a.name == "this":
					call += ", o)"
				default:
					call += ")"
				}
				fmt.Fprintf(&src, `function %s(at, st) {
	var a = %sOf(), lim = at + 6, o = { s: 0 };
	st.a = a, st.o = o;
	st.r = %s;
}
`, name, kind, call)
			}
		}
	}
	src.WriteString("var tests = [" + strings.Join(names, ", ") + "];\n")
	src.WriteString(`function main(n) {
	var out = [];
	for (var j = 0; j < n; j++) {
		// The act at the first turn, at the third, or at none.
		var at = j % 4 === 1 ? 0 : j % 4 === 3 ? 2 : -1;
		for (var t = 0; t < tests.length; t++) {
			var st = { n: 0 };
			try { tests[t](at, st) } catch (e) { st.r = e.name + ":" + e.message }
			out.push(st.n + "/" + show(st.r) + "/" + show(st.a) + "/" + st.a.length + "/" + st.o.s);
		}
	}
	return out.join(" ");
}
`)
	return src.String(), names
}

// TestJITRegPeelForEach runs regPeelForEachSrc's main natively and in a
// runtime with no JIT and compares them, answer by answer: the peeled
// first turn and the loop's do what the built-in does, whatever the
// callback does to the array at either. And the code of each test whose
// callback only reads peels its loop.
func TestJITRegPeelForEach(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	src, names := regPeelForEachSrc()
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			peeled := map[string]int{}
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
					if strings.HasPrefix(fn.Name, "t_") {
						peeled[fn.Name] = max(peeled[fn.Name], f.Peel.Loops*100+f.Callbacks)
					}
				}
			})
			rts := regNativeRuntimes(t, src)
			rts[0].SetJITWarmUp(1, 1)
			for round := range 12 {
				var got [2]string
				for i, r := range rts {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("main"))
					if round == 8 {
						// The typed arrays' callbacks detach their buffers
						// from now on, in code compiled before they did.
						r.SetProp(Obj(r.Global()), r.Intern("detachOn"), True)
					}
					v, err := r.Call(fn, Undefined, []Value{Float(8)})
					got[i] = regNativeShow(r, v, err)
				}
				if got[0] != got[1] {
					a, b := strings.Fields(got[0]), strings.Fields(got[1])
					for i := range min(len(a), len(b)) {
						if a[i] != b[i] {
							t.Fatalf("round %d, %s (run %d): with the JIT %q, without %q", round, names[i%len(names)], i/len(names), a[i], b[i])
						}
					}
					t.Fatalf("round %d: with the JIT %q, without %q", round, got[0], got[1])
				}
			}
			var notPeeled []string
			for _, name := range names {
				if peeled[name] < 100 {
					notPeeled = append(notPeeled, name)
				}
			}
			t.Logf("not peeled: %v", notPeeled)
			for _, name := range names {
				if strings.HasSuffix(name, "_none") && peeled[name] < 100 {
					t.Errorf("%s's code peels no loop: %d", name, peeled[name])
				}
			}
		})
	}
}
