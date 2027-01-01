//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// jitPropertyMadeNoted runs src, whose function fn has run once, and then
// has Go make for fn's native code (jitRegPropertyMade) fn's first
// instruction of one of ops -- of key, on the global recv, of val, a
// write -- with fn spending its budget, whose caches' changes are noted.
// It returns whether the site's cache filled, how many changes of fn's
// caches were noted, and the operation's error.
func jitPropertyMadeNoted(t *testing.T, src, fn string, ops []bytecode.ROp, key, recv string, val Value) (bool, uint64, error) {
	t.Helper()
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern(fn)).value().Object()).closure
	if cl == nil || cl.reg == nil {
		t.Fatalf("%s has no register code after its call", fn)
	}
	var w bytecode.RInstr
	found := false
	for _, x := range cl.reg.rc.Code {
		if slices.Contains(ops, x.Op()) {
			w, found = x, true
			break
		}
	}
	if !found || int(w.C()) >= len(cl.ic) {
		t.Fatalf("%s's register code has none of %v with a site", fn, ops)
	}
	r.jitRegLifeOf(cl).warming = true
	site := &cl.ic[w.C()]
	fills, before := site.fills, r.jit.icChanges
	o := r.objGetOwn(r.global, r.atoms.intern(recv)).value()
	_, err := r.jitRegPropertyMade(&frame{cl: cl}, w, r.atoms.intern(key), o, val)
	return site.fills != fills, r.jit.icChanges - before, err
}

// A read Go makes for native code (jitRegPropertyMade) whose site's cache
// fills with a getter's entry (cachedGet), and whose getter then throws,
// notes the fill as a change of the cache's state (regFilled,
// jitICChanged), once, as one that returns does.
func TestJITPropertyMadeNotesAFillBeforeAThrow(t *testing.T) {
	t.Parallel()
	filled, noted, err := jitPropertyMadeNoted(t, `
		var plain = { p: 1 };
		var thrower = { get p() { throw new TypeError("p's getter") } };
		function f(o) { return o.p }
		f(plain);
	`, "f", []bytecode.ROp{bytecode.RGetProp}, "p", "thrower", Undefined)
	if err == nil || !strings.Contains(err.Error(), "p's getter") {
		t.Fatalf("the read returned %v; want the getter's TypeError", err)
	}
	if !filled {
		t.Fatal("the read did not fill f's site: the test's shapes changed")
	}
	if noted != 1 {
		t.Fatalf("%d changes of f's caches noted for the read's fill, before its getter threw; want 1", noted)
	}
}

// Each of the three ways a read or write Go makes for native code fills
// its site's cache -- a write's (setPropCached), a method's read
// (cachedProp) and a read (cachedGet) -- is noted once.
func TestJITPropertyMadeNotesEachFillOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		src  string
		fn   string
		ops  []bytecode.ROp
		key  string
		val  Value
	}{
		{"write", `
			var first = { q: 0 };
			var other = { r: 0, q: 0 };
			function g(o) { o.q = 1 }
			g(first);
		`, "g", []bytecode.ROp{bytecode.RSetProp}, "q", Int(2)},
		{"method", `
			var first = { k() { return 1 } };
			function K() {}
			K.prototype.k = function () { return 2 };
			var other = new K();
			function m(o) { return o.k() }
			m(first);
		`, "m", []bytecode.ROp{bytecode.RGetMethod, bytecode.RGetMethodW}, "k", Undefined},
		{"read", `
			var first = { p: 1 };
			function P() {}
			P.prototype.p = 2;
			var other = new P();
			function f(o) { return o.p }
			f(first);
		`, "f", []bytecode.ROp{bytecode.RGetProp}, "p", Undefined},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			filled, noted, err := jitPropertyMadeNoted(t, tc.src, tc.fn, tc.ops, tc.key, "other", tc.val)
			if err != nil {
				t.Fatal(err)
			}
			if !filled {
				t.Fatalf("the %s did not fill %s's site: the test's shapes changed", tc.name, tc.fn)
			}
			if noted != 1 {
				t.Fatalf("%d changes of %s's caches noted for the %s's fill; want 1", noted, tc.fn, tc.name)
			}
		})
	}
}
