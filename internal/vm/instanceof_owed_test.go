package vm

import "testing"

// owedPrototypeSrc asks instanceof of functions that still owe their
// prototype (funcData's protoPending), and says what a script can see of
// when it is made: the answers, the order of the function's keys, and what a
// Symbol.hasInstance of its own finds. A function's caller is left out, a key
// the engine lists and Node does not.
const owedPrototypeSrc = `const out = [], say = (n, ...a) => out.push(n + ': ' + a.join(' '))
const named = K => Reflect.ownKeys(K).filter(k => k !== 'caller').map(String).join()
const ask = (v, K) => { try { return v instanceof K } catch (e) { return e.name } }
const sites = () => ['return v instanceof K', 'if (v instanceof K) return true; return false', 'G = K; return v instanceof G'].map(s => {
  const f = (0, eval)('(function (v, K) { ' + s + ' })')
  return (v, K) => { try { return f(v, K) } catch (e) { return e.name } }
})
var G
const kinds = {
  'a function': () => function (a, b) {},
  'a class': () => class { static s = 1 },
  'an arrow': () => () => 1,
  'a method': () => ({ m() {} }).m,
  'a generator': () => function* () {},
  'an async function': () => async function () {},
  'a bound function': () => function () {}.bind(null),
  'a proxy': () => new Proxy(function () {}, {}),
  'a function with properties': () => { const K = function (a) {}; K.x = 1; K[Symbol.iterator] = 2; K.y = 3; return K },
  'a function without its name': () => { const K = function (a) {}; K.x = 1; delete K.name; return K },
  'a frozen function': () => Object.freeze(function () {}),
  'a function closed to properties': () => Object.preventExtensions(function () {}),
}
// Each kind asked first of a primitive and of an object, by a site met
// before by functions alike, and what the constructor's keys are then.
for (const k in kinds) for (const first of [5, {}]) {
  const got = []
  for (const f of sites()) for (let i = 0; i < 3; i++) {
    const K = kinds[k]()
    got.push([f(first, K), f({}, K), f(5, K), named(K)].join(' '))
  }
  say(k + ', of ' + typeof first, got.every(g => g === got[0]) ? got[0] : got.join(' | '))
}
// Properties added before the first instanceof, and after it.
for (const f of sites()) {
  const K = function (a) {}
  K.a = 1; f({}, K); K.b = 2; f({}, K)
  say('added', named(K), Object.keys(K), JSON.stringify(Object.getOwnPropertyDescriptor(K, 'prototype')), K.prototype.constructor === K, named(K.prototype))
}
// What a Symbol.hasInstance of the function's own finds, a method and a
// getter, and one of its parent.
for (const own of [
  { value(v) { return named(this) + (this.prototype.constructor === this) } },
  { get() { const n = named(this) + (this.prototype.constructor === this); return () => { say('getter', n); return true } } },
]) for (const f of sites()) {
  const K = function (a) {}
  K.x = 1
  Object.defineProperty(K, Symbol.hasInstance, { ...own, configurable: true })
  say('own', f(5, K), f({}, K), named(K))
}
for (const f of sites()) {
  const K = function (a) {}
  Object.setPrototypeOf(K, { __proto__: Function.prototype, [Symbol.hasInstance](v) { say('parent', named(this)); return v === 5 } })
  say('own', f(5, K), f({}, K), named(K))
}
// The prototype made for the answer is the one a construction gives.
for (const f of sites()) {
  const K = function () {}, before = f({}, K), k = new K
  say('made', before, f(k, K), Object.getPrototypeOf(k) === K.prototype)
  const P = K.prototype
  K.prototype = {}
  say('replaced', f(k, K), f(new K, K), f(Object.create(P), K))
  K.prototype = 5
  say('no object', f(k, K), f(5, K))
}
out.join('\n')`

