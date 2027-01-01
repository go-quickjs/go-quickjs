//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITAskedObjectsOwnLayout reads, writes and adds properties of objects
// whose layout was checked before the code asked for a key in them, or read
// one by it, by a call of Go that may give the object, or its prototypes, a
// layout of its own (ssa's LayoutsOwn): each property is where it was
// found, and one added is added to the layout the object has by then. Each
// object keeps its prototype in its table until it is asked.
func TestJITAskedObjectsOwnLayout(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function mk(i) { const o = Object.create({ m() { return 'm' + i }, up: i }); o.first = { v: 'one' + i }; o.second = { v: 'two' + i }; return o }
		function inside(o, k) { return k in o }
		function at(o, k) { return o[k] }
		for (let j = 0; j < 60; j++) { const o = { ['q' + j % 7]: j }; inside(o, ['q1', 'zz', j % 5][j % 3]); at(o, ['q1', 'zz', j % 5][j % 3]) }
		function add(o, p, k) { const t = o.first; const a = inside(o, k), b = inside(o, k); o.third = 3; o.fourth = 4; return t.v + a + b + o.m() + o.up + Object.keys(o) + o.third + o.fourth }
		function write(o, p, k) { const t = o.first; const a = inside(o, k), b = inside(o, k); o.first = p.second; return t.v + a + b + o.first.v + o.m() + Object.keys(o) }
		function loop(o, p, k) { let s = ''; for (let j = 0; j < 4; j++) { s += o.first.v + inside(o, k); o.second = j; if (j === 2) o.third = j } return s + o.second + o.m() + Object.keys(o) }
		function two(o, p, k) { const t = o.first, u = p.first; const a = inside(o, k), b = inside(o, k); p.third = 1; o.third = 2; return t.v + u.v + a + b + o.m() + p.m() + o.third + p.third + Object.keys(o) + Object.keys(p) }
		function other(o, p, k) { const t = o.first, u = p.first; inside(o, k); inside(o, k); o.third = 2; p.third = 1; p.second = 7; o.second = 8; return t.v + u.v + o.m() + p.m() + o.third + p.third + o.second + p.second + Object.keys(o) + Object.keys(p) }
		function read(o, p, k) { const t = o.first; const a = at(o, k), b = at(o, k); o.third = 3; return t.v + a + b + o.m() + Object.keys(o) + at(o, 'third') }
		function proto(o, p, k) { const q = { x: 1, y: { v: 2 } }, c = Object.create(q); const t = q.y; const a = inside(c, k), b = at(c, k); q.zz = 5; q.x = 6; return '' + t.v + a + b + c.zz + c.x + inside(c, 'zz') + at(c, 'zz') + at(c, 'x') }
		function protoLoop(o, p, k) { let s = ''; const q = { x: 1, y: 2 }, c = Object.create(q); for (let j = 0; j < 4; j++) { s += q.x + (at(c, k) || 'n') + inside(c, k); if (j === 1) q.zz = 'z'; q.x = j } return s + c.zz + Object.keys(q) }
		function dropped(o, p, k) { const q = { a: 1, b: 2, x: 3 }; delete q.b; const c = Object.create(q); const t = q.x; const a = at(c, k), b = inside(c, k); q.zz = 9; return '' + t + a + b + c.zz + at(c, 'zz') + inside(c, 'zz') }
		function each(f, n, k) { let s = ''; for (let i = 0; i < n; i++) s = f(mk(i), mk(i + 1), k); return s }
	`
	for _, c := range []struct{ name, want string }{
		{"add", "one23falsefalsem2323first,second,third,fourth34"},
		{"write", "one23falsefalsetwo24m23first,second"},
		{"loop", "one23falseone23falseone23falseone23false3m23first,second,third"},
		{"two", "one23one24falsefalsem23m2421first,second,thirdfirst,second,third"},
		{"other", "one23one24m23m242187first,second,thirdfirst,second,third"},
		{"read", "one23undefinedundefinedm23first,second,third3"},
		{"proto", "2falseundefined56true56"},
		{"protoLoop", "1nfalse0nfalse1ztrue2ztruezx,y,zz"},
		{"dropped", "3undefinedfalse99true"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
			r, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, setup)
			for range 8 {
				// Compiled asking by a number, which leaves the objects'
				// layouts as they are: the additions learn those.
				run("each(" + c.name + ", 24, 7)")
			}
			for range 8 {
				run("each(" + c.name + ", 24, 'zz')")
			}
			v, err := r.Run(compileForTest(t, "each("+c.name+", 24, 'zz')"))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}
