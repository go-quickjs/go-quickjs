//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
)

// instanceof of a constructor a captured binding holds -- a module's
// closures', as Box2D's a instanceof S -- is answered natively, as one of
// a global's is: the binding's value is what the operator checks it has.
// Every answer is the interpreter's: of the constructor's instances, its
// subclasses', others', primitives, null; after the binding is assigned
// another constructor, or the constructor given a Symbol.hasInstance of
// its own, or another prototype.
func TestJITInstanceOfCaptured(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `var m=(function(){let S=function(){this.v=1},T=function(){this.v=2};
		function U(){S.call(this)};U.prototype=Object.create(S.prototype);
		function test(xs,n){let c=0;for(let i=0;i<n;i++){const x=xs[i%xs.length];if(x instanceof S)c++;if(x instanceof T)c+=10}return c}
		const xs=[new S(),new T(),new U(),{v:3},5,"s",null,undefined,Object.create(T.prototype)];
		function swap(){const s=S;S=T;T=s}
		function own(){Object.defineProperty(S,Symbol.hasInstance,{value:x=>x===5,configurable:true})}
		function unown(){delete S[Symbol.hasInstance]}
		function reproto(){S.prototype={k:1}}
		return {test,xs,swap,own,unown,reproto}})();
		function run(n){return m.test(m.xs,n)}`
	cases := []string{`run(30)`, `run(45)`, `(m.swap(),run(30))`, `(m.swap(),run(30))`, `(m.own(),run(30))`, `(m.unown(),run(30))`,
		`run(27)`, `(m.reproto(),run(30))`, `run(18)`}
	want := newTestRuntime(t, Config{})
	defer func() { want.Close(); want.ReleaseClosed() }()
	r := jitRuntimeForTest(t, Config{JIT: true})
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range cases {
		wv, werr := want.Run(compileForTest(t, "String("+c+")"))
		gv, gerr := r.Run(compileForTest(t, "String("+c+")"))
		if werr != nil || gerr != nil {
			t.Fatalf("%s: %v, interpreter's %v", c, gerr, werr)
		}
		if got, w := r.strGo(gv.String()), want.strGo(wv.String()); got != w {
			t.Fatalf("%s: got %s, interpreter %s", c, got, w)
		}
	}
	// In a runtime of its own, nothing changed: the tests never leave
	// native code.
	r = jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if _, err := r.Run(compileForTest(t, `run(36)`)); err != nil {
			t.Fatal(err)
		}
	}
	test := r.objFn(r.objGetOwnVisible(r.objGetOwn(r.global, r.atoms.intern("m")).value().Object(), r.atoms.intern("test")).value().Object()).closure
	// The code that runs test's loop: its own, or run's where run's
	// register code inlines it.
	test = jitRunnerOfForTest(r, test, jitGlobalClosureForTest(r, "run"))
	e, code := jitStatsOfForTest(r, test)
	if e == nil {
		t.Fatalf("test was not compiled: %+v", e)
	}
	before := e.ssaStats
	if v, err := r.Run(compileForTest(t, `run(900)`)); err != nil || v.Number() != 2200 {
		t.Fatal(v, err)
	}
	st := e.ssaStats
	if _, now := jitStatsOfForTest(r, test); now != code || st.work-before.work < 900 {
		t.Fatalf("run(900) did not run natively: %+v, before %+v", st, before)
	}
	if left := st.hosts - before.hosts; left != 0 {
		t.Errorf("run(900) left native code %d times", left)
	}
}

// TestJITInstanceOfChainEnds: compiled code walks a chain of prototypes to its
// end, where a proxy, an object that keeps its prototype as its first property,
// one of no layout and one that has no prototype are told apart. Node's answers,
// and how often each asks a proxy's handler.
func TestJITInstanceOfChainEnds(t *testing.T) {
	t.Parallel()
	const src = `class A {} class B extends A {}
let traps = 0
const toA = { getPrototypeOf() { traps++; return A.prototype } }, toNull = { getPrototypeOf() { traps++; return null } }
const made = p => Object.create(p)
const many = []
for (let i = 0; i < 40; i++) many.push(made(i % 3 ? made(A.prototype) : { i }))
const revoked = Proxy.revocable({}, {})
revoked.revoke()
const objects = {
  a: new A, b: new B, none: made(null), onNone: made(made(null)), many: many[39], manyA: many[38], array: [],
  proxy: new Proxy(new B, {}), proxyToA: new Proxy({}, toA), proxyToNull: new Proxy([], toNull),
  onProxy: made(made(new Proxy({}, toA))), onProxyToNull: made(new Proxy(new A, toNull)), proxyOfProxy: new Proxy(new Proxy({}, toA), {}),
  onRevoked: made(revoked.proxy), prototype: A.prototype, last: Object.prototype, bare: Object.setPrototypeOf(new B, null),
}
function count(o, K, n) { let c = 0; for (let i = 0; i < n; i++) if (o instanceof K) c++; return c }
function told(n) {
  const out = []
  for (const k in objects) {
    let line = k
    for (const K of [A, Object, Array]) {
      traps = 0
      try { line += ' ' + count(objects[k], K, n) } catch (e) { line += ' ' + e.name }
      if (traps) line += ':' + traps
    }
    out.push(line)
  }
  return out.join('\n')
}
`
	const want = `a 1000 1000 0
b 1000 1000 0
none 0 0 0
onNone 0 0 0
many 0 1000 0
manyA 1000 1000 0
array 0 1000 1000
proxy 1000 1000 0
proxyToA 1000:1000 1000:1000 0:1000
proxyToNull 0:1000 0:1000 0:1000
onProxy 1000:1000 1000:1000 0:1000
onProxyToNull 0:1000 0:1000 0:1000
proxyOfProxy 1000:1000 1000:1000 0:1000
onRevoked TypeError TypeError TypeError
prototype 0 1000 0
last 0 0 0
bare 0 0 0`
	for _, jit := range []bool{false, true} {
		r := newTestRuntime(t, Config{})
		if jit {
			r = jitRuntimeForTest(t, Config{JIT: true})
		}
		for _, s := range []string{src, "for (let i = 0; i < 300; i++) { count(objects.a, A, 20); count(objects.b, A, 20); count([], Array, 20) }"} {
			if _, err := r.Run(compileForTest(t, s)); err != nil {
				t.Fatal(err)
			}
		}
		if jit {
			count := jitGlobalClosureForTest(r, "count")
			if e, _ := jitStatsOfForTest(r, count); e == nil {
				t.Fatal("count was not compiled")
			}
		}
		for range 2 {
			v, err := r.Run(compileForTest(t, "told(1000)"))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Errorf("JIT %v: got\n%s\nNode\n%s", jit, got, want)
			}
		}
	}
}
