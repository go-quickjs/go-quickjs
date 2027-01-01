package vm

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"unsafe"
)

// sharedElemsForTest reports whether v is an array whose elements an array
// literal's arrays share, and their storage.
func sharedElemsForTest(r *Runtime, v Value) (bool, unsafe.Pointer) {
	if !v.IsObject() || r.objClass(v.Object()) != ClassArray {
		return false, nil
	}
	o := v.Object()
	return r.objFlags(o)&objSharedElems != 0, unsafe.Pointer(unsafe.SliceData(r.objElems(o)))
}

// TestSharedArrayLiteral pins that register code makes the arrays of a
// literal of constants over one storage of the constants, marked shared. A
// literal with anything but constants, or none, has no site.
func TestSharedArrayLiteral(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, `
	function lit() { return [1, 2.5, 'x', true, null, undefined, '', -3]; }
	function notConst(x) { return [1, x]; }
	function empty() { return []; }
	[lit(), lit(), notConst(1), empty(), JSON.stringify(lit())]`))
	if err != nil {
		t.Fatal(err)
	}
	get := func(i int) Value {
		e, err := r.getIndexed(v, Int(i))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	s1, p1 := sharedElemsForTest(r, get(0))
	s2, p2 := sharedElemsForTest(r, get(1))
	if !s1 || !s2 || p1 != p2 {
		t.Errorf("literal arrays shared %v %v, one storage %v", s1, s2, p1 == p2)
	}
	if s, _ := sharedElemsForTest(r, get(2)); s {
		t.Errorf("a literal of a variable shares its elements")
	}
	if s, _ := sharedElemsForTest(r, get(3)); s {
		t.Errorf("an empty literal shares its elements")
	}
	if got := r.strGo(get(4).String()); got != `[1,2.5,"x",true,null,null,"",-3]` {
		t.Errorf("got %s", got)
	}
	r.Close()
}

