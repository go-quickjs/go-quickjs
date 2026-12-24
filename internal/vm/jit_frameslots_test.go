//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// frameSlotsPrelude gives act, the callee, whose call of look has the
// memory meter walk the stack while its native caller's frame lies below.
const frameSlotsPrelude = `
	const ob = {v: 1};
	let keep = null;
	function act(i) {
		look();
		for (let k = 0; k < 8; k++) keep = [k, {v: k}];
		return i;
	}
`

// Every slot of a native caller's frame, below the stack's top while its
// callee runs, is a value whole or one the memory meter does not follow:
// a pointer word lies beside its own number word, not beside the kind of
// what the stack held there before, by which the meter had followed a
// string as an object, or a function's cells as one, and the process
// ended. The kinds: a string character whose pointer word a call records
// (its number word saved elsewhere), a phi of one, a captured binding's
// and a property's value, a call's result, a BigInt's box, the cells of
// captured locals, with a closure of them kept and not, the arguments a
// function keeps, a derived constructor's this, a loop a built-in's call
// is made into, a generator's level, and an inlined caller's.
func TestJITFrameSlotsWhole(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, x := range []struct{ name, src, want string }{
		{"a character", `
			function f(n) {
				const t = "abcdefgh"; let s = 0;
				for (let i = 0; i < n; i++) {
					const c = t.charAt(i & 7), d = t[i & 7];
					s += act(i);
					if (c !== d) return -1;
					s += c.length;
				}
				return s;
			}`, "820"},
		{"a phi of a character and a constant", `
			function f(n) {
				const t = "abcdefgh"; let s = 0;
				for (let i = 0; i < n; i++) {
					const c = i & 1 ? t[i & 7] : "z";
					s += act(i);
					s += c === "z" ? 1 : c.length;
				}
				return s;
			}`, "820"},
		{"a binding and a property", `
			let b = "x", o = {p: "y"};
			function f(n) {
				let s = 0;
				for (let i = 0; i < n; i++) {
					const c = b, d = o.p;
					s += act(i);
					b = i & 1 ? "x" : "w"; o.p = i & 1 ? ob : "y";
					s += c.length + (d === ob ? 1 : 1);
				}
				return s;
			}`, "860"},
		{"a call's result", `
			function make(i) { return i & 1 ? "xy" : ob }
			function f(n) {
				let s = 0;
				for (let i = 0; i < n; i++) {
					let c = make(i);
					if (i % 3 === 0) c = "q";
					s += act(i);
					s += c === ob ? 1 : c.length > 0 ? 1 : 0;
				}
				return s;
			}`, "820"},
		{"a BigInt", `
			function f(n) {
				let s = 0, b = 1n;
				for (let i = 0; i < n; i++) {
					b = BigInt.asUintN(64, b * 3n + 1n);
					s += act(i);
					if (b !== 0n) s++;
				}
				return s;
			}`, "820"},
		{"cells", `
			function g(i) {
				let x = 1, y = 0;
				const add = () => { y += x };
				add();
				y += act(i);
				return y;
			}
			function f(n) {
				let s = 0;
				for (let i = 0; i < n; i++) {
					if (i % 10 === 0) fill(ob);
					s += g(i);
				}
				return s;
			}`, "820"},
		{"cells kept", `
			let got = null;
			function g(i) {
				let x = 1, y = 0;
				got = () => { y += x };
				got();
				y += act(i);
				return y;
			}
			function f(n) {
				let s = 0;
				for (let i = 0; i < n; i++) {
					if (i % 10 === 0) fill(ob);
					s += g(i);
				}
				return s;
			}`, "820"},
		{"arguments", `
			function g(a) {
				let s = 0;
				for (let i = 0; i < arguments.length; i++) { s += act(i); s += arguments[i].v }
				return s;
			}
			function f(n) { return g(ob, ob, ob, ob) }`, "10"},
		{"a derived constructor", `
			class A { constructor(i) { this.a = act(i) } }
			class B extends A { constructor(i) { super(i); this.b = act(1) } }
			function f(n) {
				let s = 0;
				for (let i = 0; i < n; i++) { const o = new B(i); s += o.a + o.b }
				return s;
			}`, "820"},
		{"a class with no constructor", `
			class A { constructor(i) { this.a = act(i) } }
			class B extends A {}
			class C { b = 1 }
			class D extends B {}
			function f(n) {
				let s = 0;
				for (let i = 0; i < n; i++) s += i & 1 ? new B(i).a + new C().b : new D(i).a + 1;
				return s;
			}`, "820"},
		{"a class with no constructor of one that calls super", `
			class Z { constructor(s) { this.k = s.length } }
			class A extends Z { constructor(i, s) { super(s); this.a = i; this.b = act(1) } }
			class B extends A {}
			class C extends B {}
			function g(n) { let s = 0; for (let i = 0; i < n; i++) { const o = new B(i, "u"); s += o.a + o.k } return s }
			function h(n) { let s = 0; for (let i = 0; i < n; i++) { const o = new C(i, "u"); s += o.a + o.k } return s }
			function f(n) { fill("abc"); const s = g(n); fill("abc"); return s === h(n) ? s : -1 }`, "820"},
		{"a class with no constructor of a built-in's", `
			class A extends Array { constructor(i) { super(); this.a = act(i) } }
			class B extends A {}
			class E extends Error { constructor(i) { super("e"); this.a = act(i) } }
			class F extends E {}
			class G extends Array {}
			function f(n) {
				let s = 0;
				for (let i = 0; i < n; i++) {
					if (i % 10 === 0) fill(ob);
					s += i & 1 ? new B(i).a : new F(i).a;
					s += new G(1, 2).length - 1;
				}
				return s;
			}`, "820"},
		{"a loop of a built-in's call", `
			const xs = Array.from({length: 40}, (_, i) => i);
			function f(n) {
				let s = 0;
				xs.forEach((x) => { s += act(x) + 1 });
				return s + xs.map((x) => act(x)).length - 40;
			}`, "820"},
		{"a generator", `
			function* g(n) { const c = "abc"[n & 1]; for (let i = 0; i < n; i++) { act(i); yield i + c.length } }
			function f(n) {
				let s = 0;
				for (const x of g(n)) s += x;
				return s;
			}`, "820"},
		{"an inlined caller", `
			function h(t, i) { const c = t[i & 7]; const r = act(i); return r + c.length }
			function f(n) {
				let s = 0;
				for (let i = 0; i < n; i++) s += h("abcdefgh", i);
				return s;
			}`, "820"},
	} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			for _, noInline := range []bool{false, true} {
				if noInline {
					regNoInline(t)
				}
				for _, noBaseline := range []bool{false, true} {
					r := callStateRuntime(t, Config{JIT: true, JITNoBaseline: noBaseline, MemoryLimit: 1 << 30})
					walks, looks := 0, 0
					r.global.setOwnRaw(r.atoms.intern("look"), r.NewFunction("look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
						// One look in 23, each of a function's looks in
						// turn: a walk reads the runtime's every object.
						if looks++; looks%23 == 0 {
							walks++
							r.meter.walk(r)
						}
						return Undefined, nil
					}), propDefault)
					r.global.setOwnRaw(r.atoms.intern("fill"), r.NewFunction("fill", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
						// The object in every slot of the free stack.
						end := min(len(r.stack), r.stackTop+400)
						for i := r.stackTop; i < end; i++ {
							r.stack[i] = args[0]
						}
						r.stackHigh = max(r.stackHigh, end)
						return Undefined, nil
					}), propDefault)
					v, err := r.Run(compileForTest(t, frameSlotsPrelude+x.src+`
						const out = new Set();
						for (let j = 0; j < 30; j++) { fill(ob); out.add(f(40)) }
						[...out].join()`))
					if err != nil {
						t.Fatal(err)
					}
					if got := v.String().Go(); got != x.want {
						t.Errorf("baseline tier %v, inlining %v: %s, want %s", !noBaseline, !noInline, got, x.want)
					}
					if r.JITStats().SSAEntries == 0 || walks == 0 {
						t.Errorf("baseline tier %v, inlining %v: nothing ran natively, or nothing was walked", !noBaseline, !noInline)
					}
				}
			}
		})
	}
}

