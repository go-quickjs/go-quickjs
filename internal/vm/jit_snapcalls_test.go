//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The calls' methods' scribbler (jitSnapScribblers): the closure's call
// caches emptied in place, as the interpreter writes them, the register code
// of the callees of another kind they name taken away, its names and
// constants too, which the runtime makes as the function first runs, and the
// realm's built-ins the methods compare with taken away.
func init() {
	jitSnapScribblers = append(jitSnapScribblers, func(r *Runtime, s *jitSnapshot) func() {
		var restores []func()
		if cl := s.rf.fb.cl; cl != nil {
			calls := cl.regCalls
			was := slices.Clone(calls)
			regs := make([]*regCode, len(was))
			for i := range was {
				if e := &was[i]; e.kind&regCallCross != 0 && e.cl != nil && e.cl != cl {
					regs[i], e.cl.reg = e.cl.reg, nil
				}
			}
			clear(calls)
			names, consts := cl.names, cl.consts
			cl.names, cl.consts = nil, nil
			restores = append(restores, func() {
				copy(calls, was)
				for i, reg := range regs {
					if reg != nil {
						was[i].cl.reg = reg
					}
				}
				cl.names, cl.consts = names, consts
			})
		}
		realm := r.realmCallees()
		r.callFn, r.jitParseInt, r.jitBigToString = 0, 0, 0
		r.randomFn, r.powFn, r.atan2Fn, r.hypotFn = 0, 0, 0, 0
		r.jitCharCodeAt, r.jitFromCharCode = Undefined, Undefined
		r.jitSubstring, r.jitSlice, r.jitSubstr, r.jitCharAt = Undefined, Undefined, Undefined, Undefined
		r.jitSearches = [jitSearchKinds]Object{}
		restores = append(restores, func() {
			r.callFn, r.jitParseInt, r.jitBigToString = realm.callFn, realm.parseInt, realm.bigToString
			r.randomFn, r.powFn, r.atan2Fn, r.hypotFn = realm.randomFn, realm.powFn, realm.atan2Fn, realm.hypotFn
			r.jitCharCodeAt, r.jitFromCharCode = realm.charCodeAt, realm.fromCharCode
			r.jitSubstring, r.jitSlice, r.jitSubstr, r.jitCharAt = realm.substring, realm.slice, realm.substr, realm.charAt
			r.jitSearches = realm.searches
		})
		return func() {
			for i := len(restores) - 1; i >= 0; i-- {
				restores[i]()
			}
		}
	})
}

// The keyed stores' scribbler: the keys of the layouts of one object's own
// that the gathered caches name taken away, as a delete takes one in the
// object's next layout, which has the same array of keys.
func init() {
	jitSnapScribblers = append(jitSnapScribblers, func(r *Runtime, s *jitSnapshot) func() {
		var shapes []*shape
		var keys [][]propKey
		take := func(e *propCache) {
			if sh := e.shape; sh != nil && sh.unique && e.next == nil && !slices.Contains(shapes, sh) {
				shapes, keys = append(shapes, sh), append(keys, slices.Clone(sh.keys))
			}
		}
		for i := range s.d.kstore.ic {
			e := &s.d.kstore.ic[i]
			take(e)
			if p := e.poly; p != nil {
				for k := range p.n {
					take(&p.entries[k])
				}
			}
		}
		for _, sh := range shapes {
			for i := range sh.keys {
				sh.keys[i] = propKey{key: atomEmpty, flags: propDeleted}
			}
		}
		return func() {
			for i := len(shapes) - 1; i >= 0; i-- {
				copy(shapes[i].keys, keys[i])
			}
		}
	})
}

