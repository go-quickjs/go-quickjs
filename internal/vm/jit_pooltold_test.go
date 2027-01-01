//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// poolCollections are the collections that may come between a pool's filling and
// the taking of what is in it.
var poolCollections = []struct {
	name    string
	collect func(r *Runtime)
}{
	{"a minor one", func(r *Runtime) { r.heap.CollectMinor() }},
	{"a major one", func(r *Runtime) { r.heap.CollectMajor() }},
	{"both", func(r *Runtime) { r.heap.CollectMinor(); r.heap.CollectMajor() }},
}

// poolMakers each make an object that native code takes from a pool for a new one
// and gives its first property, or its elements, with no barrier.
var poolMakers = []struct{ name, src string }{
	{"a literal's", `function make(x) { let o; for (let i = 0; i < 2; i++) { o = {}; o.a = x; o.b = [x] } return o }`},
	{"a literal of fields'", `function make(x) { let o; for (let i = 0; i < 2; i++) o = {a: x, b: [x]}; return o }`},
	{"a construction's", `function C(x) { this.a = x; this.b = [x] } function make(x) { return new C(x) }`},
	{"a class's", `class C { a; b; constructor(x) { this.a = x; this.b = [x] } } function make(x) { return new C(x) }`},
}

// TestJITPoolsOfACompileUnderWay: what waits in a pool that only a compile in the
// background still has is as new, once its code is installed and takes it, as what
// waits in any other: a collection meanwhile leaves none of it there.
func TestJITPoolsOfACompileUnderWay(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, m := range []struct{ name, src string }{poolMakers[0], poolMakers[1],
		{"a regular expression's", `function make(x) { let o; for (let i = 0; i < 2; i++) { o = {a: x, b: [x]}; o.re = /x/ } return o }`}} {
		for _, c := range poolCollections {
			t.Run(m.name+", "+c.name, func(t *testing.T) {
				t.Parallel()
				r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{
					heapChecks: &heap.Checks{Remembered: 1}, jit: jitTestConfig{noBaseline: true}}})
				r.SetJITWarmUp(1, 1)
				r.jitStress = jitStressConfig{background: true, checks: 1 << 15}
				stressRun(t, r, m.src+`; var kept = []`)
				cl := jitGlobalClosureForTest(r, "make")
				key, s := r.jitRegKeyOf(cl), r.jitState()
				for i := 0; i < 1000 && s.regPendingJobs[key] == nil; i++ {
					stressRun(t, r, `make(1)`)
				}
				j := s.regPendingJobs[key]
				if j == nil {
					t.Fatal("no compile was handed over")
				}
				// The sites' learning comes to other pools, as where a site's objects
				// start from another layout now.
				var pools []*abi.ObjectPool
				for i := range j.e.life.literals {
					pools = append(pools, j.e.life.literals[i].pool)
				}
				j.e.life.literals = nil
				for _, pool := range pools {
					if pool.Count == 0 {
						r.jitRefillPool(pool)
					}
				}
				c.collect(r)
				for _, pool := range pools {
					if keeps := poolKeeps(pool); keeps != (pool.Count != 0) {
						t.Errorf("%d objects wait in a pool that keeps them: %v", pool.Count, keeps)
					}
					for _, o := range pool.Refs[:pool.Count] {
						if err := r.heap.CheckRef(heap.Ref(o)); err != nil || r.objClass(Object(o)) != ClassRegExp {
							t.Fatalf("a regular expression in its pool is none now: %v", err)
						}
					}
				}
				r.jitStress.checks = 1
				taken := false
				for i := range 100 {
					stressRun(t, r, fmt.Sprintf(`kept.push(make(%d))`, i))
					// Filled again since the last collection: one may have come just now.
					taken = taken || slices.ContainsFunc(pools, func(p *abi.ObjectPool) bool { return !poolKeeps(p) && p.Filled+uint16(p.Count) != 0 })
				}
				if s.regPendingJobs[key] == j {
					t.Fatal("the compile is not installed")
				}
				if !taken {
					t.Errorf("the code takes nothing from the pools: %s", j.e.refusal)
				}
				c.collect(r)
				r.heap.VerifyHeap()
				if v := stressRun(t, r, `String(kept.every((o, i) => o.a === i && o.b[0] === i))`); v != "true" {
					t.Error("an object is not as it was made")
				}
			})
		}
	}
}

