//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// new Array()'s pool learns the room its arrays are made with from the
// largest lengths its last filling's arrays came to (jitLearnArrayRoom): a
// site whose arrays take two elements, a few of them many more, is filled
// with arrays of room 2, 96 bytes where room 4 was 128; one site's arrays
// of six, room 6. An array pushed past its learned room grows as any
// array does: each answer is the interpreter's, the collector idle and
// while it marks.
func TestJITNewArrayRoomLearned(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		function two(k, every) {
			let s = 0, last = '';
			for (let i = 0; i < k; i++) {
				const a = new Array();
				a.push(i); a.push(-i);
				if (i % every === 0) for (let j = 0; j < 5; j++) a.push(j * i);
				s += a.length + a[a.length - 1];
				last = a.join();
			}
			return s + ' ' + last;
		}
		function six(k) {
			let s = 0;
			for (let i = 0; i < k; i++) {
				const a = new Array();
				for (let j = 0; j < 6; j++) a.push(i + j);
				s += a.length + a[5];
			}
			return s;
		}
		function keep(k) { const a = new Array(); a.push(k); a.push(k + 1); return a }
		function keeps(k) { let a; for (let i = 0; i < k; i++) a = keep(i); return a }`
	rounds := []string{`two(600, 1000)`, `two(600, 1000)`, `two(600, 1000)`, `String(six(600))`, `String(six(600))`,
		`two(600, 3)`, `two(600, 1)`, `two(600, 1000)`}
	for _, marking := range []bool{false, true} {
		if marking {
			jitMarkingForTest(t)
		}
		want := newTestRuntime(t, Config{})
		r := jitRuntimeForTest(t, Config{JIT: true})
		for _, rt := range []*Runtime{want, r} {
			if _, err := rt.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range rounds {
			wv, err := want.Run(compileForTest(t, c))
			if err != nil {
				t.Fatal(err)
			}
			gv, err := r.Run(compileForTest(t, c))
			if err != nil {
				t.Fatalf("marking %v, %s: %v", marking, c, err)
			}
			if got, w := r.strGo(gv.String()), want.strGo(wv.String()); got != w {
				t.Fatalf("marking %v, %s: got %s, interpreter %s", marking, c, got, w)
			}
		}
		want.Close()
		want.ReleaseClosed()
		room := func(name string) int {
			t.Helper()
			cv, ok := jitViewForTest(r, jitClosureOfForTest(t, r, name))
			if !ok {
				countSkipf(t, "marking %v: %s was not compiled", marking, name)
			}
			for _, x := range jitTargets(cv.e) {
				if x.obj.is(r.proto.arrayCtor) && x.pool != nil && x.pool.Room == 0 {
					return jitArrayRoomOf((*jitPoolSource)(x.pool.Source))
				}
			}
			t.Fatalf("marking %v: no pool of new Array() in %s", marking, name)
			return -1
		}
		// two's arrays of two elements but one in 1,000 at first, then
		// one in three, then each of seven: room 2 learned, then 8, the
		// least that holds the samples' seven, at once, and 2 again once
		// two fillings agree.
		if got := room("two"); got != 2 {
			countErrorf(t, "marking %v: two's arrays made with room %d, want 2", marking, got)
		}
		if got := room("six"); got != 6 {
			countErrorf(t, "marking %v: six's arrays made with room %d, want 6", marking, got)
		}
		// An array the pool made, natively, of the room learned.
		for range 3 {
			if _, err := r.Run(compileForTest(t, `keeps(10 * `+itoaForTest(abi.PoolCapacity)+`)`)); err != nil {
				t.Fatal(err)
			}
		}
		v, err := r.Run(compileForTest(t, `keeps(100)`))
		if err != nil || !v.IsObject() {
			t.Fatal(v, err)
		}
		if e := r.objElemsRoom(v.Object()); len(e) != 2 || e[0].Number() != 99 || e[1].Number() != 100 {
			t.Errorf("marking %v: keeps(100) = %v, cap %d; want [99, 100] of room 2", marking, e, cap(e))
		} else if cap(e) != 2 {
			countErrorf(t, "marking %v: keeps(100) = %v, cap %d; want [99, 100] of room 2", marking, e, cap(e))
		}
	}
}
