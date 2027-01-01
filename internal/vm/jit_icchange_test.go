//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// Each fill of a cache of a function spending its budget before its
// compile is noted as a change of the cache's state (regFilled,
// jitICChanged): a read's, a method's read's, a write's and an
// instanceof's site of one function, each filled for objects of a new
// shape after its budget began, are noted as many times as their sites
// were filled since -- one fill a fill entry point does not report is a
// change counted from the check alone, which delays the compile.
func TestJITICChangesNoted(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		t.Run(map[bool]string{false: "go", true: "native"}[native], func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true}.withNative(native))
			r.SetJITWarmUp(60000, 60000)
			if _, err := r.Run(compileForTest(t, `
				function C() { this.x = 1 }
				C.prototype.m = function () { return 2 };
				function D() { this.y = 1; this.x = 3 }
				D.prototype.m = function () { return 4 };
				var o0 = new C(), o1 = new D(), o2 = { x: 5, m: function () { return 6 } };
				function f(o) {
					o.x = o.x + 1;
					return o.m() + (o instanceof C ? 1 : 0);
				}
			`)); err != nil {
				t.Fatal(err)
			}
			obj := func(i int) Value { return r.objGetOwn(r.global, r.atoms.intern([]string{"o0", "o1", "o2"}[i])).value() }
			reaskCallForTest(t, r, "f", 3, obj(0))
			cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("f")).value().Object()).closure
			fills := func() (n int) {
				for i := range cl.ic {
					n += int(cl.ic[i].fills)
				}
				return n
			}
			life := r.jitRegLifeIfAny(cl)
			if life == nil || !life.warming {
				t.Fatalf("f is not spending its budget after 3 calls: %+v", life)
			}
			before, noted := fills(), r.jit.icChanges
			for i := range 12 {
				reaskCallForTest(t, r, "f", 1, obj(1+i%2))
			}
			filled, got := fills()-before, int(r.jit.icChanges-noted)
			if filled < 4 {
				t.Fatalf("f's sites filled %d times for the new shapes; want 4 or more: the test's shape changed", filled)
			}
			if got != filled {
				t.Fatalf("%d changes of f's caches noted for %d fills", got, filled)
			}
		})
	}
}

// A change of a cache's state early in a function's budget does not delay
// its compile past the budget's end when the work after it is
// jitICThreshold invocations' worth or more: the raise a moved mark asks
// for is counted from the change (jitRegWarmUp). Counted from the check
// once the budget was spent, it waited that much more, however early the
// change came: Web Tooling's source-map's eachMapping, given each of
// source-map's files.
func TestJITICChangeCountedFromIt(t *testing.T) {
	t.Parallel()
	// firstCode is the call of f that first finds it compiled, f called
	// with a first, and with b at the third call where change is set.
	firstCode := func(change bool) int {
		r, _ := reaskRuntimeForTest(t, `
			var a = { x: 1 }, b = { y: 2, x: 3 };
			function f(o) {
				var s = 0;
				for (var i = 0; i < 2; i++) s += o.x;
				return s;
			}
		`)
		r.SetJITWarmUp(60, 20)
		a := r.objGetOwn(r.global, r.atoms.intern("a")).value()
		b := r.objGetOwn(r.global, r.atoms.intern("b")).value()
		for n := 1; n <= 400; n++ {
			o := a
			if change && n >= 3 && n%2 == 1 {
				o = b
			}
			reaskCallForTest(t, r, "f", 1, o)
			if e := reaskEntryForTest(r, "f"); e != nil && e.code != nil {
				return n
			}
		}
		t.Fatal("f not compiled in 400 calls")
		return 0
	}
	still, changed := firstCode(false), firstCode(true)
	if changed > still+2 {
		t.Fatalf("f compiled at call %d after its caches changed at the third, at %d with no change: the change's raise was not counted from it", changed, still)
	}
}

// A learning of the caches no fill noted -- after one that was -- raises
// the budget counted from the check once it is spent, never from the
// noted change before it (tierChangeMark): f's caches change at its third
// call, noted, and its sites give up just before its budget's end,
// unnoted, and it is compiled a raise after the budget's end.
func TestJITICChangeUnnotedCountsFromCheck(t *testing.T) {
	t.Parallel()
	firstCode := func(unnoted bool) int {
		r, _ := reaskRuntimeForTest(t, `
			var a = { x: 1 }, b = { y: 2, x: 3 };
			function f(o) {
				var s = 0;
				for (var i = 0; i < 2; i++) s += o.x;
				return s;
			}
		`)
		r.SetJITWarmUp(60, 20)
		a := r.objGetOwn(r.global, r.atoms.intern("a")).value()
		b := r.objGetOwn(r.global, r.atoms.intern("b")).value()
		cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("f")).value().Object()).closure
		for n := 1; n <= 400; n++ {
			o := a
			if n >= 3 && n%2 == 1 {
				o = b
			}
			if unnoted && n == 30 {
				// Given up, unnoted: no fill made it, and so no fill's
				// caller told the tier of it (regFilled) -- counted as a
				// learning of the caches (jitLearned) alone.
				for i := range cl.ic {
					cl.ic[i].fills = maxCacheFills
				}
				cl.jitLearned++
			}
			reaskCallForTest(t, r, "f", 1, o)
			if e := reaskEntryForTest(r, "f"); e != nil && e.code != nil {
				return n
			}
		}
		t.Fatal("f not compiled in 400 calls")
		return 0
	}
	noted, unnoted := firstCode(false), firstCode(true)
	if unnoted <= noted {
		t.Fatalf("f compiled at call %d after an unnoted change at the 30th, at %d with the noted one alone: the unnoted change was counted from the noted one", unnoted, noted)
	}
}
