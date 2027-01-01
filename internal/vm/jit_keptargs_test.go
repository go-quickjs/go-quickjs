//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
)

// keptArgsSrc are functions that forward their arguments and give them to
// an apply of the program's own, which keeps the object made of them; it is
// written through while the function's loop runs, and the function reads
// its parameter after. rows says how it is written, or when it was made:
// by another function handed it or finding it stored, by the function
// itself, a getter, a conversion's valueOf, a finally block, one a throw
// runs; made in the middle of a loop native code runs (mid, midLoop,
// nestedMade), and written after the loop's code failed a guard (left);
// the parameter written and read through the object (assigned); its alias
// broken first (unmapped); the parameter written and read through the
// object, then the object written and read through the parameter (both),
// and that with the loop's code left before the first and between the two
// (leftBoth); the object made by the function's own read before the apply is
// given it (readFirst, readLoop). strict and initialized, and the rows named Strict and
// Default, have no mapped object: neither sees the other's write. builtin
// gives it to nobody.
const keptArgsSrc = `
	var keeps = { apply: function (x, l) { return l } }, held = null
	function put(l, v) { l[0] = v }
	function poke(v) { held[0] = v }
	function peek() { return held[0] }
	function show() { return Array.prototype.join.call(arguments, ',') }
	var trap = { get x() { held[0] = 'got'; return 0 }, valueOf: function () { held[0] = 'conv'; return 0 } }
	var idle = { x: 0, valueOf: function () { return 0 } }
	var rows = {
		handed: function (n, m) { var o = keeps.apply(null, arguments), s = ''; for (var i = 0; i < m; i++) { if (i === m - 5) put(o, 'named'); s = n } return s },
		stored: function (n, m) { held = keeps.apply(null, arguments); var s = ''; for (var i = 0; i < m; i++) { if (i === m - 5) poke('poked'); s = n } return s },
		own: function (n, m) { var o = keeps.apply(null, arguments), s = ''; for (var i = 0; i < m; i++) { if (i === m - 5) o[0] = 'own'; s = n } return s },
		getter: function (n, m) { held = keeps.apply(null, arguments); var s = 0; for (var i = 0; i < m; i++) { s += (i === m - 5 ? trap : idle).x; s = s + 1 } return s + ':' + n },
		getterLoop: function (n, m) { held = keeps.apply(null, arguments); var s = '', t = 0; for (var i = 0; i < m; i++) { t += (i === m - 5 ? trap : idle).x; s = n } return s },
		conversion: function (n, m) { held = keeps.apply(null, arguments); var s = '', t = 0; for (var i = 0; i < m; i++) { t = t + n * 1; t = 1 - (i === m - 5 ? trap : idle); s = n } return s },
		finallys: function (n, m) { var o = keeps.apply(null, arguments), s = ''; for (var i = 0; i < m; i++) { try { if (i === m - 5) throw 1; s = n } catch (e) { s = 'c' } finally { if (i === m - 5) put(o, 'final') } } return s },
		thrown: function (n, m) { held = keeps.apply(null, arguments); var s = '', c = 0; for (var i = 0; i < m; i++) { try { if (i === m - 5) { try { throw 1 } finally { poke('last') } } } catch (e) { c++ } s = n } return s + c },
		count: function (n, m) { var o = keeps.apply(null, arguments); for (var i = 0; i < m; i++) if (i === 5) put({ __proto__: null, 0: 0 }, 0), o[1] = 9; return i + ':' + m },
		assigned: function (n, m) { held = keeps.apply(null, arguments); var s = ''; for (var i = 0; i < m; i++) { n = i; s = peek() } return s },
		mid: function (n, m) { var o = null, s = ''; for (var i = 0; i < m; i++) { var r = (i === 10 ? keeps : show).apply(null, arguments); if (i === 10) o = r; if (i === m - 5) put(o, 'mid'); s = n + r } return s },
		midLoop: function (n, m) { var o = null, s = ''; for (var i = 0; i < m; i++) { if (i === (m >> 1)) o = keeps.apply(null, arguments); if (i === m - 5) put(o, 'half'); s = n } return s },
		left: function (n, m) { var o = keeps.apply(null, arguments), s = '', t = 0; for (var i = 0; i < m; i++) { t = t + (i > m - 9 ? 'x' : 1); if (i === m - 5) put(o, 'left'); s = n } return s + t.length },
		nested: function (n, m) { var o = keeps.apply(null, arguments), s = ''; for (var i = 0; i < 4; i++) for (var j = 0; j < m; j++) { if (i === 3 && j === m - 5) put(o, 'inner'); s = n } return s },
		nestedMade: function (n, m) { var o = null, s = '', k = 0; for (var i = 0; i < 4; i++) { if (i === 2) o = keeps.apply(null, arguments); for (var j = 0; j < m; j++) { if (i === 3 && j === m - 5) put(o, 'outer'); s = n } } return s },
		unmapped: function (n, m) { var o = keeps.apply(null, arguments), s = ''; for (var i = 0; i < m; i++) { if (i === m - 9) delete o[0]; if (i === m - 5) put(o, 'gone'); s = n } return s + o[0] },
		twice: function (n, m) { var o = keeps.apply(null, arguments), p = null, s = ''; for (var i = 0; i < m; i++) { if (i === m - 9) p = keeps.apply(null, arguments); if (i === m - 5) put(p, 'same'); s = n } return s + (o === p) },
		handsOn: function (n, m) { var o = keeps.apply(null, arguments), s = ''; for (var i = 0; i < m; i++) { if (i === m - 5) put(o, 'on'); s = n + '/' + show.apply(null, arguments) } return s },
		strict: function (n, m) { 'use strict'; var o = keeps.apply(null, arguments), s = ''; for (var i = 0; i < m; i++) { if (i === m - 5) put(o, 'no'); s = n } return s + o[0] },
		initialized: function (n, m = 0) { var o = keeps.apply(null, arguments), s = ''; for (var i = 0; i < m; i++) { if (i === m - 5) put(o, 'no'); s = n } return s + o[0] },
		both: function (n, m) { var o = keeps.apply(null, arguments), s = '', x, y, t = 0, u = 0; for (var i = 0; i < m; i++) { if (i === m - 9) n = 'P'; x = n; y = o[0]; if (i === m - 7) s = x + y; if (i === m - 5) put(o, 'O'); if (i === m - 3) s += '/' + n + o[0] } return s },
		bothStrict: function (n, m) { 'use strict'; var o = keeps.apply(null, arguments), s = '', x, y, t = 0, u = 0; for (var i = 0; i < m; i++) { if (i === m - 9) n = 'P'; x = n; y = o[0]; if (i === m - 7) s = x + y; if (i === m - 5) put(o, 'O'); if (i === m - 3) s += '/' + n + o[0] } return s },
		bothDefault: function (n, m = 0) { var o = keeps.apply(null, arguments), s = '', x, y, t = 0, u = 0; for (var i = 0; i < m; i++) { if (i === m - 9) n = 'P'; x = n; y = o[0]; if (i === m - 7) s = x + y; if (i === m - 5) put(o, 'O'); if (i === m - 3) s += '/' + n + o[0] } return s },
		leftBoth: function (n, m) { var o = keeps.apply(null, arguments), s = '', x, y, t = 0, u = 0; for (var i = 0; i < m; i++) { t = t + (i > m - 12 ? 'x' : 1); u = u + (i > m - 7 ? 'y' : 1); if (i === m - 9) n = 'P'; x = n; y = o[0]; if (i === m - 7) s = x + y; if (i === m - 5) put(o, 'O'); if (i === m - 3) s += '/' + n + o[0] } return s + t.slice(-2) + u.slice(-2) },
		leftBothStrict: function (n, m) { 'use strict'; var o = keeps.apply(null, arguments), s = '', x, y, t = 0, u = 0; for (var i = 0; i < m; i++) { t = t + (i > m - 12 ? 'x' : 1); u = u + (i > m - 7 ? 'y' : 1); if (i === m - 9) n = 'P'; x = n; y = o[0]; if (i === m - 7) s = x + y; if (i === m - 5) put(o, 'O'); if (i === m - 3) s += '/' + n + o[0] } return s + t.slice(-2) + u.slice(-2) },
		leftBothDefault: function (n, m = 0) { var o = keeps.apply(null, arguments), s = '', x, y, t = 0, u = 0; for (var i = 0; i < m; i++) { t = t + (i > m - 12 ? 'x' : 1); u = u + (i > m - 7 ? 'y' : 1); if (i === m - 9) n = 'P'; x = n; y = o[0]; if (i === m - 7) s = x + y; if (i === m - 5) put(o, 'O'); if (i === m - 3) s += '/' + n + o[0] } return s + t.slice(-2) + u.slice(-2) },
		readFirst: function (n, m) { var x = arguments[4], o = keeps.apply(null, arguments), s = ''; for (var i = 0; i < m; i++) { if (i === m - 5) put(o, 'read'); s = n } return s + x },
		readLoop: function (n, m) { var o = null, s = '', x; for (var i = 0; i < m; i++) { x = arguments[i > 9 ? 4 : 0]; if (i === m - 9) o = keeps.apply(null, arguments); if (i === m - 5) put(o, 'read'); s = n } return s + x },
		builtin: function (n, m) { var s = 0; for (var i = 0; i < m; i++) s += show.apply(null, arguments).length; return s + ':' + n },
	}
	function small(n) { var o = keeps.apply(null, arguments); put(o, 'small'); return n }
	function smallLater(n) { held = keeps.apply(null, arguments); poke('later'); return n }
	function smallStrict(n) { 'use strict'; var o = keeps.apply(null, arguments); put(o, 'no'); return n }
	rows.inlined = function (n, m) { var s = ''; for (var i = 0; i < m; i++) s = small(i) + smallLater(i) + smallStrict(i); return s }
	function run(calls, turns) {
		var out = []
		for (var name in rows) {
			var got = {}, order = []
			for (var k = 0; k < calls; k++) { var v = String(rows[name](1, turns)); if (!got[v]) { got[v] = 0; order.push(v) } got[v]++ }
			out.push(name + ' ' + order.join(' | '))
		}
		return out.join('\n')
	}
`