// The same under a memory limit alone, no host function calling for the
// walk: the scripts' own allocations make the meter walk the stack while
// a native caller's frame lies below, and fill, a function of many locals,
// or junk, a recursion, leaves its argument in the slots that frame then
// takes. Each ended the process, or ran out of memory it had not used,
// where the slot it is for was written by half: a call's record of a
// character, the cells of captured locals, and the class extended in the
// window of a construction of a class with no constructor of its own.
func TestJITFrameSlotsUnderALimit(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var fill strings.Builder
	fill.WriteString("function fill(o) { const ")
	for i := range 120 {
		fmt.Fprintf(&fill, "l%d = o, ", i)
	}
	fill.WriteString("n = 0; return n")
	for i := range 120 {
		fmt.Fprintf(&fill, " + (l%d === o ? 0 : 1)", i)
	}
	fill.WriteString(" }\n")
	// long is a callee of a long body, which calls act.
	var long strings.Builder
	long.WriteString("function long(i) { let u = 0, w = i;\n")
	for i := range 120 {
		fmt.Fprintf(&long, "w = (w * %d + %d) | 0; if (w === %d) u += w;\n", i+3, i, i*7919)
	}
	long.WriteString("if (u === 1.5) return 0; return act(i) }\n")
	const act = `
		let keep = null; const ob = {v: 1};
		function act(i) { for (let k = 0; k < 30; k++) keep = [k, k, k, {v: k}]; return i }
		function junk(n, a, b, c, d) {
			if (n === 0) return 0;
			const e = a, g = b, h = c, k = d;
			const r = junk(n - 1, e, g, h, k);
			return r + (e === g ? 0 : 1);
		}
	`
	const chain = `
		class Z { constructor(s) { this.s = s; this.k = s.length } }
		class A extends Z { constructor(i, s) { super(s); this.a = i; this.b = act(1) } }
		class B extends A {}
		function f(n) { let s = 0; for (let i = 0; i < n; i++) s += new B(i, "u").a + 1; return s }
		let t = 0;
		for (let j = 0; j < 200; j++) { t += fill(%s); t += f(300) }
		String(t)`
	for _, x := range []struct{ name, src, want string }{
		{"a character", `
			function f(n, t) {
				let s = 0;
				for (let i = 0; i < n; i++) {
					const c = t.charAt(i & 7), d = t[i & 7];
					s += long(i);
					if (c !== d) return -1;
					s += c.length;
				}
				return s;
			}
			let t = 0;
			for (let j = 0; j < 400; j++) { t += junk(12, ob, ob, ob, ob); t += f(200, "abcdefgh") }
			String(t)`, "8040000"},
		{"cells", `
			function g(i) {
				let x = i, y = 0;
				const add = () => { y += x };
				for (let j = 0; j < 40; j++) { add(); act(j) }
				return y;
			}
			let t = 0;
			for (let j = 0; j < 2000; j++) { t += fill(ob); t += g(j) }
			String(t)`, "79960000"},
		{"a class with no constructor, over strings", fmt.Sprintf(chain, `"abc"`), "9030000"},
		{"a class with no constructor, over symbols", fmt.Sprintf(chain, `Symbol.iterator`), "9030000"},
		{"a class with no constructor, over BigInts", fmt.Sprintf(chain, `10n ** 40n`), "9030000"},
	} {
		for _, noBaseline := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/baseline=%v", x.name, !noBaseline), func(t *testing.T) {
				t.Parallel()
				r := callStateRuntime(t, Config{JIT: true, JITNoBaseline: noBaseline, MemoryLimit: 4500000})
				v, err := r.Run(compileForTest(t, fill.String()+long.String()+act+x.src))
				if err != nil {
					t.Fatal(err)
				}
				if got := v.String().Go(); got != x.want {
					t.Errorf("%s, want %s", got, x.want)
				}
				if r.JITStats().SSAEntries == 0 {
					t.Error("nothing ran natively")
				}
			})
		}
	}
}
