//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// madeInside is the way of insideBreaks that gives a layout's objects all
// the room that fits in one, and no more.
const madeInside = "made for more than fits, as a pool is filled"

// insideBreaks is each way an object with its values in a table of its own
// comes to a layout whose every object had them in its allocation: setup
// defines mk, a new object of the layout with its values in it, with
// property b 7, and arg, what op is given: one that keeps the layout's
// promise, or, arg(true), one that breaks it. op, the text of a function's
// body over x, gives an object of the layout, whose b is 42. One way breaks
// nothing (madeInside).
var insideBreaks = []struct{ name, setup, op string }{
	{"outgrown along a cached transition", `
		function P() { this.a = 1 }
		var small = []; for (let i = 0; i < 40; i++) small.push(new P);
		{ const p = new P; p.z = 1; p.y = 1; p.x = 1 }
		var mk = () => { const p = new P; p.b = 7; return p };
		var arg = brk => brk ? small.pop() : new P;`,
		`x.b = 42; return x`},
	{"outgrown by a computed key", `
		function P() { this.a = 1 }
		var small = []; for (let i = 0; i < 40; i++) small.push(new P);
		{ const p = new P; p.z = 1; p.y = 1; p.x = 1 }
		var key = ["b", "b"];
		var mk = () => { const p = new P; p.b = 7; return p };
		var arg = brk => brk ? small.pop() : new P;`,
		`x[key[x.a]] = 42; return x`},
	{madeInside, `
		function P(n) { this.b = n }
		var mk = () => new P(7);
		for (var i = 0; i < 7; i++) new P;
		var grow = o => {` + strings.ReplaceAll(thisProps(90), "this", "o") + `};
		var arg = brk => { if (brk) grow(new P(1)); return 42 };`,
		`let r; for (let i = 0; i < 300; i++) r = new P(x); return r`},
	{"the last key deleted", `
		function mk() { const o = { a: 1, b: 7 }; return o }
		var full = () => { const o = mk(); o.b = 42; return o };
		var arg = brk => { const o = full(); if (brk) o.c = 1; return o };`,
		`if ("c" in x) delete x.c; return x`},
	{"given a prototype", `
		var p2 = { z: 1 };
		var mk = () => { const o = { a: 1, b: 7 }; Object.setPrototypeOf(o, p2); return o };
		mk(); mk();
		var arg = brk => { if (!brk) return { a: 1, b: 42 }; const o = { a: 1, b: 42 }; o.c = 1; delete o.c; return o };`,
		`Object.setPrototypeOf(x, p2); return x`},
	{"an attribute changed", `
		var hide = { enumerable: false };
		function mk() { const o = { a: 1, b: 7 }; Object.defineProperty(o, "a", hide); return o }
		var arg = brk => { if (!brk) return { a: 1, b: 42 }; const o = { a: 1, b: 42 }; o.c = 1; delete o.c; return o };`,
		`Object.defineProperty(x, "a", hide); return x`},
	{"a WeakMap's key", `
		var m = new WeakMap;
		function P(n) { this.a = 1; this.b = n }
		var small = []; for (let i = 0; i < 40; i++) small.push(new P(42));
		{ const p = new P(1); p.z = 1; p.y = 1; p.x = 1 }
		var mk = () => { const o = new P(7); m.set(o, 1); return o };
		var arg = brk => brk ? small.pop() : new P(42);`,
		`m.set(x, 2); return x`},
	{"an index", `
		function P(n) { this.a = 1; this.b = n }
		var small = []; for (let i = 0; i < 40; i++) small.push(new P(42));
		{ const p = new P(1); p.z = 1; p.y = 1; p.x = 1 }
		var mk = () => { const o = new P(7); o[3] = 1; return o };
		var arg = brk => brk ? small.pop() : new P(42);`,
		`x[3] = 2; return x`},
}