// TestJITPoolsAreEmptied: no collection leaves anything in a pool that native code
// takes for new, whoever has the pool and however the collection comes: the code
// that runs, the learning alone, or code that is parked. The heap's own check looks
// at every pool after each (jitYoung's checkPools).
func TestJITPoolsAreEmptied(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, steps := range []heap.StepMode{{}, {On: true, Small: true, Every: 1, Objects: 50, Hold: 3}} {
		for _, m := range poolMakers {
			t.Run(fmt.Sprintf("%s, steps %v", m.name, steps.On), func(t *testing.T) {
				t.Parallel()
				r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{
					heapChecks: &heap.Checks{Remembered: 1}, heapSteps: &steps, jit: jitTestConfig{noBaseline: true}}})
				installHeapGC(t, r)
				stressRun(t, r, m.src+`; var kept = [], made = 0
					function round(n) { for (let i = 0; i < n; i++) kept[made++ % 64] = make(i) }`)
				for i := range 60 {
					stressRun(t, r, `round(37); minorGC(); round(3); if (made % 3 === 0) majorGC(); round(5)`)
					poolCollections[i%len(poolCollections)].collect(r)
				}
				if v := stressRun(t, r, `String(kept.every((o) => o.a === o.b[0]))`); v != "true" {
					t.Error("an object is not as it was made")
				}
			})
		}
	}
}

// TestJITPoolsOfWhatIsNotReached: a major collection that does not come to a
// function leaves nothing in the pools its learning keeps either, were all that
// waits there kept by something else, as a word of the stack may keep an object.
func TestJITPoolsOfWhatIsNotReached(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{
		heapChecks: &heap.Checks{Remembered: 1}, jit: jitTestConfig{noBaseline: true}}})
	p := compileForTest(t, poolMakers[0].src+`; var kept = []; for (let i = 0; i < 500; i++) kept[i % 8] = make(i)
		String(kept.every((o, i) => o.a === o.b[0] && o.a % 8 === i))`)
	run := func() {
		t.Helper()
		if v, err := r.Run(p); err != nil || r.strGo(v.String()) != "true" {
			t.Fatalf("%v, %v: an object is not as it was made", v, err)
		}
	}
	run()
	l := r.jit.regLearned[r.jitRegKeyOf(jitGlobalClosureForTest(r, "make"))]
	if l == nil || len(l.literals) == 0 {
		t.Fatal("the function learned no literal")
	}
	stressRun(t, r, `make = kept = undefined`)
	waited := 0
	for i := range l.literals {
		pool := l.literals[i].pool
		if pool.Count == 0 {
			r.jitRefillPool(pool)
		}
		for _, o := range pool.Refs[:pool.Count] {
			keepValue(t, r, Obj(Object(o)))
			waited++
		}
	}
	r.heap.CollectMajor()
	for i := range l.literals {
		if n := l.literals[i].pool.Count; waited == 0 || n != 0 {
			t.Errorf("%d of %d objects are left in a pool", n, waited)
		}
	}
	run()
}

// TestJITFillsDoNotCollect: no collection comes while Go fills a pool, though one be
// due all the time, so that what it puts there is as new when native code takes it.
func TestJITFillsDoNotCollect(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{
		heapChecks: &heap.Checks{Remembered: 1}, jit: jitTestConfig{noBaseline: true}}})
	for _, m := range poolMakers {
		stressRun(t, r, `(function () { `+m.src+`; for (let i = 0; i < 500; i++) make(i) })()`)
	}
	stressRun(t, r, `(function () {
		function* g(n) { for (let i = 0; i < n; i++) yield i }
		function f(n, ...rest) { let s = 0; for (const x of g(4)) s += x; return () => s + n + rest.length }
		for (let i = 0; i < 500; i++) { f(i, i)(); /x/.exec("x" + i); [i, [i]]; Object.create(null); ({...{a: i}, b: i}); new Array(3) }
	})()`)
	filled := 0
	for w := range r.jit.young.all {
		pool := w.Value()
		if pool == nil || pool.Source == nil {
			continue
		}
		pool.Count = 0
		r.heap.RequestMajorGC()
		before := r.heap.MemoryStats()
		if !r.jitRefillPool(pool) {
			continue
		}
		filled++
		if after := r.heap.MemoryStats(); after.MinorGCs != before.MinorGCs || after.MajorGCs != before.MajorGCs {
			t.Error("a collection came while a pool was filled")
		}
		if poolKeeps(pool) || pool.Cells != 0 {
			continue
		}
		for _, o := range pool.Refs[:pool.Count] {
			if !r.heap.Header(heap.Ref(o)).IsLogged() {
				t.Fatal("an object just made is old")
			}
		}
	}
	if filled < 8 {
		t.Errorf("%d pools were filled", filled)
	}
	r.heap.CollectMajor()
}

