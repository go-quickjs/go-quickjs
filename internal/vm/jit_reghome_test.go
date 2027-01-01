//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// A throw a call of Go makes, which the frame's handler takes natively
// (mir's catchStub), in code that keeps its registers past its parameters
// in homes of their own (mir's layRegHomes): the handler's entry loads the
// caught value from its register's home, and a later exit writes the frame
// for the interpreter, which goes on reading the register in the window.
// A home's load of its own register is no load of the register as the
// window has it: the exit writes it (mir's ownSlot), from the home where
// the load is left (an exit's description's ExitSlotWord, or a record of
// the exit's code copying the home's reference). Counted as the slot's
// own, the exit left the window's register as it was, and the interpreter
// met undefined where the caught error was; so did the exit's code, which
// wrote no record for a reference of the slot's own.
func TestJITHomedRegisterCaughtValue(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `var out = [];
		for (var m of [5, 'x', {}, null, undefined]) {
			try { out.push(Array.from({ [Symbol.iterator]: m, length: 1, 0: 'a' }).join()) } catch (e) { out.push(e.constructor.name) }
		}
		try { Array.from(null) } catch (e) { out.push(e.constructor.name) }
		out.join()`
	const want = "TypeError,TypeError,TypeError,a,a,TypeError"
	// With the exits' descriptions, which Go writes the frame from, and
	// without, the exits' code writing it: the register's own load, which
	// the code leaves in its home, copied to the window either way.
	for _, table := range []bool{true, false} {
		t.Run(map[bool]string{true: "table", false: "code"}[table], func(t *testing.T) {
			t.Parallel()
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.tableExits = switchOf(table) })
			r := newTestRuntime(t, Config{JIT: true})
			r.jitCallThreshold, r.jitICThreshold = 1, 1
			p := compileForTest(t, src)
			// Compiled at the first rounds, the code catches natively from
			// the third.
			for round := range 4 {
				v, err := r.Run(p)
				if err != nil {
					t.Fatalf("round %d: %v", round, err)
				}
				s, err := r.ToString(v)
				if err != nil || r.strGo(s) != want {
					t.Fatalf("round %d: got %q, %v; want %q", round, r.strGo(s), err, want)
				}
			}
			if r.jit == nil || r.jit.entries == 0 {
				t.Fatal("no native entries")
			}
		})
	}
}

// A call of Go whose throw the frame's handler takes goes on natively at
// the handler's entry (mir's catchStub), the frame written as an exit's
// state has it -- each register to where the code keeps it, its home for a
// register that has one, which the entry's loads read. x, the object a
// call made, is described by its call's keep cell (a lazy call cell); its
// record wrote the window's slot instead of the register's home, and the
// handler read the home's stale word: undefined, where x was.
func TestJITHomedRegisterFromKeepCellAtCatch(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `function raise(x) { with ({}) { throw x } }
		function exercise() {
			let bad = 0
			for (let i = 0; i < 1000; i++) {
				let x = {i}
				try { raise(x) } catch (e) {
					if (e !== x || x.i !== i) bad++
				}
			}
			return bad
		}
		exercise()`
	r := newTestRuntime(t, Config{JIT: true})
	// Its one run is to enter code compiled during it.
	r.jitStress.background = false
	v, err := r.Run(compileForTest(t, src))
	if err != nil || !v.IsNumber() || v.Number() != 0 {
		t.Fatalf("got %v mismatches, %v; want 0", v.Number(), err)
	}
	if r.jit == nil || r.jit.entries == 0 {
		t.Fatal("no native entries")
	}
}