// Code that reads an object's values in the object, relying on its layout,
// is not run on past the moment an object of the layout has them elsewhere:
// a frame live across it -- waiting for a script function that did it, for a
// built-in that called one, or having done it itself, by a call of Go that
// may make no frame -- reads the new object's values where they are, and so
// does every frame after. Each answer is the interpreter's.
func TestJITInsideBreaks(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, way := range []struct{ name, live string }{
		{"in a function called", `function live(o, x) { let s = 0; for (let i = 0; i < 3; i++) s += o.b; const q = op(x); return s * 100 + q.b * 10 + o.b }`},
		{"in a built-in's callback", `const one = [0]; function live(o, x) { let s = 0; for (let i = 0; i < 3; i++) s += o.b; const q = one.map(() => op(x))[0]; return s * 100 + q.b * 10 + o.b }`},
		{"in the frame itself", `function step(x) { OP } function live(o, x) { let s = 0; for (let i = 0; i < 3; i++) s += o.b; const q = (x => { OP })(x); return s * 100 + q.b * 10 + o.b }`},
		{"in a loop's turn", `function live(o, x) { let s = 0, q = o; for (let i = 0; i < 6; i++) { s += q.b; if (i == 2) { q = op(x) } } return s * 10 + o.b }`},
	} {
		for _, b := range insideBreaks {
			for _, marking := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/marking=%v", b.name, way.name, marking), func(t *testing.T) {
					if marking {
						jitMarkingForTest(t)
					} else {
						t.Parallel()
					}
					src := b.setup + "\nfunction op(x) { " + b.op + " }\n" + strings.ReplaceAll(way.live, "OP", b.op) + `
						var out = [];
						for (let r = 0; r < 60; r++) out.push(live(mk(), arg(false)));
						out.push("break");
						for (let r = 0; r < 3; r++) out.push(live(mk(), arg(true)));
						for (let r = 0; r < 20; r++) out.push(live(mk(), arg(r % 2 == 0 && r < 4)));
						out.join()`
					want := ""
					for i, cfg := range []Config{{}, {JIT: true}} {
						r := newTestRuntime(t, cfg.withNative(true))
						if cfg.JIT {
							r.SetJITWarmUp(8, 8)
							r.SetJITBackground(false)
						}
						v, err := r.Run(compileForTest(t, src))
						if err != nil {
							t.Fatal(err)
						}
						got := r.strGo(v.String())
						if i == 0 {
							want = got
							continue
						}
						if got != want {
							t.Errorf("compiled:\n%s\nthe interpreter:\n%s", got, want)
						}
						relied, broken, direct, _ := r.JITInsideCounts()
						if relied == 0 || direct == 0 {
							countErrorf(t, "%d layouts relied on in %d cases: want one at least", relied, direct)
						}
						if want := b.name != madeInside && b.name != "a WeakMap's key"; (broken != 0) != want {
							// What fills a pool may not break the code that
							// asked (newRoomyObject), and engine-heap WeakMaps
							// store entries in ephemeron tables without moving
							// an object's inline properties apart.
							countErrorf(t, "%d layouts relied on broken, want one: %v", broken, want)
						}
						checkApartNow(t, r, b.name)
					}
				})
			}
		}
	}
}

// A literal compiled while code relies on objects of its keys having their
// values in them, whose objects then come to be given more properties than
// fit in one: its pool is filled with the room learned for the code that
// asked, which that may not break, so its objects have what room fits in
// them. Made with none, each left native code at the literal's first
// field, at every evaluation, and the code was compiled again for it
// without end.
func TestJITInsideLiteralLearnsWideRoom(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	r.SetJITWarmUp(8, 8)
	r.SetJITBackground(false)
	run := func(src string) string {
		v, err := r.Run(compileForTest(t, "String("+src+")"))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	if _, err := r.Run(compileForTest(t, `
		function mk(v) { let n = 0; for (let i = 0; i < 5; i++) n += i; return { a: v, b: 1, c: 2, d: 3, e: n - 6 } }
		const kept = []; for (let i = 0; i < 20; i++) kept.push(mk(i));
		function sum(n) { let s = 0; for (let i = 0; i < n; i++) { const o = kept[i]; s += o.a + o.e } return s }`)); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		run("mk(1).a + sum(20)")
	}
	// Given its properties by a program of its own, which no code is
	// compiled for, so that the literal goes on in native code.
	grow := strings.ReplaceAll(thisProps(90), "this", "o")
	for range 300 {
		if got := run("(() => { const o = mk(1); " + grow + "return o.a + o.p11 + sum(20) })()"); got != "272" {
			t.Fatalf("the sums: %s, want 272", got)
		}
	}
	if n := r.JITStats().Hosts; n > 20 {
		t.Errorf("%d host exits in 300 evaluations of a literal, want none each", n)
	}
	if relied, _, _, _ := r.JITInsideCounts(); relied == 0 {
		t.Error("no layout relied on")
	}
}