// keptArgsWant is run's answer, each row's, V8's.
const keptArgsWant = `handed named
stored poked
own own
getter 60:got
getterLoop got
conversion conv
finallys final
thrown last1
count 9:9
assigned 59
mid midmid,60
midLoop half
left left10
nested inner
nestedMade outer
unmapped 1gone
twice sametrue
handsOn on/on,60
strict 1no
initialized 1no
both PP/OO
bothStrict P1/PO
bothDefault P1/PO
leftBoth PP/OOxxyy
leftBothStrict P1/POxxyy
leftBothDefault P1/POxxyy
readFirst readundefined
readLoop readundefined
builtin 240:1
inlined smalllater59`

// TestJITKeptArgumentsObject pins that a write through a mapped arguments
// object is the parameter's in native code's frames too: the interpreter
// alone runs a frame once the object is given away (jitArgumentsAliased).
// Native code, which holds the parameters as values, had gone on after the
// apply given the object, or been entered again at a loop's header, and
// read the parameter as it had been.
func TestJITKeptArgumentsObject(t *testing.T) {
	t.Parallel()
	keptArgsForTest(t, keptArgsSrc, keptArgsWant,
		strings.NewReplacer("60:got", "3000:got", ",60", ",3000", "assigned 59", "assigned 2999", "240:1", "18000:1", "later59", "later2999", "left10", "left12").Replace(keptArgsWant))
}