// TestJITSnapshotTablesAreGathered holds a compile to reading a function's
// names and constants, and the keys of the slots a keyed store stores to,
// from its snapshot: a literal's field after a computed one, a callback made
// where its loop is called, a closure made where it is called and a store by
// a key are answered as the feedback answers them, the first two in a
// function inlined too, with all three taken away in the runtime while the
// worker derives (the scribblers).
func TestJITSnapshotTablesAreGathered(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(c *jitTestConfig) { c.snapKeepsFeedback = true })
	r := jitRuntimeForTest(t, Config{JIT: true})
	v, err := r.Run(compileForTest(t, `
		const list = [1, 2, 3];
		class Kept { static gone = 0; static a = 0; static b = 0 }
		delete Kept.gone;
		function keep(k, i) { Kept[k] = i; return 0 }
		function pair(k, i) { return { [k]: i, c: i } }
		function each(i) { return list.some((x) => x > 2) ? i : 0 }
		function call(i) { const f = (x) => x + i; return f(1) }
		function entry(n) {
			let s = 0;
			for (let i = 0; i < n; i++) s += pair(i & 1 ? "a" : "b", i).c + each(i) + call(i) + keep(i & 1 ? "a" : "b", i);
			return s;
		}
		for (let k = 0; k < 20; k++) entry(64);
		Kept`))
	if err != nil {
		t.Fatal(err)
	}
	own := r.objShape(v.Object())
	if !own.unique {
		t.Fatal("the class's layout is not its own")
	}
	kept := uintptr(unsafe.Pointer(own))
	// By depth, 0 or 1: how many of each were answered.
	var fields, callbacks, called, stores [2]int
	c := jitSnapComparison{r: r, ran: func(s *jitSnapshot) {
		at := min(s.depth, 1)
		for _, e := range s.a.NativeCalls.entries() {
			if e.answered && slices.ContainsFunc(e.v.r0, func(x ssa.CallSite) bool { return x.DefineNext }) {
				fields[at]++
			}
		}
		for _, e := range s.a.ForEach.entries() {
			if e.answered && e.v.r0.Made != nil {
				callbacks[at]++
			}
		}
		for _, e := range s.a.CalledClosure.entries() {
			if e.answered {
				called[at]++
			}
		}
		for _, e := range s.a.KeyedStore.entries() {
			for _, k := range e.v.r0.Keys {
				if k.Shape == kept {
					stores[at]++
				}
			}
		}
	}}
	for _, name := range []string{"entry", "pair", "each", "call", "keep"} {
		for _, d := range c.function(jitGlobalClosureForTest(r, name)) {
			t.Error(d.what)
		}
	}
	t.Logf("%d snapshots, %d questions compared; fields %v, callbacks %v, closures called %v, stores by a key %v", c.snapshots, c.compared, fields, callbacks, called, stores)
	if fields[0] == 0 || fields[1] == 0 || callbacks[0] == 0 || callbacks[1] == 0 || called[0] == 0 || stores[0] == 0 {
		t.Errorf("fields %v, callbacks %v, closures called %v, stores by a key %v answered: want some of each", fields, callbacks, called, stores)
	}
}

// TestJITSnapshotCrossingIsGathered holds the snapshot of ordinary code that
// calls a module's function to have taken that function's register code,
// which says whether the call enters it: the worker derives the call as the
// feedback answers it, with the register code taken away in the runtime
// meanwhile (the scribbler), where the function had it as the snapshot was
// taken and where it had none.
func TestJITSnapshotCrossingIsGathered(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(c *jitTestConfig) { c.snapKeepsFeedback = true })
	r := jitRuntimeForTest(t, Config{JIT: true})
	_, err := r.Run(compileForTest(t, `
		function Calls(stdlib, foreign, heap) {
			"use asm";
			var H32 = new stdlib.Int32Array(heap);
			function twice(k) { k = k | 0; H32[0] = k; return ((H32[0] | 0) + k) | 0; }
			return { twice: twice };
		}
		const mod = Calls(globalThis, {}, new ArrayBuffer(65536));
		function drive(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + mod.twice(i)) | 0; return s }
		for (let k = 0; k < 20; k++) drive(64)`))
	if err != nil {
		t.Fatal(err)
	}
	drive := jitGlobalClosureForTest(r, "drive")
	var twice *closure
	calls := r.regCallsRestored(drive, -1) // Let go of as the script returned.
	for i := range calls {
		if e := &calls[i]; e.kind&regCallCross != 0 {
			twice = e.cl
		}
	}
	if twice == nil {
		t.Fatal("no call of another kind of code")
	}
	var entered int
	c := jitSnapComparison{r: r, ran: func(s *jitSnapshot) {
		for _, e := range s.a.NativeCalls.entries() {
			if slices.ContainsFunc(e.v.r0, func(x ssa.CallSite) bool { return x.Callee != 0 }) {
				entered++
			}
		}
	}}
	compare := func() {
		// The learning forgotten: what is called is the cache's to say.
		r.jitState().regLearnedOf(r.jitRegKeyOf(drive)).nativeCalls = nil
		entered = 0
		for _, d := range c.function(drive) {
			t.Error(d.what)
		}
	}
	compare()
	t.Logf("%d snapshots, %d questions compared; %d calls entered", c.snapshots, c.compared, entered)
	if entered == 0 {
		t.Error("the call is not entered")
	}
	reg := twice.reg
	twice.reg = nil
	compare()
	twice.reg = reg
}
