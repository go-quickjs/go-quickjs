package vm

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// layoutPrograms each say how to build an object of keep's, by the names it has.
var layoutPrograms = []struct{ name, build string }{
	{"a name each", `keep.push({ ["k" + i]: i })`},
	{"ten names each", `const o = {}; for (let k = 0; k < 10; k++) o["k" + i + "_" + k] = 1; keep.push(o)`},
	{"thirty names each", `const o = {}; for (let k = 0; k < 30; k++) o["k" + i + "_" + k] = 1; keep.push(o)`},
	{"a symbol each", `keep.push({ [Symbol("s" + i)]: i })`},
	{"classes", `keep.push(class { ["m" + i]() { return i } })`},
}

// TestMemoryLimitCountsLayouts: the limit is on the layouts of a script's
// objects too.
func TestMemoryLimitCountsLayouts(t *testing.T) {
	// Serial: measures Go's heap.
	const limit = 16 << 20
	most := int64(limit * 7 / 4)
	if !allocsOrdinary() {
		most = limit * 2 // the address sanitizer has room about each of what is allocated
	}
	for _, c := range layoutPrograms {
		r := newTestRuntime(t, Config{MemoryLimit: limit, JIT: jitBuilt})
		if _, err := r.Run(compileForTest(t, `var keep = []`)); err != nil {
			t.Fatal(err)
		}
		at := liveBytes(r)
		_, err := r.Run(compileForTest(t, `for (let i = 0; ; i++) { `+c.build+` }`))
		if !errors.Is(err, ErrMemoryLimit) {
			t.Fatalf("%s: %v, want %v", c.name, err, ErrMemoryLimit)
		}
		held := liveBytes(r) - at
		t.Logf("%s: %.1f MB held", c.name, float64(held)/(1<<20))
		if held > most {
			t.Errorf("%s: %d bytes held where a limit of %d stopped the script", c.name, held, limit)
		}
		r.Close()
	}
}

// TestMemoryMeterCountsLayoutsByTheirObjects: the count of what a script holds
// is the same before a major collection finds layouts dead and after, has no
// layout of an object that is gone, and has one that objects share once.
func TestMemoryMeterCountsLayoutsByTheirObjects(t *testing.T) {
	t.Parallel()
	for _, c := range layoutPrograms {
		r := newTestRuntime(t, Config{MemoryLimit: 1 << 40})
		if _, err := r.Run(compileForTest(t, `var keep = []; for (let i = 0; i < 500; i++) { `+c.build+`; const gone = {}; gone["gone" + i] = i }`)); err != nil {
			t.Fatal(err)
		}
		r.meter.walk(r)
		before := len(r.meter.seenLayouts.refs())
		r.heap.CollectMajor()
		if made := r.shapes.stats.Made; r.shapes.count > made-400 {
			t.Fatalf("%s: %d layouts of %d are left by a collection; want those of 500 objects gone", c.name, r.shapes.count, made)
		}
		r.meter.walk(r)
		if after := len(r.meter.seenLayouts.refs()); after != before {
			t.Errorf("%s: %d layouts counted, and %d after a major collection", c.name, before, after)
		}
	}

	r := newTestRuntime(t, Config{MemoryLimit: 1 << 40})
	counted := func(src string) int {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		r.meter.walk(r)
		return len(r.meter.seenLayouts.refs())
	}
	at := counted(`var keep = new Array(8).fill(0), names = Array.from({ length: 10 }, (_, i) => "n" + i)
		function make(n) { const o = {}; for (let i = 0; i < n; i++) o[names[i]] = i; return o }`)
	if n := counted(`make(10); 0`); n != at {
		t.Errorf("an object made and dropped: %d of its layouts counted, want none", n-at)
	}
	if n := counted(`keep[0] = make(10); 0`); n != at+10 {
		t.Errorf("an object of ten names: %d layouts counted, want 10", n-at)
	}
	if n := counted(`keep[1] = make(10); keep[2] = make(10); 0`); n != at+10 {
		t.Errorf("three objects of the same ten names: %d layouts counted, want 10", n-at)
	}
}

// TestMemoryMeterCountsLayoutsAlikeInEachTier: what is counted for the layouts
// of the same objects, with the arrays and the indexes of their keys, does not
// depend on the JIT.
func TestMemoryMeterCountsLayoutsAlikeInEachTier(t *testing.T) {
	t.Parallel()
	if !jitBuilt {
		t.Skip("no JIT in this build")
	}
	// 20 functions, each of which gives an object 20 names in an order of its own.
	var src strings.Builder
	src.WriteString("var kept = [], make = [];")
	for i := range 20 {
		fmt.Fprintf(&src, "make[%d] = function (x) { const o = {};", i)
		for k := range 20 {
			fmt.Fprintf(&src, " o.n%d = x;", (i+k*(i+1))%23)
		}
		src.WriteString(" return o };")
	}
	src.WriteString("function round() { for (let i = 0; i < 20; i++) kept[i] = make[i](i) }")
	var want [2]int64
	for _, jit := range []bool{false, true} {
		r := newTestRuntime(t, Config{MemoryLimit: 1 << 40, JIT: jit})
		stressRun(t, r, src.String())
		var got [2]int64
		for i, rounds := range []int{1, 60} {
			stressRun(t, r, fmt.Sprintf("for (let i = 0; i < %d; i++) round(); 0", rounds))
			kept, err := r.Run(compileForTest(t, "kept"))
			if err != nil {
				t.Fatal(err)
			}
			m := &memoryMeter{rt: r}
			for _, v := range r.objElems(kept.Object()) {
				m.layouts(r.objShape(v.Object()))
			}
			got[i] = m.total
		}
		if !jit {
			want = got
		}
		t.Logf("JIT %v: %d bytes", jit, got)
		if got != want || got[0] < 20*10*int64(shapeBytes) {
			t.Errorf("JIT %v: %d bytes of layouts after 1 and 61 rounds, %d without the JIT", jit, got, want)
		}
	}
}

// TestMemoryMeterCountsALayoutsPrototype: a constructor keeps the layout its
// last objects started from, and with it their prototype, after it is given
// another.
func TestMemoryMeterCountsALayoutsPrototype(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{MemoryLimit: 1 << 40})
	at := r.meter.walk(r)
	stressRun(t, r, `function F() { this.a = 1 }
		F.prototype = { text: "x".repeat(1e6) }
		var gone = new WeakRef(F.prototype)
		for (let i = 0; i < 20; i++) new F
		F.prototype = {}; 0`)
	r.heap.CollectMajor()
	counted := r.meter.walk(r) - at
	if s := stressRun(t, r, `gone.deref() ? "alive" : "gone"`); s != "alive" || counted < 1e6 {
		t.Errorf("the prototype is %s, want it alive, and %d bytes are counted", s, counted)
	}
}
