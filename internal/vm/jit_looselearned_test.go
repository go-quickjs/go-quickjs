//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// jitLooseSetup makes objects of loose layouts, each its own, which changes
// in place: deep's given a prototype four up from the one that has k, the
// last made with no prototype, and a property of their own; and an iterator
// whose next returns one result every step, made on such a prototype too.
const jitLooseSetup = `
	function deep(o, own) {
		var top = { __proto__: null, k: 1 }
		Object.setPrototypeOf(o, Object.create(Object.create(Object.create(top))))
		// Not by a write, whose cache would give the layout another.
		if (own) Object.defineProperty(o, 'z', { value: 1, writable: true, enumerable: true, configurable: true })
		return o
	}
	function read(o, n) { var c = 0; for (var i = 0; i < n; i++) c += o.k; return c / n }
	function sites(os, n) { var c = 0; for (var i = 0; i < n; i++) c += os[i % os.length].k; return c / n }
	function changes(o) {
		var out = [read(o, 3000)]
		o.k = 5; out.push(read(o, 3000))
		delete o.k; out.push(read(o, 3000))
		o.k = 7; out.push(read(o, 3000))
		return out.join()
	}
	function many(make) {
		var os = [], out = []
		for (var i = 0; i < 8; i++) { var o = deep(make(), true); for (var j = 0; j < i; j++) o['q' + j] = j; os.push(o) }
		out.push(sites(os, 4000))
		for (var o of os) o.k = 5
		out.push(sites(os, 4000))
		for (var o of os) delete o.k
		out.push(sites(os, 4000))
		return out.join()
	}
	function steps(proto) {
		var res = Object.create(proto), i = 0
		res.done = false; res.value = 0
		return { res: res, it: { [Symbol.iterator]() { i = 0; return this }, next() { i++; res.done = i > 100; res.value = i; return res } } }
	}
	function sum(it) { var s = 0; for (var v of it) s += v; return s }
	function sums(it, n) { var bad = 0; for (var i = 0; i < n; i++) if (sum(it) !== 5050) bad++; return bad }
	function moved(proto) {
		var s = steps(proto), out = [sums(s.it, 200)]
		delete s.res.value; s.res.value = 0; out.push(sums(s.it, 200))
		delete s.res.done; s.res.other = true; s.res.done = false; out.push(sums(s.it, 200))
		return out.join()
	}`

// jitLooseRuntime is a runtime of cfg that has run jitLooseSetup, and eval
// the string of an expression in it.
func jitLooseRuntime(t *testing.T, cfg Config) (r *Runtime, eval func(src string) string) {
	t.Helper()
	r = newTestRuntime(t, cfg)
	t.Cleanup(func() { r.Close() })
	r.jitStress = jitStressConfig{}
	r.SetJITBackground(false)
	eval = func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, "String("+src+")"))
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		return r.strGo(v.String())
	}
	if _, err := r.Run(compileForTest(t, jitLooseSetup)); err != nil {
		t.Fatal(err)
	}
	return r, eval
}

// What the JIT learns from an object of a loose layout holds after the
// object changes: a property of a prototype read past the ones a cache
// holds, or off a typed array (jitDeepReadOf), once the object is given the
// key itself and loses it again; and where the result an iterator's next
// returns has its done and value (jitRegStepNextSeen), once they move. The
// layout, which stays the object's as it changes, had been noted, and
// native code went on reading the prototype's property, and the place
// value had been in.
func TestJITLooseLayoutsLearned(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	type test struct{ src, want string }
	var cases []test
	for _, o := range []string{"new Uint8Array(4)", "new Float64Array(4)", "[2]", "new Map()", "new Date(0)", "function () {}"} {
		cases = append(cases,
			test{"changes(deep(" + o + ", false))", "1,5,1,7"},
			test{"changes(deep(" + o + ", true))", "1,5,1,7"},
			test{"many(function () { return " + o + " })", "1,5,1"})
	}
	for _, p := range []string{"null", "Object.create(null)", "{__proto__: null, q: 1}"} {
		cases = append(cases, test{"moved(" + p + ")", "0,0,0"})
	}
	for _, noBaseline := range []bool{false, true} {
		for _, warm := range []int{0, 8} {
			t.Run(fmt.Sprintf("nobaseline=%v/warm=%d", noBaseline, warm), func(t *testing.T) {
				t.Parallel()
				for _, c := range cases {
					// A runtime of its own, for the sites to meet only its.
					r, eval := jitLooseRuntime(t, Config{JIT: true, JITNoBaseline: noBaseline}.withNative(true))
					if warm > 0 {
						r.SetJITWarmUp(warm, warm)
					}
					if got := eval(c.src); got != c.want {
						t.Errorf("%s = %s, want %s", c.src, got, c.want)
					}
				}
			})
		}
	}
}

