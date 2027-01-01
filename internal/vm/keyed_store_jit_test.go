//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestJITKeyedStoreSemantics runs keyedStoreCases with the JIT, each
// function compiled at its first call, the collector idle and as while it
// marks: the code compiled for a keyed store's site, a branch for each key
// to its shapes' stores (ssa's keyedStores), answers as the interpreter
// and Node do, and deoptimizes where its site meets what it was not
// compiled for. While it marks, every store of a pointer of Go's and every
// call of Go fills the registers native code may keep with junk first
// (jit.StoreRefClobber, jit.CallGoClobber): a value or an object the code
// kept across either without saving it gives another answer.
func TestJITKeyedStoreSemantics(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
				jitClobberCallsForTest(t)
			}
			for _, c := range keyedStoreCases {
				r := jitRuntimeForTest(t, Config{JIT: true})
				v, err := r.Run(compileForTest(t, c.src))
				if err != nil {
					t.Fatalf("%s: %v", c.name, err)
				}
				if got := r.strGo(v.String()); got != c.want {
					t.Errorf("%s: got\n%s\nwant\n%s", c.name, got, c.want)
				}
			}
		})
	}
}

// keyedStoreLoopsSrc stores four keys by a literal's computed key, an
// assignment and a class's computed field, into objects of a few shapes.
const keyedStoreLoopsSrc = `
	var keys = ['ka', 'kb', 'kc', 'kd']
	class F { [keys[0]] = 1; [keys[1]] = 2 }
	function lit(n) {
		var o, s = 0
		for (var j = 0; j < n; j++) { o = { [keys[j & 3]]: j, v: 1 }; s += j & 3 }
		return Object.keys(o).join() + s
	}
	function set(n) {
		var o, p = { x: 1 }
		for (var j = 0; j < n; j++) {
			o = (j & 1) ? {} : { y: 2 }
			o[keys[j & 3]] = j
			p[keys[j & 3]] = j
		}
		return Object.keys(o).join() + Object.keys(p).join() + p.kd
	}
	function fields(n) {
		var f
		for (var j = 0; j < n; j++) f = new F()
		return Object.keys(f).join()
	}
	function main(n) { return lit(n) + '|' + set(n) + '|' + fields(n) }`

// TestJITKeyedStoreNative checks that a keyed store whose site knows its
// keys and shapes stays native once compiled: no host exit and no call of
// Go at set_index or define_index, the answers the interpreter's.
func TestJITKeyedStoreNative(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			recordJITCompilesForTest(t)
			rts := regNativeRuntimes(t, keyedStoreLoopsSrc)
			r := rts[0]
			r.SetJITWarmUp(1, 1)
			const want = "kd,v600|kdx,ka,kb,kc,kd399|ka,kb"
			run := func() {
				t.Helper()
				var got [2]string
				for i, r := range rts {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("main"))
					v, err := r.Call(fn, Undefined, []Value{Float(400)})
					got[i] = regNativeShow(r, v, err)
				}
				if got[0] != got[1] || got[0] != want {
					t.Fatalf("main: with the JIT %q, without %q, want %q", got[0], got[1], want)
				}
			}
			for range 4 {
				run()
			}
			r.jitStress = jitStressConfig{}
			r.jitState().reporting = true
			for range 4 {
				run()
			}
			before := r.RegNativeStats()
			run()
			after := r.RegNativeStats()
			for _, op := range []string{"set_index", "define_index"} {
				if n := after.HostOps[op] - before.HostOps[op]; n != 0 {
					countErrorf(t, "%d host exits at %s once warm", n, op)
				}
				for _, name := range []string{op, "whole " + op} {
					if n := after.GoCallOps[name] - before.GoCallOps[name]; n != 0 {
						countErrorf(t, "%d calls of Go at %s once warm", n, name)
					}
				}
			}
			if fns, _, _ := regCompileARM64(t, r); fns == 0 {
				countErrorf(t, "nothing compiled for arm64")
			}
			// Each loop's stores compiled by their keys.
			keys := keyedStoreKeyTests(t, r)
			for _, name := range []string{"lit", "set"} {
				if keys[name] < 4 {
					countErrorf(t, "%s's code tests %d keys, want each store's four", name, keys[name])
				}
			}
		})
	}
}

