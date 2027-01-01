package vm

import "testing"

// superProtoSetup makes the derived classes TestSuperPrototypeOrder and
// TestJITSuperPrototypeOrder construct, of six kinds of parent, each
// written plainly, with its super() in an arrow, after a loop, and with no
// constructor of its own; and order(name), what each logs when constructed
// for a new.target whose prototype's read is logged, and late(name), whose
// prototype the object has when the constructor sets new.target's before
// its super(): new.target a plain function, a class's own prototype being
// fixed.
const superProtoSetup = `
	var log;
	function Scripted() { log.push('body'); }
	class Based { constructor() { log.push('body'); } f = log.push('field'); }
	var parents = { Scripted, Based, Map, Array, Error, Object, Promise };
	var args = name => name === 'Promise' ? [() => {}] : [];
	var before = () => {};
	var classes = {};
	for (const name in parents) {
		const P = parents[name];
		classes[name] = [
			class extends P { constructor(...a) { log.push('derived'); before(); super(...a); log.push('after'); } },
			class extends P { constructor(...a) { log.push('derived'); before(); const s = () => super(...a); s(); log.push('after'); } },
			class extends P { constructor(...a) {
				log.push('derived'); before();
				let n = 0;
				for (let i = 0; i < 2000; i++) n += i;
				super(...a);
				log.push(n === 1999000 ? 'after' : n); } },
			class extends (class extends P {}) { constructor(...a) { log.push('derived'); before(); super(...a); log.push('after'); } },
		];
	}
	// kinds make the new.targets whose prototype's read is logged: a proxy,
	// and a bound function given a getter.
	var kinds = [
		p => new Proxy(function () {}, { get(t, k, r) {
			if (k === 'prototype') { log.push('proto'); return p; }
			return Reflect.get(t, k, r);
		} }),
		p => Object.defineProperty(function () {}.bind(), 'prototype', { get() { log.push('proto'); return p; } }),
	];
	function order(name) {
		const out = new Set();
		for (const C of classes[name]) for (const kind of kinds) for (let i = 0; i < 12; i++) {
			const p = {};
			log = [];
			const o = Reflect.construct(C, args(name), kind(p));
			out.add(log.join() + (Object.getPrototypeOf(o) === p ? '' : ', of another prototype'));
		}
		return [...out].join(' | ');
	}
	function late(name) {
		const out = new Set();
		for (const C of classes[name]) for (let i = 0; i < 12; i++) {
			const T = function () {}, was = T.prototype, set = {};
			before = () => { T.prototype = set; };
			log = [];
			const p = Object.getPrototypeOf(Reflect.construct(C, args(name), T));
			before = () => {};
			out.add(p === set ? 'set' : p === was ? 'was' : 'another');
		}
		return [...out].join(' | ');
	}
	`

// superProtoOrders is what order gives of each parent: the prototype read
// once, by the base's or the built-in's construction, before its body and
// after what the derived constructor does before its super().
var superProtoOrders = [][2]string{
	{"Scripted", "derived,proto,body,after"},
	{"Based", "derived,proto,field,body,after"},
	{"Map", "derived,proto,after"},
	{"Array", "derived,proto,after"},
	{"Error", "derived,proto,after"},
	{"Object", "derived,proto,after"},
	{"Promise", "derived,proto,after"},
}

// superProtoCheck holds r, which has run superProtoSetup, to
// superProtoOrders, and its objects to the prototype new.target has when
// super() runs.
func superProtoCheck(t *testing.T, r *Runtime) {
	t.Helper()
	for _, c := range superProtoOrders {
		for _, q := range [][2]string{{"order", c[1]}, {"late", "set"}} {
			src := q[0] + "('" + c[0] + "')"
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatalf("%s: %v", src, err)
			}
			if got := r.strGo(v.String()); got != q[1] {
				t.Errorf("%s: %s, want %s", src, got, q[1])
			}
		}
	}
}

// A derived constructor's construction reads nothing of new.target: its
// prototype is read once, when super() comes to the constructor that makes
// the object (OrdinaryCreateFromConstructor), whatever that is.
func TestSuperPrototypeOrder(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		t.Run(map[bool]string{true: "native", false: "gotable"}[native], func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{}.withNative(native))
			defer r.Close()
			if _, err := r.Run(compileForTest(t, superProtoSetup)); err != nil {
				t.Fatal(err)
			}
			superProtoCheck(t, r)
		})
	}
}