// keptArgsForTest runs src's run in the interpreter, on its native handlers
// and on the Go table, in the baseline tier, in the tiers together and in
// the optimizing tier under stress: want is its answer for loops of 60
// turns, long for loops of 3,000.
func keptArgsForTest(t *testing.T, src, want, long string) {
	t.Helper()
	check := func(t *testing.T, r *Runtime) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		for i, src := range []string{"run(30, 60)", "run(3, 3000)", "run(30, 60)"} {
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			want := want
			if i == 1 {
				want = long
			}
			got, lines := strings.Split(r.strGo(v.String()), "\n"), strings.Split(want, "\n")
			for k, line := range lines {
				if k >= len(got) || got[k] != line {
					t.Errorf("%s: got %q, want %q", src, got[min(k, len(got)-1)], line)
				}
			}
		}
	}
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("interpreter/native=%v", native), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, nativeConfig(native))
			defer r.Close()
			check(t, r)
		})
	}
	t.Run("baseline", func(t *testing.T) {
		t.Parallel()
		baselineTierForTest(t)
		r := newTestRuntime(t, Config{JIT: true}.withNative(true))
		defer r.Close()
		check(t, r)
	})
	t.Run("tiers", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{JIT: true})
		defer r.Close()
		check(t, r)
	})
	for _, stress := range []jitStressConfig{{}, {threshold: true}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, background: true, checks: 3}} {
		t.Run(fmt.Sprintf("optimized/%+v", stress), func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.jitStress = stress
			check(t, r)
		})
	}
}

