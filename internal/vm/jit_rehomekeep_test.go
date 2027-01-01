//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// rehomeKeepSetup's dropped makes an array by a call before its loop,
// reads it, and drops it: entered natively at its start, the call is made
// from native code, which keeps its result in a keep cell of its context.
// carried does so too, and makes in the loop's middle a result the loop
// carries to its end, whose cell may be the one the dropped result had.
// numbers passes its call's result on to another and drops it, its loop
// one of numbers alone, whose polls bring no register up to date. crowded
// drops one past the cells of 300 it keeps to its end.
var rehomeKeepSetup = `
	function dropped(n) {
		let a = big(), s = a.length, alive = 'none'
		a = null
		for (let i = 0; i < n; i++) {
			s += i
			if (i === n - 1) alive = check()
		}
		return alive + ':' + s
	}
	function carried(n) {
		let a = big(), s = a.length, r = 'none'
		a = null
		for (let i = 0; i < n; i++) {
			s += i
			if (i === n >> 1) r = tag(i)
		}
		return r + ':' + s
	}
	function numbers(n) {
		consume(big())
		let s = 0
		for (let i = 0; i < n; i++) {
			s += i
			if (i === n - 1) note()
		}
		return noted() + ':' + s
	}
	function crowded(n) {
		` + rehomeKeepLines(300, `const k%[1]d = tag(%[1]d)`) + `
		let a = big(), s = a.length, alive = 'none'
		a = null
		for (let i = 0; i < n; i++) {
			s += i
			if (i === n - 1) alive = check()
		}
		let keys = ''
		` + rehomeKeepLines(300, `keys += k%[1]d`) + `
		return alive + ':' + s + keys
	}`

// rehomeKeepLines are n lines of format, each given its number.
func rehomeKeepLines(n int, format string) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, format+"\n", i)
	}
	return b.String()
}

// rehomeKeepRuntime is a runtime that has run rehomeKeepSetup, its JIT at
// the runtime's own thresholds, polling every 64 back edges and bringing
// the frame up to date at each such poll; check runs the
// collector and says whether big's last array is still alive, note does
// the same and keeps its answer for noted, whose call it leaves to come
// after the loop. inCell counts the checks that found the array's word in a
// keep cell of the code that called them.
func rehomeKeepRuntime(t *testing.T, jit bool) (r *Runtime, inCell *int) {
	t.Helper()
	inCell = new(int)
	var made []*heapWeakObj
	var word uint64 // the last one's
	noted := "none"
	r = newTestRuntime(t, Config{JIT: jit})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	if jit {
		jitDefaultsForTest(r)
		r.jitState().stressBudget = 64
		r.jitTest.rehomeEvery = 1
	}
	r.objSetOwnRaw(r.global, r.atoms.intern("big"), Obj(r.newNativeFunc("big", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		a := rt.newArrayFrom(make([]Value, 1<<16))
		made = append(made, watchObject(rt, a))
		word = uint64(Obj(a))
		return Obj(a), nil
	})), propDefault)
	r.objSetOwnRaw(r.global, r.atoms.intern("tag"), Obj(r.newNativeFunc("tag", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return Str(rt.newString(fmt.Sprintf("tag%v", args[0].Number()))), nil
	})), propDefault)
	verdict := func() string {
		if jit && keepCellHolds(r, word) {
			*inCell++
		}
		collectApart(r)
		collectApart(r)
		if made[len(made)-1].alive() {
			return "kept"
		}
		return "collected"
	}
	r.objSetOwnRaw(r.global, r.atoms.intern("check"), Obj(r.newNativeFunc("check", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return Str(rt.newString(verdict())), nil
	})), propDefault)
	r.objSetOwnRaw(r.global, r.atoms.intern("note"), Obj(r.newNativeFunc("note", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		noted = verdict()
		return Undefined, nil
	})), propDefault)
	r.objSetOwnRaw(r.global, r.atoms.intern("noted"), Obj(r.newNativeFunc("noted", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return Str(rt.newString(noted)), nil
	})), propDefault)
	r.objSetOwnRaw(r.global, r.atoms.intern("consume"), Obj(r.newNativeFunc("consume", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return Undefined, nil
	})), propDefault)
	if _, err := r.Run(compileForTest(t, rehomeKeepSetup)); err != nil {
		t.Fatal(err)
	}
	return r, inCell
}

// keepCellHolds reports whether a keep cell of a run of native code that
// has called Go holds word.
func keepCellHolds(r *Runtime, word uint64) (found bool) {
	r.jitRegLevelTops(func(top jitRegTop) bool {
		at, ok := r.jitStackIndex(top.region)
		if !ok || top.e == nil || top.e.code == nil {
			return true
		}
		fr := top.e.code.Frame()
		for _, v := range r.stack[at+int(fr.KeepBase) : at+int(fr.RecordsBase)] {
			found = found || uint64(v) == word
		}
		return !found
	})
	return found
}

// A keep cell that holds no live value's word keeps nothing alive: the
// result of a call native code made before a loop, dropped once read, had
// stayed in its keep cell -- the call's cell, which native code writes and
// nothing clears -- for as long as the loop ran natively. The map of the
// call a collection runs at names the cells that hold live words, and the
// collection empties the others (walkActiveStack). Here
// big's array, its result, is collected by the loop's end at every call
// that enters the code at its start, with the JIT as without it; so too
// where the loop has only numbers -- big's array, passed to consume and
// dropped, had stayed in big's call's cell to the loop's end -- and where
// its cell is past 300 others the loop keeps. The checks find the array's
// word in a keep cell before they collect, or the test would see none.
// Each answer is the interpreter's, the collector idle and marking.
func TestJITRehomeEmptiesDeadKeepCells(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		name := "plain"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			testRehomeEmptiesDeadKeepCells(t)
		})
	}
}

func testRehomeEmptiesDeadKeepCells(t *testing.T) {
	want, _ := rehomeKeepRuntime(t, false)
	r, inCell := rehomeKeepRuntime(t, true)
	for _, fn := range []string{"dropped", "numbers", "crowded"} {
		src := `''+` + fn + `(200000)`
		wv, err := want.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if got := want.strGo(wv.String()); got[:9] != "collected" {
			t.Fatalf("%s, interpreter: %s", fn, got)
		}
		*inCell = 0
		for i := range 4 {
			gv, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := r.strGo(gv.String()), want.strGo(wv.String()); i > 0 && got != want {
				t.Errorf("%s, call %d: got %s, interpreter %s", fn, i, got, want)
			}
		}
		if e := jitRegLifeForTest(r, fn); e == nil || e.starts == 0 {
			t.Fatalf("%s's code was never entered at its start: %+v", fn, e)
		}
		if *inCell == 0 {
			// Under GC stress check's own call has collected before it looks.
			countErrorf(t, "%s: no check found big's array in a keep cell: the test sees none", fn)
		}
	}
	// A result the loop carries past the polls after it is made, in a cell
	// the dropped result may have had, is never emptied: read after the
	// loop, it is the interpreter's.
	const csrc = `''+carried(200000)`
	cw, err := want.Run(compileForTest(t, csrc))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		cv, err := r.Run(compileForTest(t, csrc))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := r.strGo(cv.String()), want.strGo(cw.String()); got != want {
			t.Errorf("carried, call %d: got %s, interpreter %s", i, got, want)
		}
	}
}