// keyedStoreKeyTests is, for each function r compiled since
// recordJITCompilesForTest, by its name, how many tests of a keyed
// store's key its code makes (ssa.OpKeyIs), built again as it was.
func keyedStoreKeyTests(t *testing.T, r *Runtime) map[string]int {
	t.Helper()
	jitCompileLog.Lock()
	seen := jitCompileLog.seen[r]
	jitCompileLog.Unlock()
	n := map[string]int{}
	for _, cl := range seen {
		e := r.jit.regCache[r.jitKeyOf(cl.fn)]
		if e == nil || e.p == nil || e.code == nil {
			continue
		}
		f, err := ssa.BuildWith(e.p, r.jitRegFeedbackFor(cl, e.p))
		if err != nil {
			continue
		}
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if v.Op == ssa.OpKeyIs {
					n[cl.fn.Name]++
				}
			}
		}
	}
	return n
}

// A keyed store whose guard failed once stores what it does not know by calls
// of Go that native code goes on after (ssa's keyedStoreGo): two keys stored
// in objects of four shapes, one after another, over by an assignment and
// anew by a literal's second computed key. It had left native code at every
// store of the shapes met later, for good.
func TestJITKeyedStoreLaterShapes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
	var keys = ['ka', 'kb'], names = ['x', 'y', 'z', 'w']
	var makers = [() => ({ x: 1, ka: 0, kb: 0 }), () => ({ y: 1, ka: 0, kb: 0 }), () => ({ z: 1, ka: 0, kb: 0 }), () => ({ w: 1, ka: 0, kb: 0 })]
	function set(o, n) { for (var j = 0; j < n; j++) o[keys[j & 1]] = j; return o }
	function lit(m, n) { var o; for (var j = 0; j < n; j++) o = { [m]: 1, [keys[j & 1]]: j }; return o }
	function phase(p) {
		var out = ''
		for (var i = 0; i < 60; i++) out = JSON.stringify([set(makers[p](), 40), lit(names[p], 20)])
		return out
	}`
	r := jitRuntimeForTest(t, Config{JIT: true})
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	run(src + "; ''")
	for p, m := range []string{"x", "y", "z", "w"} {
		want := fmt.Sprintf(`[{"%s":1,"ka":38,"kb":39},{"%[1]s":1,"kb":19}]`, m)
		for range 2 {
			if got := run(fmt.Sprintf("phase(%d)", p)); got != want {
				t.Fatalf("phase %d: %s, want %s", p, got, want)
			}
		}
		for _, name := range []string{"set", "lit"} {
			e := jitNativeForTest(t, r, name)
			before := e.ssaStats.hosts
			if got := run(fmt.Sprintf("phase(%d)", p)); got != want {
				t.Fatalf("phase %d: %s, want %s", p, got, want)
			}
			if n := jitNativeForTest(t, r, name).ssaStats.hosts - before; n != 0 {
				t.Errorf("phase %d: %s left native code %d times for Go", p, name, n)
			}
		}
	}
}

// A keyed store that meets one dictionary among objects of shared layouts, its
// site's cache given up by the time its code is made again, is made by Go from
// native code from then on. The deoptimization had taught only that the site is
// generic: the code made after it took the object for an Array and left at each
// store, until an exit had taught it and the function was compiled once more.
func TestJITKeyedStoreMeetsOneDictionary(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
	var o, s
	function put(o, v) { // work enough to be worth native code, and no loop to enter it at
		var s = v
		s ^= v & 1; s += v; s ^= v & 2; s += v; s ^= v & 3; s += v; s ^= v & 4; s += v; s ^= v & 5; s += v;
		s ^= v & 6; s += v; s ^= v & 7; s += v; s ^= v & 8; s += v; s ^= v & 9; s += v; s ^= v & 10; s += v;
		s ^= v & 11; s += v; s ^= v & 12; s += v; s ^= v & 13; s += v; s ^= v & 14; s += v; s ^= v & 15; s += v;
		s ^= v & 16; s += v; s ^= v & 17; s += v; s ^= v & 18; s += v; s ^= v & 19; s += v; s ^= v & 20; s += v;
		s ^= v & 21; s += v; s ^= v & 22; s += v; s ^= v & 23; s += v; s ^= v & 24; s += v; s ^= v & 25; s += v;
		s ^= v & 26; s += v; s ^= v & 27; s += v; s ^= v & 28; s += v; s ^= v & 29; s += v; s ^= v & 30; s += v;
		s ^= v & 31; s += v; s ^= v & 32; s += v; s ^= v & 33; s += v; s ^= v & 34; s += v; s ^= v & 35; s += v;
		s ^= v & 36; s += v; s ^= v & 37; s += v; s ^= v & 38; s += v; s ^= v & 39; s += v; s ^= v & 40; s += v;
		o['(verb)'] = s
		return s
	}
	function dictionary(i) { var o = {}; for (var j = 0; j < 40; j++) o['w' + i + '_' + j] = j; return o }
	function shared(i) { return { a: i } }`
	r := jitRuntimeForTest(t, Config{JIT: true})
	compiled := 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.noBaseline = true
		jc.ssaOptimized = func(fn *bytecode.Function, _ *ssa.Func) {
			if fn.Name == "put" {
				compiled++
			}
		}
	})
	jitDefaultsForTest(r)
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	run(src)
	// By scripts that run once, so that no caller's code has put inlined.
	put := func(object string, n int) {
		t.Helper()
		for i := range n {
			if got := run(fmt.Sprintf("o = %s(%d); s = put(o, %[2]d); '' + (o['(verb)'] === s)", object, i)); got != "true" {
				t.Fatalf("put(%s(%d)) stored another value", object, i)
			}
		}
	}
	put("shared", 2000)
	e := jitNativeForTest(t, r, "put")
	if e.ssaStats.hosts != 0 || e.ssaStats.guards != 0 {
		t.Fatalf("put left its first code: %+v", e.ssaStats)
	}
	entered := jitEnteredForTest(e)
	// The site's cache one fill from its end, as other objects that the
	// interpreter met there would have left it.
	f, _ := r.GetProp(Obj(r.Global()), r.Intern("put"))
	cl := r.objFn(f.Object()).closure
	for i := range cl.ic {
		cl.ic[i].fills = maxCacheFills - 1
	}
	put("dictionary", 1)
	put("shared", 2000)
	e = jitNativeForTest(t, r, "put")
	if e.ssaStats.guards != 1 {
		t.Fatalf("the dictionary failed %d guards, want 1", e.ssaStats.guards)
	}
	if n := jitEnteredForTest(e) - entered; n < 1000 {
		t.Errorf("put ran natively in %d of the 2000 calls after", n)
	}
	if e.ssaStats.hosts != 0 || compiled != 2 {
		t.Errorf("put left native code %d times at a store that Go is to make from it, and was compiled %d times, want 2", e.ssaStats.hosts, compiled)
	}
}

