//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITFunctionNameWork reads each kind of function's name and length in
// optimized code: the right answers with no call of Go and no exit, but for
// a length the prototype chain has, which Go reads; and the same while the
// collector marks. The names are read unmade too: Go makes the string, once.
func TestJITFunctionNameWork(t *testing.T) {
	// Serial: holds the collector off (jitMarkingHeldForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	defer jitMarkingHeldForTest()()
	const n = 200
	for _, c := range funcNameWant {
		for _, prop := range []struct {
			fn, want string
			calls    int
		}{
			{"nameOf", c.name, 0},
			{"lengthOf", fmt.Sprint(c.length * n), map[bool]int{true: n}[c.inherited]},
		} {
			var work [2]jitMarkingWork
			for i, marking := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/marking=%v", c.kind, prop.fn, marking), func(t *testing.T) {
					// Serial: holds the collector off, its parent's hold.
					if marking {
						jitMarkingForTest(t)
					}
					calls := 0
					jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
					r := jitRuntimeForTest(t, Config{JIT: true})
					defer r.Close()
					if _, err := r.Run(compileForTest(t, funcNameKinds+`var it = kinds.`+c.kind)); err != nil {
						t.Fatal(err)
					}
					get := func(name string) Value { return r.objGetOwn(r.global, r.atoms.intern(name)).value() }
					run := func(n int) Value {
						res := r.RegNativeCall(get(prop.fn), []Value{get("it"), Int(n)}, false)
						if res.Err != nil || res.Skipped != "" {
							t.Fatalf("%v, skipped: %s", res.Err, res.Skipped)
						}
						return res.Value
					}
					for range 4 {
						run(64)
					}
					calls = 0
					st0 := r.RegNativeStats()
					v := run(n)
					st := r.RegNativeStats()
					if s, err := r.ToString(v); err != nil || r.strGo(s) != prop.want {
						t.Errorf("%v, %v, want %q", s, err, prop.want)
					}
					if st.Entries == st0.Entries {
						countErrorf(t, "did not run natively")
					}
					if calls != prop.calls {
						countErrorf(t, "%d calls of Go in %d reads, want %d", calls, n, prop.calls)
					}
					if g := st.Guards - st0.Guards; g != 0 {
						countErrorf(t, "%d guards failed", g)
					}
					work[i] = jitMarkingWork{calls: uint64(calls), hosts: st.Hosts - st0.Hosts, interpreted: st.Interpreted - st0.Interpreted}
				})
			}
			if work[0] != work[1] {
				countErrorf(t, "%s of %s: %+v, and while marking %+v", prop.fn, c.kind, work[0], work[1])
			}
		}
	}
}

// TestJITFunctionNameNotSlow runs loops that do nothing but read a
// function's name or length by the tiers' own budgets: their code is never
// judged slow, which it had been for the call of Go each read was, and a
// name's site, learned by the interpreter, has no guard to fail first.
func TestJITFunctionNameNotSlow(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range funcNameWant {
		for _, fn := range []string{"nameOf", "lengthOf"} {
			if fn == "lengthOf" && c.inherited {
				continue
			}
			r := newTestRuntime(t, Config{JIT: true})
			r.jitStress = jitStressConfig{}
			r.SetJITReport(true)
			if _, err := r.Run(compileForTest(t, funcNameKinds+`for (var i = 0; i < 20; i++) `+fn+`(kinds.`+c.kind+`, 20000)`)); err != nil {
				t.Fatal(err)
			}
			g := jitClosureRegForTest(r, jitGlobalClosure(r, fn))
			if g == nil {
				t.Errorf("%s of %s has no native code", fn, c.kind)
			} else if g.life.entrySlow || g.life.slowJudged != 0 {
				t.Errorf("%s of %s: judged slow %d times (now %v)", fn, c.kind, g.life.slowJudged, g.life.entrySlow)
			}
			if st := r.RegNativeStats(); fn == "nameOf" && st.Ended["guard failed at get_prop in nameOf"] != 0 {
				t.Errorf("%s of %s: %v", fn, c.kind, st.Ended)
			}
			r.Close()
		}
	}
}

// TestJITFunctionNameSemantics is TestFunctionNameSemantics by both tiers,
// each compiled as soon as it may be.
func TestJITFunctionNameSemantics(t *testing.T) {
	t.Parallel()
	for _, tier := range []string{"optimizing", "baseline"} {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/native=%v", tier, native), func(t *testing.T) {
				t.Parallel()
				if tier == "baseline" {
					if !blArch() || nativeBaselineTable == 0 || !native {
						t.Skip("no baseline code in this build")
					}
					setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineOnly, c.jit.blBatch = true, true, -1 })
				}
				cfg := nativeConfig(native)
				cfg.JIT = true
				funcNameSemantics(t, cfg)
			})
		}
	}
}