// The object learned from is given a layout that does not change in place,
// once (keptShape), and the code compiled for it: a loop reading one such
// object past a cache's prototypes, or stepping an iterator that returns
// one such result, makes no more calls of Go than for a plain object, and
// the read's function is never judged slow. An iterator that makes a result
// each step has one of them given a layout, not each.
func TestJITLooseLayoutGivenOnce(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, o := range []string{"new Uint8Array(4)", "[2]", "new Map()"} {
		r, eval := jitLooseRuntime(t, Config{JIT: true}.withNative(true))
		if _, err := r.Run(compileForTest(t, "var o = deep("+o+", true)")); err != nil {
			t.Fatal(err)
		}
		if s := r.objShape(globalObject(r, "o")); !s.loose || !s.unique {
			t.Fatalf("%s: the object's layout is loose %v, unique %v: the test tests nothing", o, s.loose, s.unique)
		}
		for range 6 {
			eval("read(o, 20000)")
		}
		s, calls, stubs, exits, uses := r.objShape(globalObject(r, "o")), r.jit.goCalls, r.jit.goStub, r.jit.hosts, jitNativeUsesForTest(r, "read")
		if got := eval("read(o, 20000)"); got != "1" {
			t.Errorf("%s: read %s, want 1", o, got)
		}
		if n := jitNativeUsesForTest(r, "read") - uses; n == 0 || r.jit.goCalls != calls || r.jit.goStub != stubs || r.jit.hosts != exits {
			t.Errorf("%s: %d native entries, %d calls of Go, %d exits; want some, 0, 0", o, n, r.jit.goCalls-calls+r.jit.goStub-stubs, r.jit.hosts-exits)
		}
		if l := jitCodeForTest(r, "read"); l == nil || l.entrySlow {
			t.Errorf("%s: read's code judged slow, or none", o)
		}
		if s.loose || r.objShape(globalObject(r, "o")) != s {
			t.Errorf("%s: the object's layout is loose %v, or not the one it was given", o, s.loose)
		}
	}
	goCalls := func(setup string) uint64 {
		r, eval := jitLooseRuntime(t, Config{JIT: true}.withNative(true))
		if _, err := r.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
		eval("sums(s.it, 400)")
		calls := r.jit.goCalls
		if got := eval("sums(s.it, 400)"); got != "0" {
			t.Errorf("%s: %s loops of 400 wrong", setup, got)
		}
		return r.jit.goCalls - calls
	}
	plain := goCalls("var s = steps(Object.prototype)")
	for _, proto := range []string{"null", "Object.create(null)"} {
		if n := goCalls("var s = steps(" + proto + ")"); n != plain {
			t.Errorf("a result on %s: %d calls of Go over 400 loops, a plain one's %d", proto, n, plain)
		}
	}
	r, eval := jitLooseRuntime(t, Config{JIT: true}.withNative(true))
	if _, err := r.Run(compileForTest(t, `var bare = Object.create(null), made = [], i = 0
		var fresh = { [Symbol.iterator]() { i = 0; return this }, next() { i++; var r = { __proto__: bare, done: i > 100, value: i }; made.push(r); return r } }`)); err != nil {
		t.Fatal(err)
	}
	if got := eval("sums(fresh, 60)"); got != "0" {
		t.Errorf("a result each step: %s loops of 60 wrong", got)
	}
	given, loose := 0, 0
	for _, v := range r.objElems(globalObject(r, "made")) {
		if s := r.objShape(v.Object()); s.loose {
			loose++
		} else {
			given++
		}
	}
	if given > 2 || loose == 0 {
		t.Errorf("of the results made one a step %d were given a layout, %d keep their own; want 2 at most, and the rest", given, loose)
	}
}
