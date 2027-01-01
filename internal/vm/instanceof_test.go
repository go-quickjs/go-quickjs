package vm

import (
	"testing"
	"unsafe"
)

// instanceOfChangesSrc tests constructors instanceof remembers
// (instanceOfEntry) before and after each change that must be seen: the
// prototype property assigned; a Symbol.hasInstance of the constructor's
// own, by definition and through a new prototype of the constructor; the
// instance's chain changed, at its object and above it; a proxy in the
// chain; a primitive prototype, a TypeError; a bound function, a class, and
// a constructor with a property deleted. Each test runs warm, many times, so
// that the remembered answer is the one given.
const instanceOfChangesSrc = `
const out = []
function test(name, f) {
  let r
  for (let i = 0; i < 50; i++) {
    try { r = f() } catch (e) { r = e.constructor.name }
  }
  out.push(name + '=' + r)
}
function P() {}
const p = new P(), q = {}
test('plain', () => [p instanceof P, q instanceof P, 1 instanceof P, 'x' instanceof P].join())
P.prototype = {}
test('reassigned', () => [p instanceof P, new P() instanceof P].join())
const old = P.prototype
Object.defineProperty(P, Symbol.hasInstance, { value: v => v === q })
test('own hasInstance', () => [p instanceof P, q instanceof P].join())

function Q() {}
const qi = new Q()
test('before proto', () => qi instanceof Q)
const hp = Object.create(Function.prototype, { [Symbol.hasInstance]: { value: () => 'yes' } })
Object.setPrototypeOf(Q, hp)
test('ctor proto', () => qi instanceof Q)

function R() {}
const ri = new R(), other = {}
test('chain before', () => ri instanceof R)
Object.setPrototypeOf(ri, other)
test('chain object', () => ri instanceof R)
Object.setPrototypeOf(other, R.prototype)
test('chain above', () => ri instanceof R)
const deep = Object.create(Object.create(Object.create(R.prototype)))
test('deep', () => deep instanceof R)

function S() {}
const si = new S()
test('proxy before', () => si instanceof S)
let traps = 0
const viaProxy = Object.create(new Proxy(Object.create(S.prototype), { getPrototypeOf(t) { traps++; return Object.getPrototypeOf(t) } }))
test('proxy', () => [viaProxy instanceof S, traps > 0].join())
const proxied = new Proxy(si, { getPrototypeOf() { traps = -1; return null } })
test('proxy object', () => [proxied instanceof S, traps].join())

function T() {}
const ti = new T()
test('prim before', () => ti instanceof T)
T.prototype = 3
test('prim prototype', () => ti instanceof T)
test('prim prototype, primitive', () => 1 instanceof T)

function U() {}
const ui = new U()
test('bound target', () => ui instanceof U)
const B = U.bind(null)
test('bound', () => [ui instanceof B, {} instanceof B].join())
B.prototype = {}
test('bound with prototype', () => [ui instanceof B, Object.create(B.prototype) instanceof B].join())

class C {}
class D extends C {}
test('class', () => [new D() instanceof C, new C() instanceof D, new D() instanceof D].join())

function W() {}
const wi = new W()
W.extra = 1
test('before delete', () => wi instanceof W)
delete W.extra
test('after delete', () => wi instanceof W)
test('not callable', () => wi instanceof {})
out.join('\n')
`

const instanceOfChangesWant = `plain=true,false,false,false
reassigned=false,true
own hasInstance=false,true
before proto=true
ctor proto=true
chain before=true
chain object=false
chain above=true
deep=true
proxy before=true
proxy=true,true
proxy object=false,-1
prim before=true
prim prototype=TypeError
prim prototype, primitive=false
bound target=true
bound=true,false
bound with prototype=true,false
class=true,false,true
before delete=true
after delete=true
not callable=TypeError`