// An update of an element, a[i] += 1, that meets one object among Arrays, or
// among typed arrays, goes on storing to those in native code: its
// deoptimization, the read's, teaches that the site is generic, and not that Go
// is to make the store, as it does of a store by a name (jitRegElemSeen). Go
// made it from native code at each, which for a typed array's had doubled the
// update's instructions.
func TestJITElementUpdateMeetsOneObject(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct{ name, array, want string }{
		{"Array", "new Array(8).fill(0)", "300,300,300,300,300,300,300,300"},
		{"Int32Array", "new Int32Array(8)", "300,300,300,300,300,300,300,300"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
			run := func(src string) string {
				t.Helper()
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return r.strGo(v.String())
			}
			arrays := "(function () { const a = " + c.array + "; for (let j = 0; j < 300; j++) update(a, 8); return a.join() })()"
			run("function update(a, n) { for (let i = 0; i < n; i++) a[i] += 1 }; ''")
			if got := run(arrays); got != c.want {
				t.Fatalf("before the object: %s", got)
			}
			if got := run("(function () { const o = { 0: 1 }; update(o, 1); return '' + o[0] })()"); got != "2" {
				t.Fatalf("the object's element is %s, want 2", got)
			}
			if got := run(arrays); got != c.want {
				t.Fatalf("after the object: %s", got)
			}
			e := jitNativeForTest(t, r, "update")
			if r.jit.guards == 0 {
				t.Error("the object failed no guard")
			}
			if len(e.keyedWrites) != 0 {
				t.Errorf("one object has Go make the stores at pcs %v", e.keyedWrites)
			}
		})
	}
}

