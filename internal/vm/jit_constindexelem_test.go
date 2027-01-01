//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// constIndexElemSetup's functions read and write elements at constant indexes,
// which native code has in no register (mir's dispIndex) but where Go makes the
// store or an append does: a number's (num, of numbers alone), anything's (any)
// and an update, on arrays that have the element, a hole there or their length
// there, with room or without, on one of a literal's shared elements, on one
// with a setter up its chain, on a frozen one, and at indexes about the largest
// that is a displacement (maxTypedDisp, 134217728) and past an int32.
const constIndexElemSetup = `
	const make = {
		has: () => { const a = [0.5, 1.5]; a.push(2.5); a.push(3.5); return a },
		literal: () => [0.5, 1.5, 2.5, 3.5],
		objects: () => [{ v: 0 }, { v: 1 }, { v: 2 }, { v: 3 }],
		short: () => [0.5],
		empty: () => [],
		end: () => [0.5, 1.5],
		room: () => { const a = [0.5, 1.5]; a.push(9); a.push(9); a.push(9); a.pop(); a.pop(); a.pop(); return a },
		cut: () => { const a = [{ v: 0 }, { v: 1 }, { v: 2 }, { v: 3 }]; a.length = 2; return a },
		holes: () => { const a = new Array(4); a[0] = 0.5; return a },
		hole: () => [0.5, 1.5, , 3.5],
		frozen: () => Object.freeze([0.5, 1.5, 2.5]),
		sealed: () => Object.preventExtensions([0.5, 1.5]),
		fixed: () => Object.defineProperty([0.5, 1.5], 'length', { writable: false }),
		typed: () => new Float64Array([0.5, 1.5, 2.5]),
	}
	function numWrite(a, v) { a[0] = v; a[2] = v; a[3] = v }
	function anyWrite(a, v) { a[0] = v; a[2] = v; a[3] = v }
	function numUpdate(a, v) { a[1] += v; a[2] += v; return a[1] }
	function numRead(a) { return a[0] + a[1] }
	function anyRead(a) { return [a[0], a[2], a[3]] }
	function farWrite(a, v) { a[134217727] = v; a[134217728] = v; a[2147483648] = v }
	function farRead(a) { return [a[134217727], a[134217728], a[2147483648], a[4294967295]] }
	const show = (a) => a.length + JSON.stringify(Object.keys(a).slice(0, 8).map((k) => [k, a[k]]))
	const ops = {
		num: (a, i) => numWrite(a, i * 0.25), any: (a, i) => anyWrite(a, i & 1 ? { v: i } : 's' + i),
		update: (a, i) => numUpdate(a, i * 0.25), read: (a) => numRead(a), reads: (a) => JSON.stringify(anyRead(a)),
		farRead: (a) => String(farRead(a)), farWrite: (a, i) => { farWrite(a, i); return String(farRead(a)) },
	}
	function drive(op, kind, n) {
		let r, a
		for (let i = 0; i < n; i++) { a = make[kind](); r = ops[op](a, i) }
		return op + ' ' + kind + ' ' + r + ' ' + show(a)
	}
	const all = (n, kinds, names) => names.map((o) => kinds.map((k) => drive(o, k, n)).join('\n')).join('\n')
	const pools = (n) => Array.from({ length: n }, make.room)
	function fillNumbers(l) { for (let i = 0; i < l.length; i++) numWrite(l[i], i * 0.5); return l.length }
	function fillObjects(l, o) { for (let i = 0; i < l.length; i++) anyWrite(l[i], o); return l.length }
`