func TestInstanceOfKnown(t *testing.T) {
	// Serial: holds the collector off (holdCollectorNow).
	// The entries are forgotten at the first sweep after the collector has
	// run (gcEpoch), which a collection during the run would do before they
	// are counted. Holding the collector off stops new cycles, but not the
	// finalizer of one that ran just before, nor a cycle another test forces
	// with runtime.GC: so a cycle is run and seen first, and a run whose
	// epoch still moved is run again.
	defer holdCollectorNow(t)()
	for try := 0; ; try++ {
		waitCollection(t)
		e := gcEpoch.Load()
		r := newTestRuntime(t, Config{})
		v, err := r.Run(compileForTest(t, instanceOfChangesSrc))
		if err != nil {
			r.Close()
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != instanceOfChangesWant {
			t.Error(firstDifference(got, instanceOfChangesWant))
		}
		known := 0
		for _, e := range r.ctorsKnown {
			if e.ctor != 0 {
				known++
			}
		}
		r.Close()
		if gcEpoch.Load() != e && try < 5 {
			continue
		}
		if known == 0 {
			countErrorf(t, "no constructor remembered")
		}
		return
	}
}

// A remembered constructor is answered from its entry: a test of one that
// stops being ordinary is not.
func TestInstanceOfKnownEntry(t *testing.T) {
	// Serial: holds the collector off (holdCollectorNow).
	if unsafe.Sizeof(uintptr(0)) == 8 && unsafe.Sizeof(propCache{}) != 80 {
		t.Fatalf("property cache grew to %d bytes", unsafe.Sizeof(propCache{}))
	}
	// As in TestInstanceOfKnown: a collection seen during the run forgets
	// the entry, so a cycle is run and seen first, and a run whose epoch
	// still moved is run again.
	defer holdCollectorNow(t)()
	var (
		r *Runtime
		c Object
		e instanceOfEntry
	)
	for try := 0; ; try++ {
		waitCollection(t)
		epoch := gcEpoch.Load()
		r = newTestRuntime(t, Config{})
		v, err := r.Run(compileForTest(t, `function F() {}; const o = new F(); for (let i = 0; i < 3; i++) o instanceof F; F`))
		if err != nil {
			r.Close()
			t.Fatal(err)
		}
		c = v.Object()
		e = r.ctorsKnown[instanceOfSlot(c)]
		if (e.ctor != c || e.shape != r.objShape(c)) && gcEpoch.Load() != epoch && try < 5 {
			r.Close()
			continue
		}
		break
	}
	defer r.Close()
	if e.ctor != c || e.shape != r.objShape(c) {
		countSkipf(t, "F not remembered: %+v", e)
	}
	var ic propCache
	r.fillPropCache(&ic, c, r.hasInstanceAtom, false)
	r.noteInstanceOfSite(&ic, c)
	if got := ic.instanceProto; int(got) != int(e.idx)+1 {
		countFatalf(t, "site prototype slot = %d, want %d", got, e.idx+1)
	}
	// A collection's clearing of the shared cache must leave the site's
	// proof usable. The property cache already keeps this shape alive.
	clear(r.ctorsKnown[:])
	if int(ic.instanceProto) != int(e.idx)+1 || ic.shape != r.objShape(c) {
		t.Fatal("site lost its prototype slot with the shared cache")
	}
	r.ctorsKnown[instanceOfSlot(c)] = e
	if _, err := r.Run(compileForTest(t, `Object.defineProperty(F, Symbol.hasInstance, { value: () => false })`)); err != nil {
		t.Fatal(err)
	}
	if r.objShape(c) == e.shape {
		t.Fatal("an own Symbol.hasInstance left F's layout as it was")
	}
	if _, ok := r.instanceOfKnown(c, Obj(c)); ok {
		t.Error("answered from an entry F's new layout does not prove")
	}
	if _, err := r.instanceOfAt(&ic, Obj(c), Obj(c)); err != nil {
		t.Fatal(err)
	}
	if ic.instanceProto != 0 {
		t.Error("refilling the changed constructor kept the old prototype slot")
	}
}

// instanceOfSitesSrc has sites that each kept the prototype slot of a plain
// constructor meet what has none to go by, or whose answer has changed: a
// Symbol.hasInstance, a bound function, a proxy as the constructor, the value or
// a link of its chain, a chain grown or cut, a prototype replaced or that is no
// object. Each form of the operation has a site of its own.
const instanceOfSitesSrc = `var G, out = [];
function said(f, v, c) { try { G = c; return String(f(v, c)) } catch (e) { return e.name } }
// Each case has sites of its own, warm for a plain constructor and its instance.
function check(name, change) {
	var sites = ["return v instanceof c", "if (v instanceof c) return 1; return 0", "return v instanceof G", "return !(v instanceof c)"].map(function (s) { return (0, eval)("(function (v, c) { " + s + " })") });
	class P {} class C extends P {}
	var v = new C(), got = [];
	for (var f of sites) for (var i = 0; i < 300; i++) said(f, v, C);
	for (var pair of change(C, v, P)) for (var f of sites) { said(f, v, C); got.push(said(f, pair[0], pair[1])); }
	out.push(name + ": " + got.join());
}
check("hasInstance of its own", (C, v) => [[v, class { static [Symbol.hasInstance]() { return false } }], [1, class { static [Symbol.hasInstance]() { return 7 } }]]);
check("hasInstance given late", (C, v, P) => { Object.defineProperty(P, Symbol.hasInstance, { value: x => x === 1, configurable: true }); return [[v, C], [1, C]] });
check("bound", (C, v) => [[v, C.bind()], [{}, C.bind(1)], [v, function () {}.bind()]]);
check("bound later of the same layout", (C, v) => { var B = C.bind(); return [[v, B], [v, C], [new B, B]] });
check("proxy of the constructor", (C, v) => [[v, new Proxy(C, {})], [{}, new Proxy(C, {})], [v, new Proxy(C, { get(t, k) { return k === "prototype" ? Array.prototype : t[k] } })]]);
check("proxy as the value", (C, v) => [[new Proxy(v, {}), C], [new Proxy(v, { getPrototypeOf() { return null } }), C], [new Proxy({}, { getPrototypeOf() { return C.prototype } }), C]]);
check("a revoked proxy in the chain", (C, v) => { var r = Proxy.revocable({}, {}); var o = Object.create(r.proxy); r.revoke(); return [[o, C], [r.proxy, C], [v, C]] });
check("a revoked proxy as prototype", (C, v) => { var r = Proxy.revocable({}, {}); function F() {} F.prototype = r.proxy; var o = Object.create(r.proxy); r.revoke(); return [[v, F], [o, F]] });
check("the chain grows", (C, v) => { var o = v; for (var i = 0; i < 40; i++) o = Object.create(o); var m = Object.create(null); Object.setPrototypeOf(C.prototype, m); var a = [[o, C], [v, C], [v, Object]]; return a });
check("the chain is cut", (C, v, P) => { Object.setPrototypeOf(v, P.prototype); return [[v, C], [v, P], [Object.create(v), P]] });
check("another prototype", (C, v) => { function F() {} var o = new F; var w = F.prototype; F.prototype = {}; return [[o, F], [new F, F], [Object.create(w), F]] });
check("no object as prototype", (C, v) => { function F() {} F.prototype = 1; function N() {} N.prototype = null; return [[v, F], [1, F], [v, N], [v, () => 1], [v, Math.max]] });
check("a bound function with a prototype", (C, v) => { var n = 0; var F = function () {}.bind(); Object.defineProperty(F, "prototype", { get() { n++; return C.prototype } }); return [[v, F]] });
check("primitives and callables", (C, v) => [[1, C], ["s", C], [null, C], [undefined, C], [1n, C], [Symbol(), C], [v, {}], [v, 1], [v, null]]);
out.join("\n");`

// Node's answers.
const instanceOfSitesWant = `hasInstance of its own: false,0,false,true,true,1,true,false
hasInstance given late: false,0,false,true,true,1,true,false
bound: true,1,true,false,false,0,false,true,false,0,false,true
bound later of the same layout: true,1,true,false,true,1,true,false,true,1,true,false
proxy of the constructor: true,1,true,false,false,0,false,true,TypeError,TypeError,TypeError,TypeError
proxy as the value: true,1,true,false,false,0,false,true,true,1,true,false
a revoked proxy in the chain: TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,true,1,true,false
a revoked proxy as prototype: false,0,false,true,true,1,true,false
the chain grows: true,1,true,false,true,1,true,false,false,0,false,true
the chain is cut: false,0,false,true,true,1,true,false,true,1,true,false
another prototype: false,0,false,true,true,1,true,false,false,0,false,true
no object as prototype: TypeError,TypeError,TypeError,TypeError,false,0,false,true,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError
a bound function with a prototype: false,0,false,true
primitives and callables: false,0,false,true,false,0,false,true,false,0,false,true,false,0,false,true,false,0,false,true,false,0,false,true,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError,TypeError`

func TestInstanceOfAtWarmSites(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]Config{
		"handlers": Config{}.withNative(true), "table": Config{}.withNative(false), "JIT": {JIT: true},
	} {
		if cfg.JIT && !jitBuilt {
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, cfg)
			r.SetEvaluator(captureEvaluator)
			if got := stressRun(t, r, instanceOfSitesSrc); got != instanceOfSitesWant {
				t.Error(firstDifference(got, instanceOfSitesWant))
			}
		})
	}
}
