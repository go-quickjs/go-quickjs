package vm

import (
	"context"
	"fmt"
	"testing"
)

// An array new Array(n) makes up to 2**16 long, and one whose length is
// at most doubled, keeps dense storage, holes and all: sparse, every
// element written to it after was a property (setArrayLength, the Array
// constructor). A longer one, or one lengthened past twice its elements,
// is sparse as before.
func TestArraysStayDense(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	for _, c := range []struct {
		src    string
		sparse bool
	}{
		{`new Array(5000)`, false},
		{`Array(65536)`, false},
		{`new Array(65537)`, true},
		{`const a = []; for (let i = 0; i < 2000; i++) a.push(i); a.length = 4000; a`, false},
		{`const a = []; for (let i = 0; i < 2000; i++) a.push(i); a.length = 4001; a`, true},
		{`const a = [1, 2]; a.length = 1026; a`, false},
		{`const a = [1, 2]; a.length = 1027; a`, true},
		// A vector growing as AWFY's does: copied, doubled, filled.
		{`let s = Array.from({length: 1500}, (_, i) => i); for (let k = 0; k < 3; k++) { s = s.slice(); const n = s.length; s.length = 2 * n; for (let i = n; i < 2 * n; i++) s[i] = i } s`, false},
	} {
		v, err := r.Run(compileForTest(t, "{"+c.src+"}"))
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		o := v.Object()
		if sparse := r.objFlags(o)&objHasSparseElements != 0; sparse != c.sparse {
			t.Errorf("%s: sparse %v, want %v (%d elements, length %d)", c.src, sparse, c.sparse, len(r.objElems(o)), r.objArrayLength(o))
		}
	}
}

// Array.prototype.fill of a dense array, of one sparse for its length
// alone, and of one filled in parts, whose end comes before its start too:
// each answer Node's, and the array dense once it is filled to its length.
func TestArrayFillStorage(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	for _, c := range []struct {
		src, want string
		sparse    bool
	}{
		{`var a = new Array(5000); a.fill(7); a`, `5000 5000 7 7`, false},
		{`var a = new Array(100000); a.fill(7); a`, `100000 100000 7 7`, false},
		{`var a = new Array(100000); a.fill(7, 0, 3); a`, `100000 3 7 undefined`, true},
		{`var a = new Array(100000); a.fill(7, 0, 3); a.fill(8, 3, 1); a`, `100000 3 7 undefined`, true},
		{`var a = new Array(100000); a.fill(7, 0, 3); a.fill(8, 3, 3); a`, `100000 3 7 undefined`, true},
		{`var a = new Array(100000); a.fill(7, 0, 3); a.fill(8, 1); a`, `100000 100000 7 8`, false},
		{`var a = new Array(100000); a.fill("s", 99999); a`, `100000 1 undefined s`, true},
		{`var a = [1, 2, 3, 4, 5]; a.fill(0, -3, -1); a`, `5 5 1 5`, false},
		{`var a = [1, 2, 3]; a.fill(9, 2, 1); a`, `3 3 1 3`, false},
		{`var a = [1, 2, 3, 4]; a.fill(9, 0, {valueOf() { a.length = 2; return 4 }}); a`, `4 4 9 9`, false},
	} {
		v, err := r.Run(compileForTest(t, c.src))
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if sparse := r.objFlags(v.Object())&objHasSparseElements != 0; sparse != c.sparse {
			t.Errorf("%s: sparse %v, want %v", c.src, sparse, c.sparse)
		}
		v, err = r.Run(compileForTest(t, `[a.length, Object.keys(a).length, String(a[0]), String(a[a.length - 1])].join(" ")`))
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		if got := r.strGo(v.String()); got != c.want {
			t.Errorf("%s: %s, want %s", c.src, got, c.want)
		}
	}
}

// A fill counts each element towards the next check for an interrupt,
// writes as many at once as are left to it, and returns where it stopped:
// at a check every interruptCheckInterval elements, whatever the array's
// length, in its storage as past it.
func TestArrayFillPolls(t *testing.T) {
	t.Parallel()
	for _, n := range []int64{5000, 100000} {
		r := newTestRuntime(t, Config{})
		v, err := r.Run(compileForTest(t, fmt.Sprintf("new Array(%d)", n)))
		if err != nil {
			t.Fatal(err)
		}
		o := v.Object()
		at := func(i int64) Value {
			if i < int64(len(r.objElems(o))) {
				return r.objElems(o)[i]
			}
			return elemHole
		}
		r.interruptCounter = 10
		if start, err := r.fillArray(o, 0, 25, Float(1)); start != 25 || err != nil || at(24).Number() != 1 || !isHole(at(25)) {
			t.Errorf("new Array(%d): a fill of 25 stopped at %d, %v", n, start, err)
		}
		if want := interruptCheckInterval - 15; r.interruptCounter != want {
			countErrorf(t, "new Array(%d): %d left to the next check, want %d", n, r.interruptCounter, want)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r.SetContext(ctx)
		r.interruptCounter = 10
		if start, err := r.fillArray(o, 25, n, Float(2)); start <= 25 || err == nil || at(start-1).Number() != 2 || !isHole(at(start)) {
			t.Errorf("new Array(%d): a stopped fill from 25 is at %d, %v, want 35", n, start, err)
		} else if start != 35 {
			countErrorf(t, "new Array(%d): a stopped fill from 25 is at %d, %v, want 35", n, start, err)
		}
		r.Close()
		r.ReleaseClosed()
	}
}
