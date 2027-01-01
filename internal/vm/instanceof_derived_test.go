package vm

import "testing"

// instanceOfDerivedSrc is instanceOfSitesSrc for derived classes, whose sites
// keep a slot marked siteDerived: what such a site relies on, changed after it
// has learned -- a Symbol.hasInstance anywhere on the constructor's chain, a
// class on it given another prototype, a bound function or a proxy among them,
// and layouts that change and answer the same.
const instanceOfDerivedSrc = `var G, out = [];
function said(f, v, c) { try { G = c; return String(f(v, c)) } catch (e) { return e.name } }
// Each case has sites of its own, warm for a class that is depth classes away
// from a plain one, and for its instance; what it answers first after the
// change is told, and the answers are the same for each depth.
function check(name, change) {
	var all = [];
	for (var depth = 1; depth <= 3; depth++) {
		var sites = ["return v instanceof c", "if (v instanceof c) return 1; return 0", "return v instanceof G", "return !(v instanceof c)"].map(function (s) { return (0, eval)("(function (v, c) { " + s + " })") });
		var classes = [class {}], got = [];
		for (var i = 0; i < depth; i++) classes.unshift(class extends classes[0] {});
		var C = classes[0], v = new C();
		for (var f of sites) for (var i = 0; i < 300; i++) said(f, i & 1 ? v : {}, C);
		for (var pair of change(C, v, classes)) for (var f of sites) { got.push(said(f, pair[0], pair[1])); said(f, v, C); }
		all.push(got.join());
	}
	out.push(name + ": " + (all[0] === all[1] && all[1] === all[2] ? all[0] : all.join(" | ")));
}
var one = { value: function (x) { return x === 1 }, configurable: true };
check("nothing", (C, v, all) => [[v, C], [{}, C], [new all[1], C], [1, C]]);
for (let at of [0, 1, 9]) {
	let which = all => all[Math.min(at, all.length - 1)];
	check("a static hasInstance at " + at, (C, v, all) => { Object.defineProperty(which(all), Symbol.hasInstance, one); return [[v, C], [1, C]] });
	check("one given and taken away at " + at, (C, v, all) => { Object.defineProperty(which(all), Symbol.hasInstance, one); var a = said((v, c) => v instanceof c, v, C); delete which(all)[Symbol.hasInstance]; return [[v, C], [1, C], [a, C]] });
	check("a getter at " + at, (C, v, all) => { Object.defineProperty(which(all), Symbol.hasInstance, { get() { return x => x === 1 } }); return [[v, C], [1, C]] });
	check("a prototype with a hasInstance at " + at, (C, v, all) => { Object.setPrototypeOf(which(all), class { static [Symbol.hasInstance](x) { return x === 1 } }); return [[v, C], [1, C]] });
	check("no prototype at " + at, (C, v, all) => { Object.setPrototypeOf(which(all), null); return [[v, C], [{}, C], [1, C]] });
	check("a bound function above " + at, (C, v, all) => { Object.setPrototypeOf(which(all), function () {}.bind()); return [[v, C], [{}, C]] });
	check("a proxy above " + at, (C, v, all) => { var n = 0; Object.setPrototypeOf(which(all), new Proxy(function () {}, { get(t, k, r) { n++; return k === Symbol.hasInstance ? x => x === n : t[k] } })); return [[v, C], [1, C]] });
	check("another key at " + at, (C, v, all) => { which(all).other = 1; delete which(all).other; which(all).more = 2; return [[v, C], [{}, C]] });
	check("many keys at " + at, (C, v, all) => { for (var i = 0; i < 100; i++) which(all)["k" + i] = i; return [[v, C], [{}, C]] });
}
function parent(name, make) {
	check(name, (C, v) => { var P = make(); class D extends P {} class E extends D {} return [[new E, E], [new E, D], [v, E], [{}, D], [1, E]] });
}
parent("a class of a bound function", () => { var P = function () {}.bind(); P.prototype = {}; return P });
parent("a class of a proxy", () => new Proxy(class {}, {}));
parent("a class of a parent with a hasInstance", () => class { static [Symbol.hasInstance](x) { return x === 1 } });
parent("a class of a function whose prototype changes", () => { function F() {} return F });
parent("a class of a built-in", () => Map);
check("a bound derived class", (C, v) => [[v, C.bind()], [{}, C.bind()]]);
check("a proxy of a derived class", (C, v) => [[v, new Proxy(C, {})], [{}, new Proxy(C, {})]]);
check("a value's prototypes changed", (C, v, all) => { var w = Object.setPrototypeOf({}, C.prototype); Object.setPrototypeOf(v, all[1].prototype); return [[v, C], [w, C], [v, all[1]]] });
out.join("\n");`