// TestSharedArrayLiteralWrites pins that every way a script can write an
// array leaves a shared literal's other arrays as they were, and does to
// the array written what it does to an array of its own: each write is run
// on a shared array, and the literal's next arrays must be as they were.
// Each has a literal of its own, which gives sharing up after a few copies.
func TestSharedArrayLiteralWrites(t *testing.T) {
	t.Parallel()
	writes := []string{
		`a[0] = 9`,
		`a[1] += 1`,
		`a[0]++`,
		`var b = a; for (var i = 0; i < 2; i++) b[i] += 1`,
		`a.push(7)`,
		`a.push(7); a[0] = 8`,
		`a.pop(); a.push(42)`,
		`a.pop(); a[a.length] = 5`,
		`a.shift()`,
		`a.unshift(0)`,
		`a.splice(1, 2, 'p', 'q', 'r')`,
		`a.splice(1)`,
		`a.splice('1', 1, 'q')`,
		`a.splice(0, 0, 'p')`,
		`a.splice(0, 0, 'p'); a[1] = 'w'`,
		`a.splice(1, 1, 'q')`,
		`a.splice(1, 2, 'p')`,
		`a.splice(0, 2)`,
		`a.reverse()`,
		`a.sort()`,
		`a.sort(function (x, y) { return String(y) < String(x) ? -1 : 1; })`,
		`a.fill(0)`,
		`a.fill(0, 1, 3)`,
		`a.copyWithin(0, 3)`,
		`a.length = 2; a.push('z', 'z', 'z', 'z')`,
		`a.length = 10; a[7] = 1`,
		`a.length = 0; a[0] = 'w'`,
		`delete a[0]`,
		`Object.defineProperty(a, 1, { get: function () { return 0; } })`,
		`Object.defineProperty(a, 1, { value: 'd', writable: false })`,
		`Object.freeze(a)`,
		`Object.seal(a); a[0] = 's'`,
		`Object.preventExtensions(a); a[1] = 'p'`,
		`a[100000] = 1`,
		`a[8] = 1`,
		`Reflect.set(a, 2, 'r')`,
		`Object.assign(a, ['a', 'b'])`,
		`(function () { arguments[0] = 'arg'; }).apply(null, a)`,
		`(function (x) { x = 3; arguments[1] = 4; }).apply(null, a)`,
		`(function (x, y) { x = 1; y = 2; arguments[0] = 9; })(...a)`,
		`var i = 0; for (var v of a) { a[i++] = 'f'; }`,
		`a.forEach(function (v, i, arr) { arr[i] = 'e'; })`,
		`a.map(function (v) { return v; })[0] = 'm'`,
		`a.concat([1])[0] = 'c'`,
		`a.slice()[0] = 's'`,
		`[...a][0] = 's'`,
		`Array.from(a)[0] = 'f'`,
		`Object.setPrototypeOf(a, null); a[0] = 'n'`,
		`a.with(0, 'w')[0] = 'q'`,
		`a.toSorted()[0] = 't'`,
		`a.toSpliced(0, 1)[0] = 't'`,
		`a.toReversed()[0] = 't'`,
		`for (var i = 0; i < a.length; i++) a[i] = i * 2`,
		`for (var i = 0; i < 20; i++) a.push(i)`,
		`while (a.length) a.pop()`,
		`for (var i = 0; i < 3; i++) a.length--`,
		`a[0] = a; a[1] = [a]`,
		`Array.prototype.push.call(a, 7)`,
		`Array.prototype.pop.call(a)`,
		`Object.preventExtensions(a); a.length = 1`,
		`Object.seal(a); a.length = 10`,
		`a[a.length] = 5`,
		`for (var i = 0; i < 3; i++) a[a.length] = i`,
		`a.__defineGetter__('1', function () { return 0; })`,
		`var b = a; b[1] += 2`,
		`var b = a, i = 1, y = 2; b[i] += y`,
		`var b = a, y = 2; b[1] -= y`,
		`var b = a, i = 2; b[i] *= 3`,
		`var b = a; b[0] |= 4`,
		`var b = a, i = 0; b[i]++`,
		`var b = a; for (var i = 0; i < 2; i++) { var y = i + 1; b[i] += y; }`,
		`var b = a; b[1] += Math.max(1, 2)`,
		`var b = a, i = 1; b[i] += Math.max(1, 2)`,
		`var b = a; for (var i = 0; i < 2; i++) b[i] -= i`,
		`var b = a; for (var i = 0; i < 2; i++) b[0] += i`,
		`var b = a, i = 1; var r = (b[i] += 2); b[0] = r`,
		`var b = a, i = 0; var r = b[i]++; b[2] = r`,
		`a.push(...[7, 8])`,
		`a.pop(...[])`,
		`Array.prototype.push.apply(a, [7])`,
		`Reflect.apply(Array.prototype.pop, a, [])`,
		`Object.defineProperty(a, 'p', { get: Array.prototype.pop }); a.p`,
		`[a[0], a[2]] = ['d', 'e']`,
		`[a[1], ...a[3]] = 'xyz'`,
		`({ p: a[1], q: a[2] = 'dflt' } = { p: 'o' })`,
		`for (a[0] in { k: 1 });`,
		`for (a[1] of ['o', 'f']);`,
		`with (a) { length = 1 }`,
		`Object.defineProperties(a, { 0: { value: 'dp' }, length: { value: 2 } })`,
		`Reflect.defineProperty(a, 0, { value: 'rd' })`,
		`Reflect.defineProperty(a, 'length', { value: 1 })`,
		`Object.defineProperty(a, 'length', { writable: false })`,
		`Object.assign(a, { 0: 'o', 2: 'p' })`,
		`new Proxy(a, {})[0] = 'px'`,
		`new Proxy(a, {}).length = 1`,
		`var o = Object.create(a); o[0] = 'own'; a[1] = o[0]`,
		`a.sort(function (x, y) { a[0] = 'mid'; return String(x) < String(y) ? -1 : 1; })`,
		`Array.prototype.fill.call(a, 'f', 2)`,
		`Array.prototype.reverse.call(a)`,
		`Array.prototype.copyWithin.call(a, 1, 0, 2)`,
		`Array.prototype.unshift.call(a, 'u')`,
		`Array.prototype.shift.call(a)`,
		`a.length = a.length; a[0] = 'same'`,
	}
	for _, form := range []string{"function", "script", "interpreter"} {
		for _, w := range writes {
			// Inside a function, or as the script's own code.
			run := `(function () { ` + w + ` })();`
			switch form {
			case "script":
				run = w + `;`
			case "interpreter":
				// A function with a direct eval.
				run = `(function () { ` + w + `; if (a.length < 0) eval(''); })();`
			}
			r := newTestRuntime(t, Config{})
			v, err := r.Run(compileForTest(t, `
			var lit = function () { return [1, 2.5, 'x', true, null, undefined, 'z']; };
			var a = lit();
			a`))
			if err != nil {
				t.Fatal(err)
			}
			if s, _ := sharedElemsForTest(r, v); !s {
				t.Fatalf("the array written is not shared: %v", s)
			}
			v, err = r.Run(compileForTest(t, `
			var thrown = '';
			try { `+run+` } catch (e) { thrown = e.name; }
			// A write after it, which finds the array's flag as the write left
			// it: shared still where the storage changed is caught here.
			try { a[0] = 'after'; } catch (e) { thrown += '+' + e.name; }
			var keys = Object.getOwnPropertyNames(a).join();
			var vals = [];
			for (var i = 0; i < a.length; i++) vals.push(a[i] === a ? 'self' : typeof a[i] === 'object' && a[i] !== null ? 'obj' : String(a[i]));
			[thrown, a.length, keys, vals.join(), Object.isFrozen(a), JSON.stringify(lit()), JSON.stringify(lit())].join(' | ')`))
			if err != nil {
				t.Fatalf("%s: %v", w, err)
			}
			got := r.strGo(v.String())
			r.Close()
			const pristine = `[1,2.5,"x",true,null,null,"z"] | [1,2.5,"x",true,null,null,"z"]`
			if len(got) < len(pristine) || got[len(got)-len(pristine):] != pristine {
				t.Errorf("%s, %s: the literal's next arrays changed: %s", form, w, got)
			}
		}
	}
}

