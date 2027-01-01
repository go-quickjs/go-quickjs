package vm

import "testing"

// shift and unshift on a dense array move its elements in one copy
// (shiftDense, unshiftDense), and the spec's algorithms, written out below
// with nothing but property reads, writes and deletions, answer every case
// the same: the value returned, the array after, holes as holes, its
// length -- for receivers the copy may be used for and those it may not,
// which the protocol shifts: a frozen, sealed or unextensible array, a
// length not writable, indices inherited, a subclass.
func TestShiftUnshiftDenseMatchesSpec(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		function set(o, k, v) { if (!Reflect.set(o, k, v)) throw new TypeError('set ' + k) }
		function del(o, k) { if (!Reflect.deleteProperty(o, k)) throw new TypeError('delete ' + k) }
		function shift(o) {
			const len = o.length
			if (len === 0) { set(o, 'length', 0); return undefined }
			const first = o[0]
			for (let k = 1; k < len; k++) {
				if (k in o) set(o, k - 1, o[k]); else del(o, k - 1)
			}
			del(o, len - 1)
			set(o, 'length', len - 1)
			return first
		}
		function unshift(o, ...items) {
			const len = o.length, n = items.length
			if (n > 0) {
				for (let k = len; k > 0; k--) {
					if (k - 1 in o) set(o, k + n - 1, o[k - 1]); else del(o, k + n - 1)
				}
				for (let j = 0; j < n; j++) set(o, j, items[j])
			}
			set(o, 'length', len + n)
			return len + n
		}
		function show(a) {
			let s = '[' + a.length + ':'
			for (let i = 0; i < a.length; i++) s += (i in a ? String(a[i]) : '_') + ','
			return s + ']'
		}
		const outcome = (f, a) => { let s; try { s = String(f()) } catch (e) { s = 'threw ' + e.constructor.name } return s + show(a) }
		const bad = []
		const check = (name, mk, args) => {
			for (const op of ['shift', 'unshift']) {
				const a = mk(), b = mk()
				const g = outcome(() => Array.prototype[op].apply(a, args), a)
				const w = outcome(() => (op === 'shift' ? shift : unshift)(b, ...args), b)
				if (g !== w) bad.push(name + ' ' + op + ' ' + JSON.stringify(args) + ': ' + g + ' want ' + w)
			}
		}
		const make = () => { const a = [1, 2, , 4, 5, , 7]; a[7] = 8; return a }
		const makers = {
			dense: make,
			holeFirst: () => [, 2, 3],
			holeLast: () => [1, 2, ,],
			one: () => [1],
			empty: () => [],
			literal: () => [1, 2, 3],
			unextensible: () => Object.preventExtensions(make()),
			sealed: () => Object.seal(make()),
			frozen: () => Object.freeze(make()),
			lengthFixed: () => Object.defineProperty(make(), 'length', { writable: false }),
			subclass: () => { class Sub extends Array {} return Sub.from(make()) },
		}
		for (const [name, mk] of Object.entries(makers))
			for (const args of [[], ['x'], ['x', 'y', 'z']]) check(name, mk, args)
		Array.prototype[2] = 'inherited'
		Array.prototype[6] = 'inherited6'
		check('inherited', make, ['x'])
		check('inheritedHoleFirst', () => [, 2, 3], [])
		delete Array.prototype[2]
		delete Array.prototype[6]
		Object.prototype[0] = 'objproto'
		check('objectProto', () => [, 2, 3], ['x'])
		delete Object.prototype[0]
		check('restored', make, ['x'])
		// An array literal's elements are shared by every array it makes
		// until one is written: a shift or an unshift writes its own copy.
		const lit = () => [1, 2, 3]
		const a = lit()
		a.shift()
		const b = lit()
		b.unshift(0)
		const c = lit()
		if (show(a) + show(b) + show(c) !== '[2:2,3,][4:0,1,2,3,][3:1,2,3,]')
			bad.push('literal shared: ' + show(a) + show(b) + show(c))
		// A queue: what shift returns comes in the order push put it.
		const q = []
		let got = ''
		for (let i = 0; i < 100; i++) { q.push(i, i + 1000); got += q.shift() + ',' }
		let want = ''
		const all = []
		for (let i = 0; i < 100; i++) all.push(i, i + 1000)
		for (let i = 0; i < 100; i++) want += all[i] + ','
		if (got !== want || q.length !== 100 || q[0] !== all[100]) bad.push('queue: ' + got)
		bad.join('\n')`))
	if err != nil {
		t.Fatal(err)
	}
	if s := r.strGo(v.String()); s != "" {
		t.Fatalf("shift or unshift differs from the spec's:\n%s", s)
	}
}

// shiftDense and unshiftDense take a plain dense array, and decline every
// receiver the spec's steps could tell apart from a move of its elements.
func TestShiftUnshiftDenseTakes(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for _, c := range []struct {
		src  string
		want bool
	}{
		{`[1, 2, , 4]`, true},
		{`[, 2]`, true},
		{`(() => { class S extends Array {} return S.from([1, 2, 3]) })()`, false},
		{`Object.freeze([1, 2, 3])`, false},
		{`Object.seal([1, 2, 3])`, false},
		{`Object.preventExtensions([1, 2, 3])`, false},
		{`Object.defineProperty([1, 2, 3], 'length', { writable: false })`, false},
		{`({ length: 2, 0: 1, 1: 2 })`, false},
	} {
		for _, unshift := range []bool{false, true} {
			v, err := r.Run(compileForTest(t, c.src))
			if err != nil {
				t.Fatal(err)
			}
			var ok bool
			if unshift {
				_, ok, _ = r.unshiftDense(v, []Value{Int(0)})
			} else {
				_, ok, _ = r.shiftDense(v)
			}
			if ok != c.want {
				t.Errorf("%s: unshift %v: taken %v, want %v", c.src, unshift, ok, c.want)
			}
		}
	}
	v, err := r.Run(compileForTest(t, `Array.prototype[5] = 1; [1, 2, 3]`))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := r.shiftDense(v); ok {
		t.Errorf("shiftDense took an array with an inherited index")
	}
	if _, ok, _ := r.unshiftDense(v, []Value{Int(0)}); ok {
		t.Errorf("unshiftDense took an array with an inherited index")
	}
}
