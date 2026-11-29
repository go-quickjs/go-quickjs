//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// regCallbackArgsSrc's loops' callbacks read their arguments by index and
// count them, strict and sloppy -- of no parameter, which a sloppy
// function's arguments object would alias: a map's, a forEach's with a
// thisArg, a some's, a reduce's of four arguments, and a
// filter's whose property read meets a receiver of a shape its code was
// not compiled for, once, in main's sixth run, and leaves its inlined
// frame after it has counted its arguments, which it reads again after
// the exit -- in the frame Go makes of the callback's level, given the
// loop's call's arguments (jitInlineArgsAt), not the built-in's call's.
const regCallbackArgsSrc = `
function row(e) { "use strict"; return arguments[1] * 3 + arguments.length + e.id }
function each(e) { "use strict"; this.s += arguments[1] + arguments.length * 100 + (arguments[2] === undefined ? 7 : arguments[2].length) }
function any() { return arguments[1] === 1000 || arguments.length !== 3 }
function sum(acc) { "use strict"; return acc + arguments[1].id + arguments[2] + arguments.length }
var runs = 0, odd = { x: 0, v: 120 };
function keep(e) {
	"use strict";
	var n = arguments.length;
	var p = runs === 6 && arguments[1] === 120 ? odd : e.p;
	return (p.v + n + arguments.length + arguments[1] + arguments[2].length) % 3 === 0;
}
var a = [];
for (var i = 0; i < 200; i++) a.push({ id: i, p: i % 50 === 49 ? { w: 1, v: i } : { v: i } });
function mapOf() { var m = a.map(row); return m[63] + m.length }
function eachOf() { var o = { s: 0 }; a.forEach(each, o); return o.s }
function someOf() { return a.some(any) ? 1 : 0 }
function reduceOf() { return a.reduce(sum, 0) }
function filterOf() { return a.filter(keep).length }
function main(n) {
	var s = 0;
	runs++;
	for (var j = 0; j < n; j++) {
		s += mapOf() + eachOf() + someOf() + reduceOf() + filterOf();
		s = s % 1000000007;
	}
	return s;
}
`

// TestJITRegCallbackArgumentsInlined runs regCallbackArgsSrc's main
// natively and in a runtime with no JIT and compares them: once warm,
// each loop's callback is inlined in the loop the code makes of it, its
// arguments' reads its call's operands, no read of them leaves native
// code, and the reads after an exit inside one answer as the
// interpreter's.
func TestJITRegCallbackArgumentsInlined(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const want = "32204200"
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			callbacks := map[string]int{}
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) { callbacks[fn.Name] = f.Callbacks }
			})
			rts := regNativeRuntimes(t, regCallbackArgsSrc)
			r := rts[0]
			r.SetJITWarmUp(1, 1)
			run := func() {
				t.Helper()
				var got [2]string
				for i, r := range rts {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("main"))
					v, err := r.Call(fn, Undefined, []Value{Float(200)})
					got[i] = regNativeShow(r, v, err)
				}
				if got[0] != got[1] || got[0] != want {
					t.Fatalf("main: with the JIT %q, without %q, want %q", got[0], got[1], want)
				}
			}
			for range 4 {
				run()
			}
			r.jitStress = jitStressConfig{}
			for range 4 {
				run()
			}
			before := r.RegNativeStats().HostOps
			run()
			after := r.RegNativeStats().HostOps
			for _, op := range []string{"args_index", "args_len", "arguments"} {
				if n := after[op] - before[op]; n != 0 {
					t.Errorf("%d exits at %s once warm: %v", n, op, after)
				}
			}
			// map, forEach, some, reduce and filter, each callback
			// inlined: a callback turned away for keeping its arguments is
			// a native call of it at every element.
			for _, name := range []string{"mapOf", "eachOf", "someOf", "reduceOf", "filterOf"} {
				if callbacks[name] != 1 {
					t.Errorf("%s's code inlines %d loops' callbacks, not 1: %v", name, callbacks[name], callbacks)
				}
			}
		})
	}
}

// regTailArgsSrc's el keeps its arguments, as React's createElement does,
// and is called in tail position from native callees deep in the stack,
// where the frame is given up: a jump to el's code in the frame's place
// (mir's windowTailJump), which writes its arguments and their count to
// the context as a native call does; the tenth's property read meets
// another shape and leaves el's code, whose frame Go makes from the
// context, its arguments read again there.
const regTailArgsSrc = `
var shapes = [{ v: 1 }, { w: 0, v: 2 }];
function el(type, props) {
	"use strict";
	var n = arguments.length, k = 0;
	for (var i = 2; i < n; i++) k += arguments[i];
	var v = props.v;
	return type.length * 1000 + k * 10 + n + v + arguments.length + (arguments[n - 1] | 0);
}
function leaf(i) { "use strict"; return el("span", shapes[i % 10 === 9 ? 1 : 0], i, 1, 2) }
function deep(d, i) { "use strict"; if (d === 0) return leaf(i); var r = deep(d - 1, i); return r + 1 }
function main(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + deep(48, i)) % 1000000007; return s }
`

// TestJITRegTailCallKeepsArguments runs regTailArgsSrc's main natively
// and in a runtime with no JIT and compares them: once warm, the calls of
// el in tail position deep in the stack leave native code at none of
// them.
func TestJITRegTailCallKeepsArguments(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const want = "9086100"
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			rts := regNativeRuntimes(t, regTailArgsSrc)
			r := rts[0]
			r.SetJITWarmUp(1, 1)
			run := func() {
				t.Helper()
				var got [2]string
				for i, r := range rts {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("main"))
					v, err := r.Call(fn, Undefined, []Value{Float(1000)})
					got[i] = regNativeShow(r, v, err)
				}
				if got[0] != got[1] || got[0] != want {
					t.Fatalf("main: with the JIT %q, without %q, want %q", got[0], got[1], want)
				}
			}
			for range 4 {
				run()
			}
			r.jitStress = jitStressConfig{}
			for range 4 {
				run()
			}
			before := r.RegNativeStats().HostOps
			run()
			if n := r.RegNativeStats().HostOps["tail_call_w"] - before["tail_call_w"]; n != 0 {
				t.Errorf("%d exits at tail_call_w once warm: %v", n, r.RegNativeStats().HostOps)
			}
		})
	}
}