// TestSharedArrayLiteralOtherRealm pins that another realm's push and pop,
// which a call does not apply as this realm's leaves (the built-in's own
// fast path then), copy a shared literal's elements before writing them.
func TestSharedArrayLiteralOtherRealm(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	other := keepRealm(t, r)
	for _, method := range []string{"pop", "push"} {
		f, err := r.RunIn(other, compileForTest(t, `Array.prototype.`+method))
		if err != nil {
			t.Fatal(err)
		}
		r.objSetOwnRaw(r.global, r.atoms.intern("otherMethod"), f, propDefault)
		a, err := r.Run(compileForTest(t, `var lit = function () { return [1, 2, 3]; }; var a = lit(); a`))
		if err != nil {
			t.Fatal(err)
		}
		if s, _ := sharedElemsForTest(r, a); !s {
			t.Fatal("the literal's array is not shared")
		}
		// Called by this realm's code, where the method is not one of its
		// leaves; then a store, which finds the array as the call left it.
		v, err := r.Run(compileForTest(t, `otherMethod.call(a, 9); a[0] = 7; JSON.stringify(lit())`))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != `[1,2,3]` {
			t.Errorf("another realm's %s wrote the literal's elements: %s", method, got)
		}
	}
}

// TestSharedArrayLiteralGivesUp pins that a literal whose arrays keep being
// written stops sharing, and makes each array of its own, as before.
func TestSharedArrayLiteralGivesUp(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
	function mk() { return [0, 0, 0, 0]; }
	var first = mk();
	function acc() { var s = mk(); for (var i = 0; i < 16; i++) s[i & 3] += i; return s; }
	var out = [];
	for (var k = 0; k < 100; k++) out.push(acc().join());
	[out.every(function (s) { return s === '24,28,32,36'; }), mk(), first]`))
	if err != nil {
		t.Fatal(err)
	}
	ok, err := r.getIndexed(v, Int(0))
	if err != nil {
		t.Fatal(err)
	}
	if !ok.Truthy() {
		t.Error("a written literal's arrays came out wrong")
	}
	last, err := r.getIndexed(v, Int(1))
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := sharedElemsForTest(r, last); s {
		t.Error("a literal written each time still shares its elements")
	}
	first, err := r.getIndexed(v, Int(2))
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := sharedElemsForTest(r, first); !s {
		t.Error("a literal's first array, never written, does not share its elements")
	}
}

// TestSharedArrayLiteralMetered pins that the memory meter counts a
// literal's shared storage once, with the word before it: the first array kept
// adds it, and each one after its header alone. The site's own array of it
// (propCache.p1) is a cache of the function's, which the measure leaves out.
//
// With the collector held: past one of its cycles a turn's end takes back
// the register code of the functions that ran (idleLook), which the meter
// counts too, until their next call. A cycle under way as the hold began
// may still end within the measurement, which is then made again.
func TestSharedArrayLiteralMetered(t *testing.T) {
	t.Parallel()
	holdCollector(t)
	r := newTestRuntime(t, Config{MemoryLimit: 1 << 40})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var a = null, b = null, c = null;
		function lit() { return [0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19]; }
		function keep(n) { if (n == 1) a = lit(); else if (n == 2) b = lit(); else c = lit(); }
		for (var i = 0; i < 3; i++) { keep(1); keep(2); keep(3) }
		a = b = c = null`)); err != nil {
		t.Fatal(err)
	}
	if s, _ := sharedElemsForTest(r, r.runOrFatalForTest(t, `lit()`)); !s {
		t.Fatal("the literal's arrays are not shared")
	}
	var w [4]int64
	// Measured again where a collection ended in between, which has the idle
	// look take back code of functions that ran: with the collector held, one
	// under way at most, and any a test beside this one forces.
	for tries, at := 1, gcEpoch.Load()-1; at != gcEpoch.Load(); tries++ {
		if tries > 20 {
			t.Fatal("a collection ended in each of 20 measurements")
		}
		at = gcEpoch.Load()
		r.runOrFatalForTest(t, "keep(1); keep(2); keep(3); a = b = c = null")
		w[0] = r.meter.walk(r)
		for n := 1; n <= 3; n++ {
			r.runOrFatalForTest(t, "keep("+string(rune('0'+n))+")")
			w[n] = r.meter.walk(r)
		}
	}
	// The first adds its twenty elements and the two words before them too.
	const shared = (20 + 2) * 8
	if d1, d2, d3 := w[1]-w[0], w[2]-w[1], w[3]-w[2]; d1 != d2+shared || d2 != d3 {
		t.Errorf("each array kept adds %d, %d, %d bytes, want the first %d more", d1, d2, d3, shared)
	}
}