// gotArgsSrc are functions that only read their arguments, by index and by
// a key that is no index: a getter on Object.prototype, which such a read
// finds, is given the mapped arguments object and keeps it, and it is
// written through while the function's loop runs. rows says how: the read
// before the loop (afterLoop, second, sum, unlooped), or in it (sameLoop,
// used, late), its key an index past the arguments (index); the parameter
// written and read through the object (written, writtenIn), or both ways
// (both); a parameter a closure captures (captured, capturedWrite), and one
// beside captured ones and the variables of scopes the loop makes and
// closes every turn (scoped, scopedIn); in a generator, which yields and goes on with
// the object given away (generated, waited); one the
// function assigns first (assigned); the loop's code left between the read
// and the write (left); the function's own reads after (element, count,
// noParams). The object is given away in other ways too: by its name's
// getter (named), a key a conversion makes (converted), a call of what it
// has, whose this it is (called, tagged, optional), a setter (setter), a
// for...in, a spread, an iteration and an in (walked, spread, listed, has),
// a function's own store (stored); nothing can be put above
// Object.prototype, where a proxy would be given it (chained). A strict function's object, or one's whose parameters are no
// simple list, aliases no parameter, but is what its later reads read
// (strict, strictElement, strictCount, initialized).
const gotArgsSrc = `
	var kept = null
	Object.defineProperty(Object.prototype, 'leak', { configurable: true, get: function () { kept = this; return 0 } })
	Object.defineProperty(Object.prototype, '77', { configurable: true, get: function () { kept = this; return 0 } })
	Object.defineProperty(Object.prototype, 'store', { configurable: true, set: function () { kept = this } })
	Object.defineProperty(Object.prototype, 'keep', { configurable: true, writable: true, value: function () { kept = this } })
	var key = { toString: function () { return 'leak' } }, chained = 'no'
	try { Object.setPrototypeOf(Object.prototype, new Proxy({}, { get: function (o, k, self) { kept = self } })); chained = 'yes' } catch (e) {}
	function poke(b, v) { if (b) kept[0] = v; return b }
	function peek(b) { return b ? kept[0] : 0 }
	function lengthen(b, v) { if (b) kept.length = v; return b }
	var rows = {
		afterLoop: function (n, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = n } return s },
		sameLoop: function (n, m) { var s = 0; for (var i = 0; i < m; i++) { if (i === 3) arguments[i === 3 ? 'leak' : 0]; poke(i === m - 5, 'named'); s = n } return s },
		used: function (n, m) { var s = 0; for (var i = 0; i < m; i++) { s = arguments[i === 3 ? 'leak' : 0]; poke(i === m - 5, 'named'); s = n } return s },
		late: function (n, m) { var s = 0; for (var i = 0; i < m; i++) { s = arguments[i === m - 9 ? 'leak' : 0]; poke(i === m - 5, 'named'); s = n } return s },
		index: function (n, m) { var s = 0; arguments[77]; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = n } return s },
		sum: function (n, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { if (i > m - 5) poke(true, 10); s += n } return m - s },
		written: function (n, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { if (i === m - 5) n = 'param'; s = peek(i === m - 2) || s } return s },
		writtenIn: function (n, m) { var s = 0; for (var i = 0; i < m; i++) { arguments[i === m - 9 ? 'leak' : 0]; if (i === m - 5) n = 'param'; s = peek(i === m - 2) || s } return s },
		both: function (n, m) { var s = '', x, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { if (i === m - 9) n = 'P'; x = peek(i > m - 12); if (i === m - 7) s = n + x; poke(i === m - 5, 'O'); if (i === m - 3) s += '/' + n + x } return s },
		unlooped: function (n, m) { var k = 'leak'; arguments[k]; poke(true, 'named'); return n },
		second: function (n, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = m } return n },
		captured: function (n, m) { var s = 0, k = 'leak', g = function () { return n }; arguments[k]; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = n + g() } return s },
		capturedWrite: function (n, m) { var s = 0, k = 'leak', g = function (v) { n = v }; arguments[k]; for (var i = 0; i < m; i++) { if (i === m - 5) g('param'); s = peek(i === m - 2) || s } return s },
		assigned: function (n, m) { var s = 0, k = 'leak'; n = 5; arguments[k]; for (var i = 0; i < m; i++) { if (i === m - 5) s = peek(true); poke(i === m - 5, 'named') } return s + n },
		left: function (n, m) { var s = '', t = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { t = t + (i > m - 7 ? 'x' : 1); poke(i === m - 5, 'named'); s = n } return s + t.slice(-2) },
		element: function (n, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = arguments[0] } return s },
		count: function (n, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { lengthen(i === m - 5, 'len'); s = arguments.length } return s },
		noParams: function () { var s = 0, k = 'leak', m = arguments[1]; arguments[k]; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = arguments[0] } return s },
		strict: function (n, m) { 'use strict'; var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { poke(i === m - 5, 'no'); s = n } return s },
		strictElement: function (n, m) { 'use strict'; var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = arguments[0] } return s },
		strictCount: function (n, m) { 'use strict'; var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { lengthen(i === m - 5, 'len'); s = arguments.length } return s },
		named: function (n, m) { var s = 0; arguments.leak; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = n } return s },
		converted: function (n, m) { var s = 0; arguments[key]; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = n } return s },
		called: function (n, m) { var s = 0, k = 'keep', x = arguments[1]; arguments[k](); for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = n } return s },
		tagged: function (n, m) { var s = 0, k = 'keep', x = arguments[1]; arguments[k]` + "`x`" + `; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = n } return s },
		optional: function (n, m) { var s = 0, k = 'keep', x = arguments[1]; arguments?.[k]?.(); for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = n } return s },
		setter: function (n, m) { var s = 0, k = 'store', x = arguments[1]; arguments[k] = 1; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = n } return s },
		stored: function (n, m) { var s = 0, k = 0; for (var i = 0; i < m; i++) { if (i === m - 5) arguments[k] = 'own'; s = n } return s },
		has: function (n, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = n + (0 in arguments) } return s },
		walked: function (n, m) { var s = 0, k = 'leak', t = 0; arguments[k]; for (var j in arguments) t++; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = n } return s + t },
		spread: function (n, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = [...arguments][0] + n } return s },
		listed: function (n, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = Array.from(arguments)[0] + n } return s },
		descriptor: function (n, m) { var s = 0, k = '__proto__', x = arguments[k]; x.leak; arguments['leak']; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); s = n } return s },
		scoped: function (n, m) { var s = '', k = 'leak', f = null; arguments[k]; for (var i = 0; i < m; i++) { let c = i, d = c + 1; f = function () { return m + c + d }; poke(i === m - 5, 'named'); s = n } return s + (f() === 3 * m - 1) },
		scopedIn: function (n, m) { var s = '', x, f = null; for (var i = 0; i < m; i++) { let c = i; f = function () { return c - m }; x = arguments[i === m - 9 ? 'leak' : 0]; { let e = c; if (i === m - 9) f = function () { return e } } poke(i === m - 5, 'named'); s = n } return s + f() },
		generated: function (n, m) { var s = '', g = steps(n, m), x; while (!(x = g.next()).done) s = x.value; return s + x.value },
		waited: function (n, m) { var s = ''; for (var x of waits(n, m)) s = x; return s },
		initialized: function (n, m = 0) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { poke(i === m - 5, 'no'); s = n } return s },
	}
	function* steps(n, m) { var s = '', k = 'leak'; arguments[k]; for (let i = 0; i < m; i++) { let c = i, f = function () { return n + (c - i) }; poke(i === m - 5, 'named'); if (i > m - 9) yield f(); s = n } return s }
	function* waits(n, m) { var k = 'leak'; arguments[k]; yield 0; for (var i = 0; i < m; i++) { poke(i === m - 5, 'named'); if (i % 20 === 19) yield n } }
	function small(n) { var k = 'leak'; arguments[k]; poke(true, 'small'); return n }
	function smallWritten(n) { var k = 'leak'; arguments[k]; n = 'own'; return peek(true) }
	rows.inlined = function (n, m) { var s = ''; for (var i = 0; i < m; i++) s = small(i) + smallWritten(i); return s }
	function run(calls, turns) {
		var out = []
		for (var name in rows) {
			var got = {}, order = []
			for (var k = 0; k < calls; k++) { var v = String(rows[name](1, turns)); if (!got[v]) { got[v] = 0; order.push(v) } got[v]++ }
			out.push(name + ' ' + order.join(' | '))
		}
		out.push('chained ' + chained)
		return out.join('\n')
	}
`

