//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// An update of a constant global through the global object, in code compiled
// for other objects, ends the binding's constancy: code that took its value
// reads the new one.
func TestJITUpdateOfConstantGlobal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, update string }{
		{"step", "stepAll([globalThis])"},
		{"add", "addAll([globalThis], 3)"},
		{"store", "storeAll([globalThis], limit + 1)"},
		{"megamorphic store", "storeMany([globalThis], limit + 1)"},
		{"megamorphic update", "stepMany([globalThis])"},
		{"keyed", "storeKeyed([globalThis], 'limit', limit + 1)"},
		{"keyed update", "stepKeyed([globalThis], 'limit')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			both := jitBothForTest(t, `
				var limit = 5
				function read(n) { let s = 0; for (let i = 0; i < n; i++) s += limit; return s }
				function stepAll(os) { for (let i = 0; i < os.length; i++) os[i].limit++ }
				function addAll(os, x) { for (let i = 0; i < os.length; i++) os[i].limit += x }
				function storeAll(os, x) { for (let i = 0; i < os.length; i++) os[i].limit = x }
				function storeMany(os, x) { for (let i = 0; i < os.length; i++) os[i].limit = x }
				function stepMany(os) { for (let i = 0; i < os.length; i++) os[i].limit++ }
				function storeKeyed(os, k, x) { for (let i = 0; i < os.length; i++) os[i][k] = x }
				function stepKeyed(os, k) { for (let i = 0; i < os.length; i++) os[i][k]++ }
				var many = [], shapes = []
				for (let i = 0; i < 100; i++) shapes.push({['k' + i]: 1, limit: 1})
				for (let i = 0; i < 100; i++) { storeMany(shapes, 1); stepMany(shapes) }
				for (let i = 0; i < 100; i++) many.push({limit: 1})
				for (let i = 0; i < 100; i++) { stepAll(many); addAll(many, 1); storeAll(many, 1); storeKeyed(many, 'limit', 1); stepKeyed(many, 'limit') }
			`)
			both.agree(t, "read(2000)", "read(2000)")
			e := jitRegEntryForTest(both.jit, "read")
			if e == nil || e.code == nil || e.invalid || len(e.code.Bindings()) == 0 {
				t.Fatal("read has no code that takes limit's value")
			}
			both.agree(t, tc.update, "read(3)", "read(2000)", tc.update, "read(3)", "read(2000)")
		})
	}
}

// TestJITStoreOfGivenUpSiteToConstantGlobal: a site that stores to a property
// gives up after sixteen fills, and from then on the handlers and baseline
// code write a property found in the object's own table in place. A global's
// binding that compiled code took as constant they leave to Go (propTaken),
// which ends the constancy; one that varies, or that no code has read, they
// write, and what reads it later takes the value it then has.
func TestJITStoreOfGivenUpSiteToConstantGlobal(t *testing.T) {
	t.Parallel()
	for _, tier := range []struct {
		name string
		set  func(*jitTestConfig)
	}{
		{"handlers", func(jc *jitTestConfig) { jc.noBaseline = true }},
		{"baseline", func(jc *jitTestConfig) { jc.baselineFirst = true }},
	} {
		for _, tc := range []struct{ name, warm string }{
			{"equal stores", "for (let i = 0; i < 60; i++) set(globalThis, 5)"},
			{"many layouts", "for (let i = 0; i < 480; i++) set(others[i % 48], 5)"},
		} {
			for _, first := range []string{"read", "set"} {
				t.Run(tier.name+"/"+tc.name+"/"+first+" first", func(t *testing.T) {
					t.Parallel()
					jitTestSwitch(t, tier.set)
					r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
					run := func(src, want string) {
						t.Helper()
						v, err := r.Run(compileForTest(t, src))
						if err != nil {
							t.Fatal(err)
						}
						if got := r.strGo(v.String()); got != want {
							t.Errorf("%s: %s; want %s", src, got, want)
						}
					}
					taken := func(want bool) {
						t.Helper()
						i := r.objFindOwn(r.global, r.atoms.intern("limit"))
						if got := r.objShape(r.global).keys[i].flags&propTaken != 0; got != want {
							t.Errorf("limit's binding says that code took it: %v, want %v", got, want)
						}
					}
					threshold := r.jitCallThreshold
					read := func(each string) {
						t.Helper()
						r.jitCallThreshold = threshold
						run("read(2000).join()", each)
						run("read(2000).join()", each)
						e := jitRegEntryForTest(r, "read")
						if e == nil || e.code == nil || e.invalid || len(e.code.Bindings()) == 0 {
							t.Fatal("read has no code that takes limit's value")
						}
						taken(true)
						r.jitCallThreshold = 0xffff // the store stays in its tier
					}
					run("var limit = 5; ''", "") // alone: no code is compiled of its assignment
					run(`
						function read(n) { let s = 0; for (let i = 0; i < n; i++) s += limit; return [limit, s] }
						function set(o, v) { o.limit = v }
						var others = []
						for (let i = 0; i < 48; i++) others.push({['k' + i]: 1, limit: 5})
						''`, "")
					r.jitCallThreshold = 0xffff
					if first == "read" {
						read("5,10000")
						run(tc.warm+"; ''", "")
					} else {
						run(tc.warm+"; ''", "")
						taken(false)
						run("set(globalThis, 4); limit + ''", "4")
						taken(false)
						read("4,8000")
					}
					run("set(globalThis, 6); [limit, read(3), read(2000)].join()", "6,6,18,6,12000")
					taken(false)
					run("set(globalThis, 7); [limit, read(3), read(2000)].join()", "7,7,21,7,14000")
				})
			}
		}
	}
}

// A definition of a global object's property by a class's field that leaves
// the binding as it was, with no value yet, makes its site no entry: one
// made would store the values after it with nothing told.
func TestJITDefineOfConstantGlobal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, field string }{
		{"named", "limit = val"},
		{"computed", "[key] = val"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			run := func(src, want string) {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != want {
					t.Errorf("%s: %s; want %s", src, got, want)
				}
			}
			run(`
				globalThis.limit = undefined
				var key = 'limit', val
				class Given { constructor(o) { return o } }
				class Field extends Given { `+tc.field+` }
				function define(v) { val = v; new Field(globalThis) }
				function read(n) { let s = 0; for (let i = 0; i < n; i++) s += limit; return s }
				define(undefined); define(undefined); define(undefined); define(5)
				''`, "")
			run("read(2000) + read(2000) + ''", "20000")
			if e := jitRegEntryForTest(r, "read"); e == nil || e.code == nil || e.invalid || len(e.code.Bindings()) == 0 {
				t.Fatal("read has no code that takes limit's value")
			}
			run("define(6); [limit, read(3), read(2000)].join()", "6,18,12000")
		})
	}
}

// TestJITTakenBindingChanged: what is done to a global object's property, or
// to its layout, once compiled code took the binding as constant leaves the
// mark of that (propTaken) on it exactly while it is constant, writable and
// has a cell, and never on a property that is not writable, where the bit is a
// module's export's. A store of a given-up site is told of after each.
func TestJITTakenBindingChanged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, change string
		taken        bool   // the binding after it
		want         string // its descriptor then, and limit and read's sum of three after the store of 6
	}{
		{"freeze", "Object.freeze(globalThis)", false, "5 false true false|5,15"},
		{"seal", "Object.seal(globalThis)", false, "5 true true false|6,18"},
		{"read-only", "Object.defineProperty(globalThis, 'limit', {writable: false})", false, "5 false true true|5,15"},
		{"read-only, another value", "Object.defineProperty(globalThis, 'limit', {value: 7, writable: false})", false, "7 false true true|7,21"},
		{"read-only and back", "Object.defineProperty(globalThis, 'limit', {writable: false}); Object.defineProperty(globalThis, 'limit', {writable: true})", false, "5 true true true|6,18"},
		{"not enumerable", "Object.defineProperty(globalThis, 'limit', {enumerable: false})", false, "5 true false true|6,18"},
		{"same again", "Object.defineProperty(globalThis, 'limit', {value: 5, writable: true, enumerable: true, configurable: true})", false, "5 true true true|6,18"},
		{"accessor", "Object.defineProperty(globalThis, 'limit', {get() { return 8 }, set(v) {}})", false, "undefined undefined true true|8,24"},
		{"deleted and added", "delete globalThis.limit; globalThis.limit = 9", false, "9 true true true|6,18"},
		{"another prototype", "Object.setPrototypeOf(globalThis, {__proto__: Object.prototype})", true, "5 true true true|6,18"},
		{"properties added", "for (let i = 0; i < 100; i++) globalThis['n' + i] = i", true, "5 true true true|6,18"},
		{"properties deleted", "for (let i = 0; i < 100; i++) globalThis['n' + i] = i; for (let i = 0; i < 100; i++) delete globalThis['n' + i]", true, "5 true true true|6,18"},
		{"no more properties", "Object.preventExtensions(globalThis)", true, "5 true true true|6,18"},
		{"a prototype", "({__proto__: globalThis}).limit", true, "5 true true true|6,18"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
			run := func(src string) string {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return r.strGo(v.String())
			}
			taken := func(want bool) {
				t.Helper()
				got := false
				for _, k := range r.objShape(r.global).keys[:r.objValn(r.global)] {
					if k.flags&propTaken == 0 {
						continue
					}
					if k.flags&propWritable == 0 {
						t.Errorf("%s is not writable, and has the mark", r.atoms.name(k.key))
					}
					got = got || r.atoms.name(k.key) == "limit"
				}
				if got != want {
					t.Errorf("limit's binding has the mark: %v, want %v", got, want)
				}
			}
			run("globalThis.limit = 5; ''")
			run(`
				function read(n) { let s = 0; for (let i = 0; i < n; i++) s += limit; return s }
				function set(o, v) { o.limit = v }
				var others = []
				for (let i = 0; i < 48; i++) others.push({['k' + i]: 1, limit: 5})
				function described() {
					const d = Object.getOwnPropertyDescriptor(globalThis, 'limit')
					return [d.value, d.writable, d.enumerable, d.configurable].map(String).join(' ')
				}
				''`)
			run("read(2000), read(2000), ''")
			taken(true)
			r.jitCallThreshold = 0xffff // the store stays in its tier
			run("for (let i = 0; i < 480; i++) set(others[i % 48], 5); ''")
			run(tc.change + "; ''")
			taken(tc.taken)
			got := run("described()")
			got += "|" + run("set(globalThis, 6); [limit, read(3)].join()")
			if got != tc.want {
				t.Errorf("%s, want %s", got, tc.want)
			}
			taken(false)
		})
	}
}