// A call Go makes from a frame a native call entered with its parameters
// alone (mir's callEntry, ssa.Func's ParamsOnly) -- the call through
// Function.prototype.call of a built-in here -- writes its callee's frame
// record in the two slots below the callee's window, at the VM's stack's
// top: the frame's end, which keeps its record's slots past its values
// (mir's recordBase). With none of its own, show's frame, its parameters
// and scratch slots alone, had its parameter overwritten by the record, and
// native code read a pointer from it.
func TestJITCompactFrameGoCallRecord(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rts := regNativeRuntimes(t, `
		function show(v) { return typeof v === "object" ? "[" + Array.prototype.join.call(v, ",") + "]" : String(v) }
		function main(n) { var out = []; for (var j = 0; j < n; j++) out.push(show([1, j]) + "/" + show(j)); return out.join(" ") }`)
	rts[0].SetJITWarmUp(1, 1)
	for round := range 12 {
		var got [2]string
		for i, r := range rts {
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern("main"))
			v, err := r.Call(fn, Undefined, []Value{Float(8)})
			got[i] = regNativeShow(r, v, err)
		}
		if got[0] != got[1] {
			t.Fatalf("round %d: with the JIT %q, without %q", round, got[0], got[1])
		}
	}
}

// A function a native call enters has a frame of its parameters and its
// scratch slots alone, and the frames of the calls its code inlined go in
// the VM's stack past it; an exit to Go writes them where the interpreter
// has them, past every register of the function's (mir's recordsToGo).
// Here every exit's code writes the frames itself, with no description for
// Go, and f, entered by main's native call, leaves in g, which it inlined,
// at o.v when o's layout is new. Written past f's compact frame, g's frame
// lay among f's registers in the interpreter's, and the interpreter ran g
// from a frame of f's values.
func TestJITCompactFrameExitWritesWhole(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			t.Parallel()
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.tableExits = switchOff
				jc.noInline = func(fn *bytecode.Function) bool { return fn.Name == "f" }
			})
			if marking {
				// The exits' code writes the records through the
				// barrier's routine, which reads the operands' register
				// again from the context.
				jitMarkingForTest(t)
			}
			rts := regNativeRuntimes(t, `
				function g(o, k) { var a = k + 1, c = "c" + k; return o.v * a + c }
				function f(o, b) { var x = b * 3 + 1, y = "y" + b, w = [x, b]; var z = g(o, x); return x * 1000 + y + z + w.join("-") }
				function main(n, o) { var s = ""; for (var i = 0; i < n; i++) s += f(o, i) + ";"; return s }
				var shapes = [{v: 1}, {u: 0, v: 2}, {t: 0, u: 0, v: 3}, {s: 0, t: 0, u: 0, v: 4}]
				function run(k) { return main(20, shapes[k]) }`)
			rts[0].SetJITWarmUp(1, 1)
			for round := range 12 {
				var got [2]string
				for i, r := range rts {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("run"))
					v, err := r.Call(fn, Undefined, []Value{Float(float64(round % 4))})
					got[i] = regNativeShow(r, v, err)
				}
				if got[0] != got[1] {
					t.Fatalf("round %d: with the JIT %q, without %q", round, got[0], got[1])
				}
			}
			if st := rts[0].JITStats(); st.SSAEntries == 0 {
				t.Fatalf("nothing ran natively: %+v", st)
			}
		})
	}
}

// A call of a built-in through Function.prototype.call that Go makes for
// native code (jitRegGoCallMade) has its window past the stack's top, not
// at the calling frame's register A. The call through took its frame's
// window to be base less A and wrote the built-in's value to the
// frame's register B from there (regCallThrough): past the top of a
// frame a native call entered with its parameters alone, below its
// window -- its frame record's continuation, which its return jumped to.
func TestJITGoCallThroughWritesNoFrame(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rts := regNativeRuntimes(t, `
		function show(v) {
			var a = 1, b = 2, c = 3, d = 4, e = 5, f = 6, g = 7, h = 8;
			var s = Object.prototype.toString.call(v), k = Object.prototype.hasOwnProperty.call(v, "x");
			return s + k + (a + b + c + d + e + f + g + h);
		}
		function main(n) { var out = []; for (var j = 0; j < n; j++) out.push(show(j & 1 ? {x: j} : [j])); return out.join(" ") }`)
	rts[0].SetJITWarmUp(1, 1)
	for round := range 12 {
		var got [2]string
		for i, r := range rts {
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern("main"))
			v, err := r.Call(fn, Undefined, []Value{Float(8)})
			got[i] = regNativeShow(r, v, err)
		}
		if got[0] != got[1] {
			t.Fatalf("round %d: with the JIT %q, without %q", round, got[0], got[1])
		}
	}
}