// Such a store costs no compile for each name or shape it meets: a parsed
// table's names, stored once each in an object of each table, had had the
// function that parses it compiled again for them.
func TestJITKeyedStoreOfTables(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
	var names = []
	for (var i = 0; i < 12; i++) names.push('n' + i)
	function table(k) {
		var o = { a: 1, m: { len: 4 } }, s = 0
		for (var j = 0; j < 3000; j++) {
			s += j & 7
			if (j % 200 === 0 && j < 2400) o.m[names[(j / 200 + k) % 12]] = j
		}
		return Object.keys(o.m).join('') + s
	}
	var r
	for (var i = 0; i < 40; i++) r = table(i % 3)
	r`
	r := jitRuntimeForTest(t, Config{JIT: true})
	n := 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, _ *ssa.Func) {
			if fn.Name == "table" {
				n++
			}
		}
	})
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "lenn0n1n2n3n4n5n6n7n8n9n10n1110500"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if n == 0 || n > 6 {
		t.Errorf("compiled %d times, want 1 to 6", n)
	}
	t.Logf("compiled %d times", n)
}

// What a keyed store whose guard failed once does with any receiver, its
// key one the site knows, a string or a symbol: the interpreter's answers
// and errors, in the order the setters and traps see them. Each receiver
// comes alone, then many times over.
func TestJITKeyedStoreLaterReceivers(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Serial: a subtest has the collector mark (jitMarkingForTest).
	const src = `
	var y = Symbol('y'), log, big = {}
	for (var i = 0; i < 60; i++) big['b' + i] = i
	class P { set ka(v) { log += 'P' + v } }
	var made = [
		() => ({ q: 1 }), () => ({ q: 1, ka: 0, [y]: 0 }), () => Object.assign({}, big), () => Object.assign({ ka: 1, [y]: 2 }, big),
		() => Object.freeze({ ka: 1, [y]: 2 }), () => Object.preventExtensions({ q: 1 }), () => Object.seal({ ka: 1 }),
		() => ({ get ka() { return 7 }, get [y]() { return 8 } }), () => ({ set ka(v) { log += 's' + v }, set [y](v) { log += 't' + v } }),
		() => Object.create({ set ka(v) { log += 'S' + v }, get [y]() { return 1 } }), () => Object.create(Object.freeze({ ka: 1, [y]: 1 })),
		() => new P, () => Object.create(null), () => [1, 2], () => function () {}, () => new Uint8Array(2), () => new Map,
		() => new Proxy({}, { set(t, k, v) { log += 'p' + String(k) + v; t[k] = v; return true } }), () => new Proxy({}, { set() { return false } }),
		() => Object.create(new Proxy({}, { set(t, k, v, r) { log += 'c' + String(k) + v; return true } })),
		() => 5, () => 'str', () => true, () => 5n, () => Symbol('z'), () => null, () => undefined,
	]
	function sloppy(o, k, n) { for (var j = 0; j < n; j++) o[k] = j; return n }
	function strict(o, k, n) { 'use strict'; for (var j = 0; j < n; j++) o[k] = j; return n }
	function field(o, k, n) { for (var j = 0; j < n; j++) o = { __proto__: o, q: 1, [k]: j }; return o }
	function show(o, k) {
		var d = o === Object(o) && !(o instanceof Map) ? Object.getOwnPropertyDescriptor(o, k) : undefined
		return d ? String(d.value) + d.writable + Reflect.ownKeys(o).length : typeof o
	}
	function one(f, o, k, n) {
		log = ''
		var v = o
		try { var x = f(o, k, n); if (f === field) v = x; log += '.' } catch (e) { log += e.constructor.name + ':' + e.message }
		return log.slice(0, 200) + log.length + '|' + show(v, k)
	}
	function warm(f) {
		for (var i = 0; i < 300; i++) for (var k of ['ka', y]) { f({ x: 1 }, k, 20); if (i > 150) f({ w: i, ka: 1 }, k, 20) }
	}
	for (var f of [sloppy, strict, field]) warm(f)
	function all(n) {
		var out = []
		for (var f of [sloppy, strict, field]) for (var m of made) for (var k of ['ka', y, 'kb']) out.push(one(f, m(), k, n))
		return out.join('\n')
	}
	`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			rts := regNativeRuntimes(t, src)
			for _, n := range []int{1, 2, 50, 1} {
				var got [2]string
				for i, r := range rts {
					v, err := r.Run(compileForTest(t, fmt.Sprintf("all(%d)", n)))
					if err != nil {
						t.Fatal(err)
					}
					got[i] = r.strGo(v.String())
				}
				g, w := strings.Split(got[0], "\n"), strings.Split(got[1], "\n")
				if len(g) != len(w) || len(w) != 3*3*27 {
					t.Fatalf("%d and %d answers, want %d", len(g), len(w), 3*3*27)
				}
				for i := range w {
					if g[i] != w[i] {
						t.Errorf("n %d, answer %d: %q, the interpreter's %q", n, i, g[i], w[i])
					}
				}
			}
			for _, name := range []string{"sloppy", "strict", "field"} {
				if e := jitRegOfForTest(rts[0], jitGlobalClosureForTest(rts[0], name)); e == nil || e.life.ssaStats.entries == 0 {
					t.Errorf("%s never ran natively", name)
				}
			}
		})
	}
}