// gotArgsWant is run's answer, each row's, V8's.
const gotArgsWant = `afterLoop named
sameLoop named
used named
late named
index named
sum -36
written param
writtenIn param
both PP/OO
unlooped named
second named
captured namednamed
capturedWrite param
assigned 5named
left namedxx
element named
count len
noParams named
strict 1
strictElement named
strictCount len
named named
converted named
called named
tagged named
optional named
setter named
stored own
has namedtrue
walked named2
spread namednamed
listed namednamed
descriptor named
scoped namedtrue
scopedIn named-1
generated named0named
waited named
initialized 1
inlined smallown
chained no`

// TestJITGotArgumentsObject is TestJITKeptArgumentsObject for a getter
// given the object by a read of arguments[k].
func TestJITGotArgumentsObject(t *testing.T) {
	t.Parallel()
	keptArgsForTest(t, gotArgsSrc, gotArgsWant, gotArgsWant)
}

const keptArgsChild = "QJS_TEST_KEPT_ARGS_CHILD"

// TestJITKeptArgumentsKinds is TestJITKeptArgumentsObject and
// TestJITGotArgumentsObject for what the parameter is passed and what is
// written to it through the object, of every kind: native code that goes on
// with the frame, the parameter's kind known to it, answers wrong or ends
// the process. So each set of programs has a process of its own, in each
// tier.
func TestJITKeptArgumentsKinds(t *testing.T) {
	t.Parallel()
	sets := map[string]func(*testing.T, func() *Runtime){
		"after": keptArgsAfter,
		"loops": keptArgsLoops,
		"kinds": keptArgsKinds,
	}
	if child := os.Getenv(keptArgsChild); child != "" {
		mode, set, _ := strings.Cut(child, "/")
		c := Config{JIT: true}
		var stress jitStressConfig
		switch mode {
		case "handlers", "table":
			c = nativeConfig(mode == "handlers")
		case "baseline":
			baselineTierForTest(t)
			c = c.withNative(true)
		case "stress":
			stress = jitStressConfig{threshold: true, budget: 3, deopt: 7}
		}
		sets[set](t, func() *Runtime {
			r := newTestRuntime(t, c)
			if c.JIT {
				r.jitStress = stress
				r.SetJITBackground(mode == "background")
			}
			return r
		})
		return
	}
	for _, mode := range []string{"handlers", "table", "baseline", "foreground", "background", "stress"} {
		for set := range sets {
			t.Run(mode+"/"+set, func(t *testing.T) {
				t.Parallel()
				cmd := exec.Command(os.Args[0], "-test.run=^TestJITKeptArgumentsKinds$", "-test.count=1", "-test.v")
				cmd.Env = append(os.Environ(), keptArgsChild+"="+mode+"/"+set)
				out, err := cmd.CombinedOutput()
				if err != nil || !strings.Contains(string(out), "--- PASS: TestJITKeptArgumentsKinds") {
					t.Fatalf("child: %v\n%s", err, out[:min(len(out), 4000)])
				}
			})
		}
	}
}

// keptArgsAnswer runs src, whose value is want.
func keptArgsAnswer(t *testing.T, r *Runtime, src, want string) {
	t.Helper()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatalf("%v\n%s", err, src)
	}
	if got := r.strGo(v.String()); got != want {
		t.Errorf("got  %s\nwant %s\n%s", got, want, src)
	}
}

// keptArgsAfter has a string's parameter written once the loop that gave
// the object away is left.
func keptArgsAfter(t *testing.T, newRuntime func() *Runtime) {
	r := newRuntime()
	defer r.Close()
	keptArgsAnswer(t, r, `
	var held = [], sw
	function show() {}
	function poke() { held[0] = 1 }
	var keeps = { apply: function (x, l) { held = l } }
	function f(a) { for (var i = 0; i < 12; i++) sw.apply(this, arguments); poke(); return +a }
	function g() { var r; for (var i = 0; i < 45; i++) r = f.apply(null, arguments); return r }
	function rounds(n) {
		var out = ''
		for (var k = 0; k < n; k++) { if (k % 30 === 20) sw = keeps; if (k % 30 === 0) sw = show; out += g('z') === 1 ? '1' : '-' }
		return out
	}
	rounds(300)`, strings.Repeat(strings.Repeat("-", 20)+strings.Repeat("1", 10), 10))
}

// keptArgsLoops has a parameter written in the loop that reads it, its
// object given to a getter before the loop.
func keptArgsLoops(t *testing.T, newRuntime func() *Runtime) {
	r := newRuntime()
	defer r.Close()
	keptArgsAnswer(t, r, `
	var kept = []
	Object.defineProperty(Object.prototype, 'leak', { configurable: true, get: function () { kept = this; return 0 } })
	function poke(v) { kept[0] = v }
	function calls(f, a) { var c = {}; for (var i = 0; i < 4000; i++) { var v = f(a, 60); c[v] = (c[v] || 0) + 1 } var s = ''; for (var k in c) s += k + 'x' + c[k] + ' '; return s }
	[
		calls(function (a, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { if (i > m - 5) poke(i); s += +a } return s }, '7'),
		calls(function (a, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { if (i > m - 5) poke(i); s += a.length } return s }, '7'),
		calls(function (a, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { poke(i); s += +a } return s }, '7'),
		calls(function (a, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { poke(i); s += (a + 'x').length } return s }, '7'),
		calls(function (a, m) { var s = 0, k = 'leak'; arguments[k]; for (var i = 0; i < m; i++) { poke(i); s += a.length } return s }, [1])
	].join('')`, "622x4000 NaNx4000 1770x4000 170x4000 NaNx4000 ")
}