// What a script may see of a construction that has no object before its
// super(): a prototype whose read throws leaves this unbound, for a second
// super() to bind; a second super() after one that bound it makes, and
// reads, again before it throws; a constructor that returns an object reads
// nothing; and one that calls no super(), or returns a primitive, throws.
func TestSuperPrototypeUnbound(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		t.Run(map[bool]string{true: "native", false: "gotable"}[native], func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{}.withNative(native))
			defer r.Close()
			v, err := r.Run(compileForTest(t, `
				var log, fail = 0;
				var T = new Proxy(function () {}, { get(t, k, r) {
					if (k === 'prototype') { log.push('proto'); if (fail-- > 0) throw new RangeError('no'); }
					return Reflect.get(t, k, r);
				} });
				var of = f => { try { return f() } catch (e) { return e.name } };
				class B { constructor() { log.push('body'); } }
				var classes = {
					throws: class extends B { constructor() {
						log.push(of(() => super()), of(() => this)); super(); log.push(typeof this); } },
					twice: class extends B { constructor() { super(); const t = this; log.push(of(() => super()), t === this); } },
					returns: class extends B { constructor() { return {}; } },
					none: class extends B { constructor() { } },
					primitive: class extends B { constructor() { super(); return 1; } },
				};
				var out = [];
				for (const name in classes) {
					const seen = new Set();
					for (let i = 0; i < 12; i++) {
						log = [];
						fail = name === 'throws' ? 1 : 0;
						log.push(of(() => typeof Reflect.construct(classes[name], [], T)));
						seen.add(log.join());
					}
					out.push(name + ':' + [...seen].join('|'));
				}
				out.join(' ')`))
			if err != nil {
				t.Fatal(err)
			}
			const want = "throws:proto,RangeError,ReferenceError,proto,body,object,object " +
				"twice:proto,body,proto,body,ReferenceError,true,object " +
				"returns:object none:ReferenceError primitive:proto,body,TypeError"
			if got := r.strGo(v.String()); got != want {
				t.Errorf("got  %s\nwant %s", got, want)
			}
		})
	}
}

// Each super() of a construction with no object before it makes its own:
// one whose parent throws leaves its object to nobody, and the next makes
// another, of the prototype new.target has by then, and of the parent the
// class has by then -- in a class of the parent, one two classes from it,
// and one whose super() is in an arrow.
func TestSuperPrototypeAgain(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		t.Run(map[bool]string{true: "native", false: "gotable"}[native], func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{}.withNative(native))
			defer r.Close()
			superAgainCheck(t, r)
		})
	}
}

// superAgainCheck is TestSuperPrototypeAgain's, in r.
func superAgainCheck(t *testing.T, r *Runtime) {
	t.Helper()
	v, err := r.Run(compileForTest(t, `
		var seen, fail, between;
		var again = () => {
			class B { constructor() { seen.push(this); this.k = 1; if (fail-- > 0) throw 1; } }
			class M extends B { constructor() { super(); this.m = 1; } }
			return [
				class extends B { constructor() { try { super() } catch (e) { between(new.target) } super(); } },
				class extends M { constructor() { try { super() } catch (e) { between(new.target) } super(); } },
				class extends B { constructor() { const s = () => super(); try { s() } catch (e) { between(new.target) } s(); } },
			];
		};
		function own() {
			const out = new Set();
			for (const C of again()) for (let i = 0; i < 12; i++) {
				const T = function () {}, was = T.prototype, set = {};
				seen = []; fail = 1; between = t => { t.prototype = set; };
				const o = Reflect.construct(C, [], T), at = Object.getPrototypeOf;
				out.add([seen.length, seen[0] === seen[1], o === seen[1], at(seen[0]) === was, at(o) === set, Object.keys(o).join('')].join());
			}
			return [...out].join(' | ');
		}
		function other() {
			const out = new Set();
			for (let i = 0; i < 12; i++) for (const C of again()) {
				const T = function () {}, set = {};
				seen = []; fail = 1; between = t => { t.prototype = set; Object.setPrototypeOf(C, Map); };
				const o = Reflect.construct(C, [], T);
				out.add([seen.length, o === seen[0], Object.getPrototypeOf(o) === set, Map.prototype.set.call(o, 1, 2) === o, Object.keys(o).length].join());
			}
			return [...out].join(' | ');
		}
		own() + ' ' + own() + ' ' + other() + ' ' + other()`))
	if err != nil {
		t.Fatal(err)
	}
	const own, other = "2,false,true,true,true,k | 2,false,true,true,true,km", "1,false,true,true,0"
	if got, want := r.strGo(v.String()), own+" "+own+" "+other+" "+other; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