// TestJITPooledRegExpsAreTold: a regular expression literal's pool keeps its objects
// through a collection, as calls give them back. What native code gives one tells the
// barrier, as it does of any object that may be old.
func TestJITPooledRegExpsAreTold(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for name, src := range map[string]string{
		"a literal": `function make(x) { let re; for (let i = 0; i < 2; i++) { re = /x/; re.a = [x]; re.b = x } return re }`,
		"a call's receiver": `RegExp.prototype.exec = function (x) { this.a = [x]; this.b = x; return this }
			function make(x) { let re; for (let i = 0; i < 2; i++) re = /x/.exec(x); return re }`,
		"a call's argument": `String.prototype.replace = function (re, x) { re.a = [x]; re.b = x; return re }
			function make(x) { let re; for (let i = 0; i < 2; i++) re = "s".replace(/x/, x); return re }`,
	} {
		for _, c := range poolCollections {
			t.Run(name+", "+c.name, func(t *testing.T) {
				t.Parallel()
				r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{
					heapChecks: &heap.Checks{Remembered: 1}, jit: jitTestConfig{noBaseline: true}}})
				stressRun(t, r, src+`; var kept = [], made = 0
					function round(n) { for (let i = 0; i < n; i++) { kept[made % 64] = make(made); made++ } }`)
				// RegExps with room for more than their lastIndex, which native code
				// adds a property to by itself: the pool's are made with none, and
				// Go adds the first.
				roomy := func(like Object) Object {
					o := r.newShapedLiteral(r.regexpInitShape, ClassRegExp, 8)
					r.objAppendVal(o, Int(0))
					rd := &regexpData{realm: r.Realm}
					r.objData(like).(*regexpData).re.CloneInto(&rd.inlineRe)
					rd.re = &rd.inlineRe
					r.objSetData(o, rd)
					return o
				}
				old := 0
				for range 60 {
					stressRun(t, r, `round(37)`)
					for w := range r.jit.young.all {
						if pool := w.Value(); pool != nil && poolKeeps(pool) {
							for i, o := range pool.Refs[:pool.Count] {
								pool.Refs[i] = uint32(roomy(Object(o)))
								old++
							}
							r.jit.young.pool(pool)
						}
					}
					c.collect(r)
				}
				if old == 0 {
					t.Error("no regular expression waited in a pool through a collection")
				}
				if v := stressRun(t, r, `String(kept.every((o, i) => o.a[0] === o.b && o.b % 64 === i))`); v != "true" {
					t.Error("an object is not as it was made")
				}
			})
		}
	}
}

// TestJITToldAcrossCollections: an object is taken for told of no longer than until a
// collection may have come: what a literal's fields, a class's, and what comes after
// them are given values by stands between the taking and the stores, and, after each
// of these in turn, a call that collects.
func TestJITToldAcrossCollections(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	vals := []string{"i | 0", "s.length", "-x", "x < i", "arr[i & 3]", "from.p", "up", "glob", "x + i", "!x", "x == null", "x === s",
		"(i * 7) ^ 3", "i >>> 1", "typeof x", "s", "s + i", "x % 3", "'k' + i", "[i]", "{q: i}", "s.charCodeAt(i & 1)", "Math.abs(x)",
		"arr.length", "i / 3", "() => i", "from.q", "String(i)", "from.get"}
	for name, form := range map[string][2]string{
		"a literal of fields'": {`const o = {`, `f%d: %s, `},
		"a literal's":          {`const o = {}; `, `o.f%d = %s; `},
		"a construction's":     {`this.f0 = 0; `, `this.f%d = %s; `},
	} {
		for at := range len(vals) + 1 {
			t.Run(fmt.Sprintf("%s, after %d", name, at), func(t *testing.T) {
				t.Parallel()
				r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{
					heapChecks: &heap.Checks{Remembered: 1}, jit: jitTestConfig{noBaseline: true}}})
				collections := 0
				r.objSetOwnRaw(r.global, r.atoms.intern("collect"), Obj(r.newNativeFunc("collect", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
					collections++
					poolCollections[collections%len(poolCollections)].collect(r)
					return Int(0), nil
				})), propDefault)
				var made strings.Builder
				made.WriteString(form[0])
				for i := range len(vals) + 1 {
					if i == at {
						fmt.Fprintf(&made, form[1], 100, "collect()")
					}
					if i < len(vals) {
						fmt.Fprintf(&made, form[1], i+1, vals[i])
					}
				}
				body := made.String()
				if name == "a construction's" {
					body = `return new C(i, s, x, arr, from) } function C(i, s, x, arr, from) { ` + body
				} else {
					body = strings.TrimSuffix(body, ", ")
					if form[0] != `const o = {}; ` {
						body += `}; `
					}
					body += `return o`
				}
				stressRun(t, r, `var glob = {g: 1}, kept = [], made = 0, up = {u: 1}
					function make(i, s, x, arr, from) { `+body+` }
					function round(n) { const arr = [1, "2", {}, 4.5], from = {p: 1, q: [2], get get() { return [this.p] }}
						for (let i = 0; i < n; i++) kept[made++ % 16] = make(i, "ab", i + 0.5, arr, from) }
					round(150)`)
				if collections != 150 {
					t.Errorf("%d collections", collections)
				}
				if v := stressRun(t, r, `String(kept.every((o) => o.f1 + 0.5 === o.f3 * -1 && o.f7 === up && o.f8 === glob && o.f20[0] === o.f1 && o.f21.q === o.f1))`); v != "true" {
					t.Error("an object is not as it was made")
				}
			})
		}
	}
}
