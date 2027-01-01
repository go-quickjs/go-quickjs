//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// ctorKeepsSetup makes functions that read objects from a property, an
// element and a captured variable, have a construction write all three
// over, and use what they read: with(name, n, w) runs name's n times, w
// written, and answers 'ok', or what the first that read otherwise did.
func ctorKeepsSetup() string {
	var b strings.Builder
	b.WriteString(`
	const other = { v: -1 };
	let cap, W, got, errs = 0;
	class Ret { constructor(o) { return o } }
	const at = {};
	// Objects of a dozen layouts, so that a site that writes them gives up.
	function target(i, wide) {
		const o = wide ? { ['q' + i % 12]: 1 } : {};
		o.x = { v: i }; o[0] = { v: i }; cap = { v: i };
		return o;
	}
	function each(name, n, w, wide) {
		W = w;
		const made = at[name];
		for (let i = 0; i < n; i++) {
			const o = target(i, wide), F = made[i % made.length];
			got = undefined;
			F(o, i);
			if (got !== 3 * i) return name + ' read ' + got + ' at ' + i;
		}
		return 'ok';
	}
`)
	const read, use = "const t = o.x, u = o[0], c = cap;", "got = t.v + u.v + c.v;"
	const write = "o.x = W; o[0] = W; cap = W;"
	// Parents: one, closures of one code, and of codes of their own.
	fmt.Fprintf(&b, "class P { constructor(o, fails) { %s if (fails) throw new RangeError('no') } }\n", write)
	fmt.Fprintf(&b, "const same = Array.from({ length: 6 }, (_, k) => class { constructor(o, fails) { this.k = k; %s if (fails) throw new RangeError('no') } });\n", write)
	b.WriteString("const codes = [")
	for k := range 6 {
		fmt.Fprintf(&b, "class { constructor(o, fails) { this.k%d = %d; %s if (fails) throw new RangeError('no') } }, ", k, k, write)
	}
	b.WriteString("];\n")
	for _, c := range []struct{ name, ctor string }{
		// The parent's constructor writes.
		{"super", "constructor(o, i) { " + read + " super(o); " + use + " }"},
		// A second super() constructs, and throws.
		{"twice", "constructor(o, i) { super(o); o.x = { v: i }; o[0] = { v: i }; cap = { v: i }; " + read + " try { super(o) } catch (e) { errs++ } " + use + " }"},
		// One after a super() that threw.
		{"retry", "constructor(o, i) { " + read + " try { super(o, true) } catch (e) { errs++ } super(o); " + use + " }"},
		// An arrow's super().
		{"arrow", "constructor(o, i) { const s = () => super(o); " + read + " s(); " + use + " }"},
	} {
		fmt.Fprintf(&b, "const %sOf = B => class extends B { %s };\n", c.name, c.ctor)
		for _, p := range []struct{ name, of string }{{"One", "[P]"}, {"Same", "same"}, {"Codes", "codes"}} {
			fmt.Fprintf(&b, "at.%s%s = %s.map(%sOf).map(D => (o, i) => new D(o, i));\n", c.name, p.name, p.of, c.name)
		}
	}
	// Fields defined on an object that has them, a parent's constructor's.
	fmt.Fprintf(&b, "const key = 'x';\n")
	for _, c := range []struct{ name, fields string }{
		{"fields", "x = W; 0 = W; c = cap = W;"},
		{"computed", "[key] = W; [key.length - 1] = W; c = cap = W;"},
	} {
		fmt.Fprintf(&b, "const %sOf = () => class extends Ret { %s constructor(o, i) { %s super(o); %s } };\n", c.name, c.fields, read, use)
		fmt.Fprintf(&b, "at.%sOne = [%sOf()].map(D => (o, i) => new D(o, i));\n", c.name, c.name)
		fmt.Fprintf(&b, "at.%sSame = Array.from({ length: 6 }, %sOf).map(D => (o, i) => new D(o, i));\n", c.name, c.name)
	}
	// new writes, of a function read before it.
	for _, p := range []struct{ name, of string }{{"One", "[P]"}, {"Same", "same"}, {"Codes", "codes"}} {
		fmt.Fprintf(&b, "{ const Fs = %s; const f = (o, i) => { const F = Fs[i %% Fs.length]; %s new F(o); %s }; at.new%s = [f] }\n", p.of, read, use, p.name)
	}
	// The prototype of new.target, which a getter gives, writing.
	fmt.Fprintf(&b, `{
		class D extends Object { constructor(o, i) { %s super(); %s } }
		let o1; const N = Object.defineProperty(function () { }.bind(), 'prototype', { get() { const o = o1; %s return D.prototype } });
		at.getter = [(o, i) => { o1 = o; Reflect.construct(D, [o, i], N) }];
	}`, read, use, write)
	return b.String()
}

// A value read from a property, an element or a captured variable before a
// construction that writes it over -- the constructor new or super() calls,
// known natively or left to Go, a class's fields defined on an object that
// has them, a second super(), the getter new.target's prototype is of --
// and used after it is the value read, whether an object was written in its
// place or a number. The call is a store of any key to the compiler
// (allocOnly), which keeps such a value where it is made.
func TestJITConstructionKeepsWhatItOverwrites(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	names := []string{"fieldsOne", "fieldsSame", "computedOne", "computedSame", "newOne", "newSame", "newCodes", "getter"}
	for _, c := range []string{"super", "twice", "retry", "arrow"} {
		names = append(names, c+"One", c+"Same", c+"Codes")
	}
	for _, marking := range jitMarkingModes() {
		for _, stress := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
			t.Run(fmt.Sprintf("marking=%v/deopt=%d", marking, stress.deopt), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.jitStress = stress
				if _, err := r.Run(compileForTest(t, ctorKeepsSetup())); err != nil {
					t.Fatal(err)
				}
				for range 4 {
					for _, name := range names {
						for _, form := range []string{"other, false", "7, false", "other, true", "7, true"} {
							v, err := r.Run(compileForTest(t, fmt.Sprintf("each('%s', 600, %s)", name, form)))
							if err != nil {
								t.Fatalf("%s, %s: %v", name, form, err)
							}
							if got := r.strGo(v.String()); got != "ok" {
								t.Errorf("%s, %s: %s", name, form, got)
							}
						}
					}
				}
			})
		}
	}
}