// runOrFatalForTest runs src in r.
func (r *Runtime) runOrFatalForTest(t *testing.T, src string) Value {
	t.Helper()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestSharedArrayLiteralConstants pins what a literal of constants shares
// and that its arrays hold what an array of its own holds: large and small
// doubles, int32's bounds, long strings. Negations (-0 among them), NaN and
// Infinity, which are not constants' pushes, holes, BigInts and nested
// literals make no site of the literal holding them, while a nested
// literal of constants is one of its own.
func TestSharedArrayLiteralConstants(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("long", 300)
	src := `
		function nums() { return [0, 1e300, 5e-324, 2147483647, 2147483648, 4294967296, 1.5, 0x10, 1_000]; }
		function negs() { return [-0, NaN, Infinity, -1.5, -2147483648]; }
		function strs() { return ['` + long + `', '', 'é漢', 'tab	tab']; }
		function holes() { return [1, , 3]; }
		function bigs() { return [1n, 2]; }
		function nested() { return [[1, 2], [3]]; }
		function show(a) {
			var out = [];
			for (var i = 0; i < a.length; i++) {
				var v = a[i];
				out.push(!(i in a) ? 'hole' : Object.is(v, -0) ? '-0' : typeof v == 'string' ? v.length + ':' + v.slice(0, 4) : typeof v == 'object' ? '[' + show(v) + ']' : typeof v + ':' + String(v));
			}
			return out.join(',');
		}
		var n = nested(), n2 = nested();
		n[0][0] = 'w';
		[show(nums()), show(negs()), show(strs()), show(holes()), show(bigs()), show(n), show(n2), show(nested())].join(' | ')`
	const want = `number:0,number:1e+300,number:5e-324,number:2147483647,number:2147483648,number:4294967296,number:1.5,number:16,number:1000 | ` +
		`-0,number:NaN,number:Infinity,number:-1.5,number:-2147483648 | ` +
		`1200:long,0:,2:é漢,7:tab	 | number:1,hole,number:3 | bigint:1,number:2 | [1:w,number:2],[number:3] | [number:1,number:2],[number:3] | [number:1,number:2],[number:3]`
	sites := `[nums(), strs(), holes(), bigs(), nested(), nested()[0], negs()]`
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
	v, err = r.Run(compileForTest(t, sites))
	if err != nil {
		t.Fatal(err)
	}
	for i, shared := range []bool{true, true, false, false, false, true, false} {
		e, err := r.getIndexed(v, Int(i))
		if err != nil {
			t.Fatal(err)
		}
		if s, _ := sharedElemsForTest(r, e); s != shared {
			t.Errorf("site %d shared %v, want %v", i, s, shared)
		}
	}
	r.Close()
}

// TestSharedArrayLiteralRuntimes pins that a literal's shared storage and
// its count of copies are a runtime's: one compiled program run at once in
// runtimes on goroutines of their own, each writing the literal's arrays
// until the site gives sharing up, and run again, each runtime's arrays
// what its own writes made them. Run it with -race.
func TestSharedArrayLiteralRuntimes(t *testing.T) {
	t.Parallel()
	fn := compileForTest(t, `
		function lit() { return [1, 2, 3, 4]; }
		var out = [];
		for (var i = 0; i < 20; i++) {
			var a = lit();
			if (i % 2) a[i % 4] = tag + i;
			out.push(a.join());
		}
		out.join(';') + '/' + lit().join()`)
	want := func(tag string) string {
		var out []string
		for i := range 20 {
			a := []string{"1", "2", "3", "4"}
			if i%2 == 1 {
				a[i%4] = tag + strconv.Itoa(i)
			}
			out = append(out, strings.Join(a, ","))
		}
		return strings.Join(out, ";") + "/1,2,3,4"
	}
	var wg sync.WaitGroup
	errs := make(chan string, 8)
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := newTestRuntime(t, Config{})
			defer r.Close()
			tag := "r" + strconv.Itoa(g) + "-"
			r.objSetOwnRaw(r.global, r.atoms.intern("tag"), Str(r.newString(tag)), propDefault)
			for range 3 {
				v, err := r.Run(fn)
				if err != nil {
					errs <- err.Error()
					return
				}
				if got := r.strGo(v.String()); got != want(tag) {
					errs <- tag + ": " + got
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}