// owedPrototypeWant is what Node says.
const owedPrototypeWant = `a function, of number: false false false length,name,prototype
a function, of object: false false false length,name,prototype
a class, of number: false false false length,name,prototype,s
a class, of object: false false false length,name,prototype,s
an arrow, of number: false TypeError false length,name
an arrow, of object: TypeError TypeError false length,name
a method, of number: false TypeError false length,name
a method, of object: TypeError TypeError false length,name
a generator, of number: false false false length,name,prototype
a generator, of object: false false false length,name,prototype
an async function, of number: false TypeError false length,name
an async function, of object: TypeError TypeError false length,name
a bound function, of number: false false false length,name
a bound function, of object: false false false length,name
a proxy, of number: false false false length,name,prototype
a proxy, of object: false false false length,name,prototype
a function with properties, of number: false false false length,name,prototype,x,y,Symbol(Symbol.iterator)
a function with properties, of object: false false false length,name,prototype,x,y,Symbol(Symbol.iterator)
a function without its name, of number: false false false length,prototype,x
a function without its name, of object: false false false length,prototype,x
a frozen function, of number: false false false length,name,prototype
a frozen function, of object: false false false length,name,prototype
a function closed to properties, of number: false false false length,name,prototype
a function closed to properties, of object: false false false length,name,prototype
added: length,name,prototype,a,b a,b {"value":{},"writable":true,"enumerable":false,"configurable":false} true constructor
added: length,name,prototype,a,b a,b {"value":{},"writable":true,"enumerable":false,"configurable":false} true constructor
added: length,name,prototype,a,b a,b {"value":{},"writable":true,"enumerable":false,"configurable":false} true constructor
own: true true length,name,prototype,x,Symbol(Symbol.hasInstance)
own: true true length,name,prototype,x,Symbol(Symbol.hasInstance)
own: true true length,name,prototype,x,Symbol(Symbol.hasInstance)
getter: length,name,prototype,x,Symbol(Symbol.hasInstance)true
getter: length,name,prototype,x,Symbol(Symbol.hasInstance)true
own: true true length,name,prototype,x,Symbol(Symbol.hasInstance)
getter: length,name,prototype,x,Symbol(Symbol.hasInstance)true
getter: length,name,prototype,x,Symbol(Symbol.hasInstance)true
own: true true length,name,prototype,x,Symbol(Symbol.hasInstance)
getter: length,name,prototype,x,Symbol(Symbol.hasInstance)true
getter: length,name,prototype,x,Symbol(Symbol.hasInstance)true
own: true true length,name,prototype,x,Symbol(Symbol.hasInstance)
parent: length,name,prototype
parent: length,name,prototype
own: true false length,name,prototype
parent: length,name,prototype
parent: length,name,prototype
own: true false length,name,prototype
parent: length,name,prototype
parent: length,name,prototype
own: true false length,name,prototype
made: false true true
replaced: false true false
no object: TypeError false
made: false true true
replaced: false true false
no object: TypeError false
made: false true true
replaced: false true false
no object: TypeError false`

// TestInstanceOfOwedPrototype: whatever makes the instanceof, and whichever
// kind of function it is asked of, a primitive's first or an object's, a
// script sees nothing of when the function's prototype was made. Compiled
// code's is TestJITInstanceOfOwedPrototypeUnseen.
func TestInstanceOfOwedPrototype(t *testing.T) {
	t.Parallel()
	for name, native := range map[string]bool{"handlers": true, "table": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, nativeConfig(native))
			r.SetEvaluator(captureEvaluator)
			if got := stressRun(t, r, owedPrototypeSrc); got != owedPrototypeWant {
				t.Error(firstDifference(got, owedPrototypeWant))
			}
		})
	}
}

// TestInstanceOfSiteNotesTheLayoutKept: an instanceof's site notes a
// constructor by the layout it keeps, never by the one it has while it owes
// its prototype: the site had met two layouts of one constructor, and what is
// compiled for the layouts a site has met found no prototype in the first.
// Asked of a primitive, which needs no prototype for its answer, the site
// notes the same. A bound function owes none, a proxy's site notes nothing,
// and an arrow function has none to make.
func TestInstanceOfSiteNotesTheLayoutKept(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, make string
		layouts    int  // the site has met,
		prototype  bool // each with a prototype.
	}{
		{"a function", "function () {}", 1, true},
		{"a function with a property", "Object.assign(function () {}, { x: 1 })", 1, true},
		{"a class", "class {}", 1, true},
		{"an arrow", "() => 1", 1, false},
		{"a bound function", "function () {}.bind(null)", 1, false},
		{"a proxy", "new Proxy(function () {}, {})", 0, false},
	} {
		for _, first := range []string{"5", "{}"} {
			for mode, native := range map[string]bool{"handlers": true, "table": false} {
				t.Run(c.name+" of "+first+"/"+mode, func(t *testing.T) {
					t.Parallel()
					r := newTestRuntime(t, nativeConfig(native))
					v, err := r.Run(compileForTest(t, `function site(v, K) { return v instanceof K }
						const K = `+c.make+`
						for (const v of [`+first+`, {}, 5, {}]) try { site(v, K) } catch (e) {}
						site`))
					if err != nil {
						t.Fatal(err)
					}
					met := map[*shape]bool{}
					eachSiteForTest(r.objFn(v.Object()).closure.closureCode, func(ic *propCache) {
						note := func(e *propCache) {
							if e.shape != nil && e.shape != noShape {
								met[e.shape] = true
							}
						}
						note(ic)
						if ic.poly != nil {
							for i := range ic.poly.n {
								note(&ic.poly.entries[i])
							}
						}
					})
					if len(met) != c.layouts {
						t.Errorf("the site has met %d layouts, want %d", len(met), c.layouts)
					}
					for s := range met {
						has := false
						for _, k := range s.keys[:s.n] {
							has = has || k.key == atomPrototype
						}
						if has != c.prototype {
							t.Errorf("a layout of %d keys has a prototype: %v, want %v", s.n, has, c.prototype)
						}
					}
				})
			}
		}
	}
}