// keptArgsKindsSrc sets up what keptArgsKind's programs name.
const keptArgsKindsSrc = `
	var W, held = [], sw, valued = { length: 7, valueOf: function () { return 3 }, toString: function () { return 'own' } }
	Object.defineProperty(Object.prototype, 'leak', { configurable: true, get: function () { held = this; return 0 } })
	function show() {}
	function poke() { held[0] = W }
	var keeps = { apply: function (x, l) { held = l } }; ''`

// keptArgsKind is a program that passes one value to a parameter, writes
// another to it through the arguments object, which an apply kept (applied)
// or a getter was given (got, looped), and reads the parameter by read: its
// answer is where that was not read of what was written, or, in the rounds
// that give no object away, of what was passed.
func keptArgsKind(passed, written, read string) string {
	return fmt.Sprintf(`(function () {
		W = %[2]s
		function applied(a) { for (var i = 0; i < 6; i++) sw.apply(this, arguments); poke(); return %[3]s }
		function got(a, k) { for (var i = 0; i < 6; i++) arguments[k]; poke(); return %[3]s }
		function looped(a, k) { var r; arguments[k]; for (var i = 0; i < 9; i++) { if (i === 5) poke(); r = %[3]s } return r }
		function plain(a) { return %[3]s }
		var P = %[1]s, wrote = String(plain(W)), not = String(plain(P)), bad = []
		for (var k = 0; k < 180; k++) {
			var on = k %% 60 >= 40, want = on ? wrote : not
			sw = on ? keeps : show
			if (!on) held = []
			var v = [String(applied(P)), String(got(P, on ? 'leak' : 1)), String(looped(P, on ? 'leak' : 1))]
			for (var j = 0; j < 3; j++) if (v[j] !== want) bad.push(k + ' ' + j + ': ' + v[j] + ' not ' + want)
		}
		return bad.slice(0, 3).join(', ')
	})()`, passed, written, read)
}

// keptArgsKinds runs keptArgsKind for a value of each kind passed, written
// and read in each way. Each value passed has a runtime of its own: the
// tests' runtimes hold their clocks, so that no code grows old, and one that
// ran all 968 programs compiled at the first call filled the JIT's budget
// with code none of which may go, and looked through all of it for room at
// each function after.
func keptArgsKinds(t *testing.T, newRuntime func() *Runtime) {
	values := []string{`"5"`, `"q"`, "1", "2.5", "true", "null", "undefined", "{}", "valued", "[1, 2, 3]", "9n"}
	reads := []string{"a", "typeof a === \"bigint\" ? 0 : +a", "typeof a === \"bigint\" ? 0 : a + 1", "a + \"x\"", "a == null ? 0 : a.length", "a ? 1 : 2", "a === W", "typeof a"}
	for _, passed := range values {
		r := newRuntime()
		keptArgsAnswer(t, r, keptArgsKindsSrc, "")
		for _, written := range values {
			for _, read := range reads {
				keptArgsAnswer(t, r, keptArgsKind(passed, written, read), "")
			}
		}
		r.Close()
	}
}

