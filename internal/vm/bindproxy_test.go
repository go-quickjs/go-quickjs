package vm

import "testing"

// A proxy is bound as the function it wraps is: called through its apply
// trap, constructed through its construct trap where it is a constructor
// and a TypeError where it is not. Bound, one had crashed the runtime.
func TestBindProxy(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	const src = `
	const p = new Proxy(function f(a, b) { return new.target ? {r: [a, b]} : [this, a, b].join() }, {})
	const c = new Proxy(class { constructor(a, b) { this.s = a + b; this.t = new.target === c } }, {})
	const q = new Proxy((a, b) => a + b, {})
	const trap = new Proxy(function () {}, {apply: (t, x, a) => 'apply' + x + a, construct: (t, a, n) => ({v: 'construct' + a + (n === trap)})})
	const out = []
	const bp = p.bind('x', 1), bc = c.bind(null, 1), bq = Function.prototype.bind.call(q, null, 1), bt = trap.bind('y', 1)
	out.push(bp(2), new bp(2).r, bp.name, bp.length, new bc(2).s, new bc(2).t, bq(2), bt(2), new bt(2).v)
	out.push(new bp(3) instanceof Object, new bc(3) instanceof bc)
	try { new bq(2) } catch (e) { out.push(e.name) }
	try { bc(2) } catch (e) { out.push(e.name) }
	out.join('|')`
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	const want = "x,1,2|1,2|bound f|1|3|true|3|applyy1,2|construct1,2true|true|true|TypeError|TypeError"
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// A bound function's prototype is its target's, which a proxy's trap says,
// asked before the target's length is looked for and read and its name read
// (BoundFunctionCreate, then SetFunctionLength and SetFunctionName); each
// bound function had Function.prototype. A trap that throws, and a revoked
// proxy, throw there.
func TestBindReadsItsTarget(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	const src = `
	const out = [], P = {}
	function name(f) { try { const v = f(); return typeof v === 'object' && v ? 'object' : String(v) } catch (e) { return e.name } }
	function say(f) { out.push(name(f)) }
	const bind = Function.prototype.bind
	let log = []
	const traced = new Proxy(function f(a, b, c) {}, {
		get(t, k) { log.push('get ' + String(k)); return t[k] },
		getOwnPropertyDescriptor(t, k) { log.push('own ' + String(k)); return Reflect.getOwnPropertyDescriptor(t, k) },
		getPrototypeOf(t) { log.push('proto'); return P }})
	const b = bind.call(traced, null, 1)
	out.push(log.join(), b.name, b.length, Object.getPrototypeOf(b) === P)
	function f() {}
	Object.setPrototypeOf(f, P)
	say(() => Object.getPrototypeOf(bind.call(f)) === P)
	Object.setPrototypeOf(f, null)
	say(() => Object.getPrototypeOf(bind.call(f)))
	say(() => { class A {} class B extends A {} return Object.getPrototypeOf(B.bind()) === A })
	say(() => { async function g() {} return Object.getPrototypeOf(g.bind()) === Object.getPrototypeOf(g) })
	const thrower = trap => new Proxy(function () {}, {[trap]() { throw new RangeError() }})
	say(() => bind.call(thrower('getPrototypeOf')))
	say(() => bind.call(thrower('getOwnPropertyDescriptor')))
	say(() => bind.call(thrower('get')))
	say(() => bind.call(new Proxy(function (a, b) {}, {getOwnPropertyDescriptor() {}}), 0).length)
	say(() => bind.call(new Proxy(function (a, b) {}, {get: (t, k) => k === 'length' ? Infinity : 5}), 0, 1).length)
	const revoked = Proxy.revocable(function () {}, {}), later = Proxy.revocable(function () {}, {}), bound = later.proxy.bind()
	revoked.revoke(); later.revoke()
	say(() => bind.call(revoked.proxy)); say(bound); say(() => new bound); say(() => ({}) instanceof bound); say(() => typeof bound)
	say(() => bind.call(new Proxy({}, {})))
	out.join('|')`
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	const want = "proto,own length,get length,get name|bound f|2|true|true|null|true|true|RangeError|RangeError|RangeError|0|Infinity|TypeError|TypeError|TypeError|TypeError|function|TypeError"
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// A bound function constructs with its target and reads nothing of it
// itself: what a proxy's traps see of the construction is what they see of
// the proxy's own. new.target is the target where it was the bound
// function, through each of a chain, and otherwise as given. The proxy's
// prototype had been read before its construct trap was called.
func TestBoundConstruct(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	const src = `
	const out = []
	let log = []
	function T(a, b) { this.a = a; this.b = b }
	const p = new Proxy(T, {
		get(t, k) { log.push('get ' + String(k)); return t[k] },
		construct(t, a, n) { log.push('construct ' + a.join('') + (n === p ? 'p' : n.name)); return Reflect.construct(t, a, n) }})
	const say = v => { out.push(JSON.stringify(v) + log.join()); log = [] }
	const b = p.bind(0, 7), bb = b.bind(0, 8)
	log = []
	say(new b(1)); say(new bb(1)); say(Reflect.construct(b, [1], Array))
	b.prototype = T.prototype
	class D extends b { constructor(x) { super(x); this.d = this instanceof D } }
	say(new D(9))
	const A = Array.bind(null, 1, 2)
	A.prototype = Array.prototype
	class E extends A {}
	const e = new E(5)
	say([new A(3), e, e.length, e instanceof E])
	class C extends class { constructor() { this.n = new.target.name } } { x = 1 }
	const c = C.bind().bind()
	say([new c, Reflect.construct(c, [], E)])
	function R(...a) { return {a, g: arguments} }
	const r1 = new (R.bind(0, 1).bind(0, 2))(3), r2 = new (R.bind(0, 4))(5)
	say([r1, r2])
	out.join('|')`
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"a":7,"b":1}construct 71p,get prototype|{"a":7,"b":8}construct 781p,get prototype|{"a":7,"b":1}construct 71Array|{"a":7,"b":9,"d":true}construct 79D|[[1,2,3],[1,2,5],3,true]|[{"n":"C","x":1},{"n":"E","x":1}]|[{"a":[1,2,3],"g":{"0":1,"1":2,"2":3}},{"a":[4,5],"g":{"0":4,"1":5}}]`
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