// Elements at constant indexes are read and written in native code as the
// interpreter reads and writes them, whatever the array has there.
func TestJITConstantIndexElements(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const near = `["has","literal","objects","short","empty","end","room","cut","holes","hole","frozen","sealed","fixed","typed"]`
	const ops = `["num","any","update","read","reads"]`
	var rounds []string
	for range 6 {
		rounds = append(rounds, `all(40, ["has","room"], `+ops+`)`)
	}
	for range 3 {
		rounds = append(rounds, `all(30, `+near+`, `+ops+`)`)
	}
	rounds = append(rounds, `all(20, `+near+`, ["farRead"])`, `all(3, ["has","end","empty","frozen","typed"], ["farWrite"])`,
		`(Object.defineProperty(Array.prototype, 2, { set(v) { this.hit = String(v) }, get() { return 7 }, configurable: true }), all(20, `+near+`, `+ops+`))`,
		`(delete Array.prototype[2], all(20, `+near+`, `+ops+`))`)
	jitAgreesForTest(t, constIndexElemSetup, rounds...)
}

// A store at a constant index that is the array's length appends natively
// where the array has room, the index put back in a register for it (mir's
// storeCell), as one at any other index does: Go is not called for them.
func TestJITConstantIndexAppends(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitAgreesForTest(t, constIndexElemSetup, `all(200, ["room"], ["num","any"])`,
		`Array.from({ length: 12 }, () => fillNumbers(pools(64)) + fillObjects(pools(64), { v: 1 })).join()`)
	for _, fill := range []string{"fillNumbers(l)", "fillObjects(l, { v: 1 })"} {
		if _, err := r.Run(compileForTest(t, `var l = pools(256)`)); err != nil {
			t.Fatal(err)
		}
		calls := 0
		jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
		ran := jitRanForTest(t, r)
		_, err := r.Run(compileForTest(t, fill))
		ran()
		jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = nil })
		if err != nil {
			t.Fatal(err)
		}
		// 256 arrays, two appends each.
		if calls > 32 {
			countErrorf(t, "%s called Go %d times", fill, calls)
		}
		v, err := r.Run(compileForTest(t, `l.length + ':' + show(l[255])`))
		if err != nil {
			t.Fatal(err)
		}
		want := `256:4[["0",127.5],["1",1.5],["2",127.5],["3",127.5]]`
		if fill != "fillNumbers(l)" {
			want = `256:4[["0",{"v":1}],["1",1.5],["2",{"v":1}],["3",{"v":1}]]`
		}
		if got := fmt.Sprint(r.strGo(v.String())); got != want {
			t.Errorf("%s: %s, want %s", fill, got, want)
		}
	}
}

// A peeled numeric read checks the first index. A fractional step
// still needs its own check, and an integral step can leave the array.
func TestJITLoopIndexStep(t *testing.T) {
	t.Parallel()
	const setup = `
		const a = [1, 2, 4, 8, 16, 32]
		a[-1] = 64
		a[0.5] = 128
		a[1.5] = 256
		a[2.5] = 512
		a[4294967296] = 1024
		function read(p, n) {
			let s = 0
			for (let i = 0; i < n; i++) s += a[++p]
			return s
		}
		function post(p, n) {
			let s = 0
			for (let i = 0; i < n; i++) s += a[p++]
			return s
		}
		function down(p, n) {
			let s = 0
			for (let i = 0; i < n; i++) s += a[--p]
			return s
		}
		function half(p, n) {
			let s = 0
			for (let i = 0; i < n; i++) s += a[p += 0.5]
			return s
		}
		function far(p) {
			let s = 0
			for (let i = 0; i < 2; i++) s += a[p += 4294967295]
			return s
		}
		function warm() {
			for (let i = 0; i < 1500; i++) {
				read(0, 5)
				post(0, 5)
				down(5, 5)
				half(0.5, 1)
				far(-4294967294)
			}
			return true
		}
	`
	jitAgreesForTest(t, setup, "warm()", "read(0, 5)", "down(5, 6)", "half(0.5, 4)",
		"post(0, 6)", "post(0.5, 3)", "post(-1, 2)", "post(4294967296, 2)",
		"read(-0.5, 3)", "read(NaN, 2)", "read(Infinity, 2)", "far(-4294967294)")
}
