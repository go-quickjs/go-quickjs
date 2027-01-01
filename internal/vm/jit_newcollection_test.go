//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

// TestJITNewCollectionWithoutFrame checks that native code constructs an empty
// Map, Set, WeakMap or WeakSet, and reads the size of a Map and a Set, with no
// call of Go that makes a frame, that the same construction of an iterable
// holds what that yields and of another value throws, and that a size getter's
// refusal of another receiver is its own call's error.
func TestJITNewCollectionWithoutFrame(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ make, size, want string }{
		{"new Map()", "o.size", "12497500"}, {"new Set()", "o.size", "12497500"}, {"new Map(null)", "o.size", "12497500"}, {"new Set(undefined)", "o.size", "12497500"},
		{"new WeakMap()", "0", "12497500"}, {"new WeakSet()", "0", "12497500"},
	} {
		t.Run(c.make, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(20, 20)
			stressRun(t, r, `
				function make(x) { var m = `+c.make+`; m.a = x; return m }
				function f(n) { var s = 0; for (var i = 0; i < n; i++) { var o = make(i); s += o.a + `+c.size+` } return s }
				function size(o) { return o.size }
				function thrown(o) { try { return size(o) } catch (e) { return e.constructor.name } }
				String(f(5000))`)
			before, entries := r.jit.goCalls, r.JITStats().SSAEntries
			if got := stressRun(t, r, "String(f(5000))"); got != c.want {
				t.Errorf("got %s, want %s", got, c.want)
			}
			if n := r.jit.goCalls - before; n > 20 {
				t.Errorf("%d calls of Go with a frame at 5,000 turns", n)
			}
			if r.JITStats().SSAEntries == entries {
				t.Error("f was not run as native code")
			}
			ctor, _, _ := strings.Cut(c.make, "(")
			stressRun(t, r, `
				var key = {};
				function of(x) { return `+ctor+`(x) }
				function holds(x) { return of(x).has(key) }
				function refused(x) { try { return holds(x) } catch (e) { return e.constructor.name } }
				for (var i = 0; i < 300; i++) holds(i & 1 ? null : undefined)`)
			before, entries = r.jit.goCalls, r.JITStats().SSAEntries
			if got := stressRun(t, r, "for (var i = 0; i < 300; i++) holds(null); String(holds())"); got != "false" {
				t.Errorf("of nothing: got %s, want false", got)
			}
			if n := r.jit.goCalls - before; n > 20 || r.JITStats().SSAEntries == entries {
				t.Errorf("of nothing: %d calls of Go with a frame, %d entries of native code", n, r.JITStats().SSAEntries-entries)
			}
			entry := "[key, 1]"
			if strings.HasSuffix(ctor, "Set") {
				entry = "key"
			}
			if got := stressRun(t, r, "[holds(["+entry+"]), refused(1), refused({}), holds(null)].join()"); got != "true,TypeError,TypeError,false" {
				t.Errorf("of an argument: got %s, want true,TypeError,TypeError,false", got)
			}
			if got := stressRun(t, r, `for (var i = 0; i < 200; i++) size(`+c.make+`);
				thrown(Object.create(Map.prototype)) + thrown(Object.create(Set.prototype)) + size(new Map([[1, 2]])) + size(new Set([1, 2, 3]))`); got != "TypeErrorTypeError13" {
				t.Errorf("got %s, want TypeErrorTypeError13", got)
			}
		})
	}
}