// TestBaselineFunctionNameExits reads each kind of function's name and
// length in baseline code: no exit to Go, but for a length the prototype
// chain has.
func TestBaselineFunctionNameExits(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector.
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	nativeCounting(t)
	setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineOnly, c.jit.blBatch = true, true, -1 })
	cfg := nativeConfig(true)
	cfg.JIT = true
	funcNameExits(t, cfg, func(r *Runtime, fn string) {
		if jitGlobalClosure(r, fn).closureCode.jitBL == nil {
			t.Fatalf("%s has no baseline code", fn)
		}
	})
}

// TestJITFunctionNameKept reads a function's name, or values of its table,
// and uses them after something has replaced the name or moved the table: a
// redefinition, by the name and by a computed key, a store, a delete, and a
// read of the name another object inherits, which makes the function's name
// and length properties ahead of those it has (settleOwnNames). Native code
// reads a value's pointer again from the cell it came from, so it must know
// each of them for a store, or the cell must not change.
func TestJITFunctionNameKept(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function fresh() { return function original(a, b) {} }
		function open(i) { return Object.defineProperty(fresh(), 'name', { value: 'opened' + i, writable: true, configurable: true }) }
		function of(i) { return i & 1 ? fresh() : open(i) }
		function wr(a, k, w) { a[k] = w }
		function at(o, k) { return o[k] }
		const objs = []
		for (let j = 0; j < 60; j++) { const o = { ['z' + j % 13]: j, name: 'n' + j, length: j }; o[j % 5] = 'e'; objs.push(o) }
		for (let j = 0; j < 60; j++) {
			at(objs[j], ['name', 'length', 'z' + j % 13, j % 5][j % 4]);
			wr(objs[j], ['name', 'k' + j % 9, j % 5][j % 3], 1); wr([1, 2, 3], j % 3, 1)
		}

		function redefined(i) { const f = of(i), t = f.name; Object.defineProperty(f, 'name', { value: 'w' + i }); return t.length + t + f.name }
		function computed(i, k) { const f = of(i), t = f.name; Object.defineProperty(f, k, { value: i & 2 ? 'w' + i : { i } }); return t.length + t + typeof f.name }
		function stored(i, k) { const f = open(i), t = f.name; wr(f, k, i & 2 ? 'w' + i : i); return t.length + t + f.name }
		function deleted(i, k) { const f = of(i), t = f.name; delete f[k]; return t.length + t + '|' + f.name }
		function relength(i, k) { const f = fresh(), t = f.length; Object.defineProperty(f, k, { value: 'w' + i }); return t + f.length }

		function holder(i) { const h = fresh(); h.first = { v: 'one' + i }; h.second = { v: 'two' + i }; h.third = { v: 'three' + i }; if (i & 1) h.fourth = i; return h }
		const heirs = [
			h => Object.create(h),
			h => ({ __proto__: h }),
			h => { class A {} Object.setPrototypeOf(A.prototype, h); return new A },
			h => Object.setPrototypeOf([1, 2], h),
			h => Object.setPrototypeOf(function () {}, Object.create(h)),
		]
		function named(h, o) { const t = h.first, u = h.second; const s = o.name; return t.v + u.v + s }
		function keyed(h, o, k) { const t = h.first, u = h.second; const s = at(o, k); return t.v + u.v + s }
		function inherited(i, way) { const h = holder(i); return named(h, heirs[way](h)) }
		function inheritedAt(i, way, k) { const h = holder(i); return keyed(h, heirs[way](h), k) }

		function each(f, a, b) { let s = ''; for (let i = 0; i < 24; i++) s += f(i, a, b) + ','; return s }
	`
	calls := []string{`redefined`, `computed, 'name'`, `stored, 'name'`, `deleted, 'name'`, `relength, 'length'`}
	for way := range 5 {
		calls = append(calls, fmt.Sprintf(`inherited, %d`, way), fmt.Sprintf(`inheritedAt, %d, 'name'`, way), fmt.Sprintf(`inheritedAt, %d, 'length'`, way))
	}
	for _, call := range calls {
		t.Run(call, func(t *testing.T) {
			t.Parallel()
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
			_, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, setup)
			for range 8 {
				run("each(" + call + ")")
			}
		})
	}
}

// TestJITInheritedFunctionLength reads the length of functions whose own was
// deleted: what the prototype chain has, from a function that answers it
// itself and goes on doing so, no read making its length a property, or from
// a table, with no frame made for the read (GoCalls), and a getter's and a
// proxy's with one, whose receiver is the function read; the same while the
// collector marks.
func TestJITInheritedFunctionLength(t *testing.T) {
	// Serial: holds the collector off (jitMarkingHeldForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	defer jitMarkingHeldForTest()()
	const setup = `
		function bare(f) { delete f.length; return f }
		function two(a, b) {}
		function having(d) { return Object.defineProperty(function (a) {}, "length", d) }
		var bound = function (a, b, c) {}.bind(null, 1); bound.prototype = {};
		var got, getter = having({ get() { got = this; return 5 } });
		var kinds = {
			own: bare(class { static x = 1 }),
			parent: bare(class extends two {}),
			parentDeleted: bare(class extends bare(class extends two {}) {}),
			rootDeleted: bare(class extends bare(function (a, b, c) {}) {}),
			redefined: bare(class extends having({ value: 9 }) {}),
			notNumber: bare(class extends having({ value: "12" }) {}),
			bound: bare(class extends bound {}),
			getter: bare(class extends getter {}),
			proxy: bare(class extends new Proxy(two, { get(t, k, r) { got = r; return k === "length" ? 6 : t[k] } }) {}),
			object: Object.setPrototypeOf(bare(function (a) {}), { length: 7 }),
			none: Object.setPrototypeOf(bare(function (a) {}), null),
		};
		var root = Function.prototype;
		function lengthOf(f, n) { var x; for (var i = 0; i < n; i++) x = f.length; return x }
	`
	const n = 200
	for _, c := range []struct {
		kind, want string
		// answers names the function whose own answer the length is.
		answers string
		framed  uint64
	}{
		{"own", "0", "root", 0}, {"parent", "2", "two", 0}, {"parentDeleted", "2", "two", 0}, {"rootDeleted", "0", "root", 0},
		{"redefined", "9", "", 0}, {"notNumber", "12", "", 0}, {"bound", "2", "", 0}, {"getter", "5", "", n}, {"proxy", "6", "", n},
		{"object", "7", "", 0}, {"none", "undefined", "", 0},
	} {
		var work [2]jitMarkingWork
		for i, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", c.kind, marking), func(t *testing.T) {
				// Serial: holds the collector off, its parent's hold.
				if marking {
					jitMarkingForTest(t)
				}
				r := jitRuntimeForTest(t, Config{JIT: true})
				defer r.Close()
				if _, err := r.Run(compileForTest(t, setup+"var it = kinds."+c.kind)); err != nil {
					t.Fatal(err)
				}
				get := func(name string) Value { return r.objGetOwn(r.global, r.atoms.intern(name)).value() }
				run := func(n int) Value {
					res := r.RegNativeCall(get("lengthOf"), []Value{get("it"), Int(n)}, false)
					if res.Err != nil || res.Skipped != "" {
						t.Fatalf("%v, skipped: %s", res.Err, res.Skipped)
					}
					return res.Value
				}
				for range 4 {
					run(64)
				}
				st0 := r.RegNativeStats()
				v := run(n)
				st := r.RegNativeStats()
				if s, err := r.ToString(v); err != nil || r.strGo(s) != c.want || v.IsString() != (c.kind == "notNumber") {
					t.Errorf("%v, %v, want %s", s, err, c.want)
				}
				if st.Entries == st0.Entries {
					t.Error("did not run natively")
				}
				if g := st.GoCalls - st0.GoCalls; g != c.framed {
					t.Errorf("%d reads of %d on a frame, want %d", g, n, c.framed)
				}
				if got := get("got"); c.framed != 0 && !got.sameBits(get("it")) {
					t.Error("the receiver was not the function read")
				}
				if c.answers != "" && !r.objSynthesizes(get(c.answers).Object(), atomLength) {
					t.Errorf("the reads made %s's length a property", c.answers)
				}
				work[i] = jitMarkingWork{calls: st.GoCalls - st0.GoCalls, hosts: st.Hosts - st0.Hosts, interpreted: st.Interpreted - st0.Interpreted}
			})
		}
		if work[0] != work[1] {
			t.Errorf("%s: %+v, and while marking %+v", c.kind, work[0], work[1])
		}
	}
}