// TestMappedArgumentsAreMarked holds every place that makes a mapped
// arguments object to the mark of the frame whose parameters it aliases
// (letArgumentsOut): objMappedArguments is set by mapArguments alone, which
// newPrivateArguments alone calls, which newArgumentsObject calls, marking
// the frame, and rsArgsIndex, whose object no one else has until a read of
// it finds a getter (readArguments) or an apply is given it (regApplyArgs,
// which makes one where there is none), either of which marks the frame.
// Another maker, which fails here, goes through newArgumentsObject or says
// why its object is not given away. A function LetsArgumentsOut speaks of
// is not marked, and has no native code.
func TestMappedArgumentsAreMarked(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					switch n.Sel.Name {
					case "mapArguments", "newPrivateArguments", "readArguments", "letArgumentsOut":
						got[fn.Name.Name+" uses "+n.Sel.Name] = true
					}
				case *ast.KeyValueExpr:
					if k, ok := n.Key.(*ast.Ident); ok && k.Name == "flags" {
						ast.Inspect(n.Value, func(n ast.Node) bool {
							if id, ok := n.(*ast.Ident); ok && id.Name == "objMappedArguments" {
								got[fn.Name.Name+" sets the flag"] = true
							}
							return true
						})
					}
				case *ast.CallExpr:
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "objAddFlags" {
						for _, arg := range n.Args[1:] {
							ast.Inspect(arg, func(n ast.Node) bool {
								if id, ok := n.(*ast.Ident); ok && id.Name == "objMappedArguments" {
									got[fn.Name.Name+" sets the flag"] = true
								}
								return true
							})
						}
					}
				case *ast.AssignStmt:
					if n.Tok != token.OR_ASSIGN && n.Tok != token.ASSIGN {
						return true
					}
					for _, e := range n.Rhs {
						if id, ok := e.(*ast.Ident); ok && id.Name == "objMappedArguments" {
							got[fn.Name.Name+" sets the flag"] = true
						}
					}
				}
				return true
			})
		}
	}
	want := []string{"mapArguments sets the flag", "newPrivateArguments uses mapArguments",
		"newArgumentsObject uses newPrivateArguments", "newArgumentsObject uses letArgumentsOut",
		"rsArgsIndex uses newPrivateArguments", "rsArgsIndex uses readArguments", "readArguments uses letArgumentsOut",
		"regApplyArgs uses newPrivateArguments", "regApplyArgs uses letArgumentsOut"}
	for _, w := range want {
		if !got[w] {
			t.Errorf("no longer: %s", w)
		}
		delete(got, w)
	}
	for g := range got {
		t.Errorf("new: %s", g)
	}

	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	fn := func(src string) *closure {
		v, err := r.Run(compileForTest(t, "("+src+")"))
		if err != nil {
			t.Fatal(err)
		}
		return r.objFn(v.Object()).closure
	}
	for _, c := range []struct {
		src    string
		marked bool
	}{
		{"function (a, b) { return show.apply(null, arguments) }", true},
		{"function (a, b) { return arguments[a] }", true},
		{"function (a, b) { return arguments[a] + show.apply(null, arguments) }", true},
		{"function (a, b) { return show(arguments) }", false},
		{"function (a, b) { arguments[0] = 1; return a }", false},
		{"function (a, b) { 'use strict'; return arguments[a] }", false},
		{"function (a, b = 1) { return arguments[a] }", false},
		{"function () { return arguments[0] }", false},
	} {
		cl := fn(c.src)
		f := &frame{cl: cl, args: []Value{Int(1), Int(2)}, locals: make([]Value, cl.fn.LocalCount)}
		o := r.newArgumentsObject(f)
		if out := r.argumentsAreOut(f); out != c.marked {
			t.Errorf("%s: its frame marked %v, want %v", c.src, out, c.marked)
		}
		if r.objFlags(o)&objMappedArguments != 0 && !c.marked {
			if !cl.fn.LetsArgumentsOut() {
				t.Errorf("%s: a mapped object given away, its frame not marked", c.src)
			}
			if _, err := jitcompile.LowerReg(cl.fn.RegCode(), cl.fn); err == nil {
				t.Errorf("%s: lowered, though its frames are not marked", c.src)
			}
		}
		n := len(f.openUpvalues)
		if c.marked {
			r.letArgumentsOut(f, o)
		}
		if len(f.openUpvalues) != n {
			t.Errorf("%s: marked twice", c.src)
		}
		for _, u := range f.openUpvalues {
			r.closeUpval(u)
		}
		if r.argumentsAreOut(f) {
			t.Errorf("%s: marked once its cells are closed", c.src)
		}
	}
}