// Node's answers.
const instanceOfDerivedWant = `nothing: true,1,true,false,false,0,false,true,false,0,false,true,false,0,false,true
a static hasInstance at 0: false,0,false,true,true,1,true,false
one given and taken away at 0: true,1,true,false,false,0,false,true,false,0,false,true
a getter at 0: false,0,false,true,true,1,true,false
a prototype with a hasInstance at 0: false,0,false,true,true,1,true,false
no prototype at 0: true,1,true,false,false,0,false,true,false,0,false,true
a bound function above 0: true,1,true,false,false,0,false,true
a proxy above 0: false,0,false,true,false,0,false,true
another key at 0: true,1,true,false,false,0,false,true
many keys at 0: true,1,true,false,false,0,false,true
a static hasInstance at 1: false,0,false,true,true,1,true,false
one given and taken away at 1: true,1,true,false,false,0,false,true,false,0,false,true
a getter at 1: false,0,false,true,true,1,true,false
a prototype with a hasInstance at 1: false,0,false,true,true,1,true,false
no prototype at 1: true,1,true,false,false,0,false,true,false,0,false,true
a bound function above 1: true,1,true,false,false,0,false,true
a proxy above 1: false,0,false,true,false,0,false,true
another key at 1: true,1,true,false,false,0,false,true
many keys at 1: true,1,true,false,false,0,false,true
a static hasInstance at 9: false,0,false,true,true,1,true,false
one given and taken away at 9: true,1,true,false,false,0,false,true,false,0,false,true
a getter at 9: false,0,false,true,true,1,true,false
a prototype with a hasInstance at 9: false,0,false,true,true,1,true,false
no prototype at 9: true,1,true,false,false,0,false,true,false,0,false,true
a bound function above 9: true,1,true,false,false,0,false,true
a proxy above 9: false,0,false,true,false,0,false,true
another key at 9: true,1,true,false,false,0,false,true
many keys at 9: true,1,true,false,false,0,false,true
a class of a bound function: true,1,true,false,true,1,true,false,false,0,false,true,false,0,false,true,false,0,false,true
a class of a proxy: true,1,true,false,true,1,true,false,false,0,false,true,false,0,false,true,false,0,false,true
a class of a parent with a hasInstance: false,0,false,true,false,0,false,true,false,0,false,true,false,0,false,true,true,1,true,false
a class of a function whose prototype changes: true,1,true,false,true,1,true,false,false,0,false,true,false,0,false,true,false,0,false,true
a class of a built-in: true,1,true,false,true,1,true,false,false,0,false,true,false,0,false,true,false,0,false,true
a bound derived class: true,1,true,false,false,0,false,true
a proxy of a derived class: true,1,true,false,false,0,false,true
a value's prototypes changed: false,0,false,true,true,1,true,false,true,1,true,false`

func TestInstanceOfDerivedSites(t *testing.T) {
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
			if got := stressRun(t, r, instanceOfDerivedSrc); got != instanceOfDerivedWant {
				t.Error(firstDifference(got, instanceOfDerivedWant))
			}
		})
	}
}

// TestInstanceOfDerivedSlot: a derived class's site keeps its prototype slot,
// marked, with what proves the rest of the chain -- the parent's layout, or the
// chain's validity cell past two prototypes -- and one that inherits another
// Symbol.hasInstance, or one that can change, keeps none.
func TestInstanceOfDerivedSlot(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, class string
		derived     bool
		cell        bool
	}{
		{"one away", "class C extends P {}", true, false},
		{"two away", "class M extends P {} class C extends M {}", true, true},
		{"three away", "class M extends P {} class N extends M {} class C extends N {}", true, true},
		{"plain", "class C {}", false, false},
		{"another's", "Object.defineProperty(P, Symbol.hasInstance, { value: () => true }); class M extends P {} class C extends M {}", false, false},
		{"one that can change", "Object.defineProperty(P, Symbol.hasInstance, { value: Function.prototype[Symbol.hasInstance], writable: true }); class M extends P {} class C extends M {}", false, false},
	} {
		for name, native := range map[string]bool{"handlers": true, "table": false} {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, nativeConfig(native))
				v, err := r.Run(compileForTest(t, "class P {} "+c.class+
					" function site(v, c) { return v instanceof c } var held = new C; for (var i = 0; i < 10; i++) site(held, C); held = [held, C, site]; site"))
				if err != nil {
					t.Fatal(err)
				}
				cc := r.objFn(v.Object()).closure.closureCode
				marked := false
				for i := range cc.ic {
					ic := &cc.ic[i]
					if ic.instanceProto == 0 || ic.instanceProto == siteOwnNames || ic.instanceProto&siteDerived == 0 {
						continue
					}
					marked = true
					if (ic.cell != nil) != c.cell || ic.p1 == 0 || ic.p2 == 0 {
						t.Errorf("site %d: slot %#x, cell %v, p1 %d, p2 %d", i, ic.instanceProto, ic.cell != nil, ic.p1, ic.p2)
					}
				}
				if marked != c.derived {
					t.Errorf("a marked slot: %v, want %v", marked, c.derived)
				}
			})
		}
	}
}
