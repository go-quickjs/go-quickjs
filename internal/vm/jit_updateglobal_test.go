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

// OPEN: a store that is not told of, and leaves a compiled reader the old
// value. The answers held here are WRONG: read(3) is 15 where limit is 6, and
// must be 18. A site that stores to a property gives up after sixteen fills --
// of sixteen layouts, or of stores of the value a constant global has, for
// which there is no entry -- and from then on the handlers and baseline code
// write a property found in the object's own table in place. They ask whether
// the layout is a RegExp prototype's (shape's pristine), and not whether the
// object is a global one, whose binding is constant until Go is told
// (globalCells). The mend takes stale out.
func TestJITStoreOfGivenUpSiteToConstantGlobal(t *testing.T) {
	t.Parallel()
	const right, stale = "6,18,12000", "6,15,10000"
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
			t.Run(tier.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				jitTestSwitch(t, tier.set)
				r := jitRuntimeForTest(t, Config{JIT: true}.withNative(true))
				run := func(src string) string {
					v, err := r.Run(compileForTest(t, src))
					if err != nil {
						t.Fatal(err)
					}
					return r.strGo(v.String())
				}
				run(`
					var limit = 5
					function read(n) { let s = 0; for (let i = 0; i < n; i++) s += limit; return s }
					function set(o, v) { o.limit = v }
					var others = []
					for (let i = 0; i < 48; i++) others.push({['k' + i]: 1, limit: 5})
					''`)
				run("read(2000), ''")
				run("read(2000), ''")
				e := jitRegEntryForTest(r, "read")
				if e == nil || e.code == nil || e.invalid || len(e.code.Bindings()) == 0 {
					t.Fatal("read has no code that takes limit's value")
				}
				r.jitCallThreshold = 0xffff // the store stays in its tier
				run(tc.warm + "; ''")
				switch got := run("set(globalThis, 6); [limit, read(3), read(2000)].join()"); got {
				case stale:
				case right:
					t.Error("the store is told of now: this row is no longer open")
				default:
					t.Errorf("%s; want %s, and %s until it is mended", got, right, stale)
				}
			})
		}
	}
}