// TestJITUnaliasedArgumentsStayNative pins which frames the interpreter
// alone runs once their arguments object is made: those whose object
// aliases a parameter and is given away. A strict function's, one's whose
// parameters are no simple list, one's that gives its arguments to the
// built-in apply alone and one's made for the function's own reads, a
// parameter captured or not, go on in native code.
func TestJITUnaliasedArgumentsStayNative(t *testing.T) {
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitState().reporting = true
	const own = `
	rows.ownPast = function (n, m) { var s = 0, x = arguments[5], k = 'nothing'; x = x || arguments[k]; for (var i = 0; i < m; i++) s += n; return s + ':' + x }
	rows.ownDefault = function (n, m) { var s = 0, d = 2; for (var i = 0; i < m; i++) s += (arguments[2] || d) + n; return s }
	rows.ownCount = function (n, m) { var s = 0; for (var i = 0; i < m; i++) s += arguments.length > 1 ? arguments[0] + n : i; return s }
	rows.ownCaptured = function (n, m) { var s = 0, k = 'nothing', x = arguments[k], g = function () { return n }; for (var i = 0; i < m; i++) s += n; return s + ':' + x + g() }
	`
	for _, src := range []string{keptArgsSrc, own, "run(30, 60)", "run(30, 60)"} {
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	made := func(name string) (n uint64) {
		for k, c := range r.jit.regEnded {
			if strings.HasPrefix(k, "arguments object made at ") && strings.HasSuffix(k, " in "+name) {
				n += c
			}
		}
		return n
	}
	rows := r.objGetOwn(r.global, r.atoms.intern("rows")).value().Object()
	stats := func(name string) jitSSAStats {
		cl := r.objFn(r.objGetOwn(rows, r.atoms.intern(name)).value().Object()).closure
		e := r.jit.regCache[r.jitRegKeyOf(cl)]
		if e == nil || e.invalid || e.code == nil {
			t.Fatalf("%s has no native code", name)
		}
		return e.life.ssaStats
	}
	for _, name := range []string{"strict", "initialized", "bothStrict", "bothDefault", "builtin", "ownPast", "ownCaptured"} {
		before := stats(name)
		if _, err := r.Run(compileForTest(t, "for (var i = 0; i < 20; i++) rows."+name+"(1, 60)")); err != nil {
			t.Fatal(err)
		}
		if work := stats(name).work - before.work; work < 20*60 {
			t.Errorf("%s: native code did the work of %d instructions in 20 calls of 60 turns", name, work)
		}
		if n := made(name); n != 0 {
			t.Errorf("%s: %d frames left to the interpreter for its arguments object", name, n)
		}
	}
	for _, name := range []string{"ownDefault", "ownCount"} {
		if n := made(name); n != 0 {
			t.Errorf("%s: %d frames left to the interpreter for its arguments object", name, n)
		}
	}
	for _, name := range []string{"handed", "midLoop"} {
		if made(name) == 0 {
			t.Errorf("%s: no frame left to the interpreter for its arguments object", name)
		}
	}
}

// keptArgsProgram is a function of random statements, made of rnd: in one
// or two loops, it reads its parameters, writes them through its arguments
// object, itself or in a function that finds it, gives the arguments to the
// built-in apply and to one that keeps them, or to a getter its read of
// arguments[k] finds, at turns it picks. One in three only reads them.
func keptArgsProgram(rnd *rand.Rand) string {
	var b strings.Builder
	params := []string{"", "a", "a, b", "a, b, c", "a, a", "a, b = 5"}[rnd.Intn(6)]
	names := strings.Split(strings.ReplaceAll(params, " = 5", ""), ", ")
	param := func() string {
		if names[0] == "" {
			return "arguments.length"
		}
		return names[rnd.Intn(len(names))]
	}
	fmt.Fprintf(&b, "function f(%s) {", params)
	if !strings.Contains(params, "=") && params != "a, a" && rnd.Intn(5) == 0 {
		b.WriteString(" 'use strict';")
	}
	b.WriteString(" var o = null, s = 0;")
	reads := rnd.Intn(3) == 0
	stmt := func() {
		when := fmt.Sprintf("if (i %s %d) ", []string{"===", "%", ">"}[rnd.Intn(3)], 1+rnd.Intn(40))
		if rnd.Intn(3) == 0 {
			when = ""
		}
		kind := rnd.Intn(10)
		if reads && (kind == 2 || kind == 3 || kind == 7) {
			kind = 9
		}
		switch kind {
		case 0, 1:
			fmt.Fprintf(&b, " %ss = s + '%c' + %s;", when, 'a'+rune(rnd.Intn(26)), param())
			b.WriteString(" s = String(s).slice(-60);")
		case 2, 3:
			fmt.Fprintf(&b, " if (i === %d) o = held = keeps.apply(null, arguments);", rnd.Intn(30))
		case 4:
			fmt.Fprintf(&b, " if (o) %so[%d] = i;", strings.TrimSpace(when)+" ", rnd.Intn(3))
		case 5:
			fmt.Fprintf(&b, " %spoke(%d, 'p' + i);", when, rnd.Intn(3))
		case 6:
			fmt.Fprintf(&b, " %ss = s + (%s).x;", when, []string{"trap", "idle"}[rnd.Intn(2)])
		case 7:
			fmt.Fprintf(&b, " %ss = show.apply(null, arguments) + %s;", when, param())
		case 8:
			fmt.Fprintf(&b, " try { %sthrow i } catch (e) { s = s + %s } finally { %spoke(0, i) } s = String(s).slice(-60);", when, param(), when)
		case 9:
			fmt.Fprintf(&b, " %ss = s + arguments[i === %d ? 'leak' : %d];", when, rnd.Intn(30), rnd.Intn(4))
		}
	}
	loop := func() {
		b.WriteString(" for (var i = 0; i < 45; i++) {")
		for n := 2 + rnd.Intn(4); n > 0; n-- {
			stmt()
		}
		b.WriteString(" }")
	}
	loop()
	if rnd.Intn(2) == 0 {
		loop()
	}
	fmt.Fprintf(&b, " return s + '|' + %s }\n", param())
	return b.String()
}

// TestJITKeptArgumentsRandom compares native code with the interpreter on
// such functions, TestJITEscapeRandom's variables choosing the seeds.
func TestJITKeptArgumentsRandom(t *testing.T) {
	t.Parallel()
	const setup = `
	var keeps = { apply: function (x, l) { return l } }, held = null
	function poke(i, v) { if (held) held[i] = v }
	function show() { return Array.prototype.join.call(arguments, ',') }
	var trap = { get x() { poke(0, 'got'); return 1 } }, idle = { x: 2 }
	Object.defineProperty(Object.prototype, 'leak', { get: function () { held = this; return 'L' } })
	function calls(n) { var out = []; for (var k = 0; k < n; k++) { held = null; out.push(f(k & 3, 'q', k)); held = null; out.push(f()) } return out.join(' ') }
	`
	first, programs := escapeSeedsForTest(60)
	for seed := first; seed < first+programs; seed++ {
		src := setup + keptArgsProgram(rand.New(rand.NewSource(int64(seed))))
		var want string
		for k, stress := range []jitStressConfig{{}, {}, {threshold: true}, {threshold: true, budget: 3, deopt: 7}} {
			r := newTestRuntime(t, Config{JIT: k != 0})
			if k != 0 {
				r.jitCallThreshold, r.jitICThreshold, r.jitStress = 1, 1, stress
			}
			var got string
			for _, s := range []string{src, "calls(6)", "calls(6)"} {
				v, err := r.Run(compileForTest(t, s))
				if err != nil {
					t.Fatalf("seed %d: %v\n%s", seed, err, src)
				}
				if s != src {
					got = r.strGo(v.String())
				}
			}
			r.Close()
			if k == 0 {
				want = got
			} else if got != want {
				t.Fatalf("seed %d, stress %+v:\n%s\n got %s\nwant %s", seed, stress, src, got, want)
			}
		}
	}
}
