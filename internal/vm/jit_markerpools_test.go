//go:build quickjs_jit && arm64 && !android && !ios && (darwin || linux)

package vm

import (
	"testing"
)

// A native call's marker lies right before where the call goes on wherever the
// assembler puts its pools of veneers (mir.Options' NarrowPools: here all
// through the code), in calls a callee returns to, throws past, leaves native
// code under and is linked to after it was called with no code, and in those
// whose code was invalidated meanwhile, whose return is the lazy prefix's. The
// walk of the frames a collection makes at each step of its own reads them, and
// is checked (markerCheck).
func TestJITCallMarkersAmongPools(t *testing.T) {
	t.Parallel()
	const setup = `
		const proto = { m(x) { return x + 1 } }, o = Object.create(proto), kept = [];
		function leaf(i, x) { if (i % 11 === 7) throw { at: x }; return { v: x + i } }
		function change(i) { if (i % 23 === 5) proto.m = i & 1 ? function (x) { return x + 2 } : function (x) { return x + 3 }; return [i] }
		function late(i) { return i > 40 ? { v: i } : null }
		function mid(i, x) {
			let s = '';
			try { s += leaf(i, x).v } catch (e) { s += 't' + e.at }
			s += change(i).length + o.m(i) + (late(i) || { v: 'n' }).v;
			s += leaf(i % 11 === 7 ? 1 : i, s.length).v;
			return s;
		}
		function deep(n, i) { if (n === 0) return mid(i, n); const a = [n, i], r = deep(n - 1, i); return r.length + a[0] + ':' + mid(i, a[1]) }
		function run(n) { let s = ''; for (let i = 0; i < n; i++) { s += deep(i % 6, i) + ' '; kept[i % 5] = { s } } return s }`
	want := newTestRuntime(t, Config{})
	steps := cursorHeaps["steps"]
	minors := cursorHeaps["minors"]
	var runtimes []*Runtime
	for _, c := range []testConfig{steps, minors} {
		for _, stress := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
			for _, bits := range []uint8{8, 11} {
				c := c
				c.jit.narrowPools = bits
				r := jitRuntimeForTest(t, Config{JIT: true, test: &c})
				r.jitStress = stress
				runtimes = append(runtimes, r)
			}
		}
	}
	for _, r := range append(runtimes, want) {
		if _, err := r.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	for range 4 {
		v, err := want.Run(compileForTest(t, `run(90)`))
		if err != nil {
			t.Fatal(err)
		}
		answer := want.strGo(v.String())
		for k, r := range runtimes {
			v, err := r.Run(compileForTest(t, `run(90)`))
			if err != nil {
				t.Fatalf("runtime %d: %v", k, err)
			}
			if got := r.strGo(v.String()); got != answer {
				t.Fatalf("runtime %d: %s, want %s", k, got, answer)
			}
		}
	}
	for k, r := range runtimes {
		if r.jit.compiled == 0 || r.jit.opts.NarrowPools == 0 {
			t.Errorf("runtime %d: %d compiles, reaches %d bits narrower", k, r.jit.compiled, r.jit.opts.NarrowPools)
		}
	}
}
