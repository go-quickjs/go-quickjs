package quickjs_test

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// TestMemoryLimit pins that WithMemoryLimit stops a script that holds more
// than it allows, however it gets there, and that the script cannot catch it
// and carry on (KI-02).
func TestMemoryLimit(t *testing.T) {
	t.Parallel()
	const limit = 16 << 20
	for name, src := range map[string]string{
		"many strings":      `let a = []; for (let i = 0; i < 200; i++) a.push("x".repeat(1 << 20) + i); a.length`,
		"many objects":      `let a = []; for (let i = 0; i < 2e6; i++) a.push({i}); a.length`,
		"a buffer":          `new ArrayBuffer(200 * 1024 * 1024).byteLength`,
		"a typed array":     `new Float64Array(30 * 1024 * 1024).length`,
		"a wide string":     `"一".repeat(2 ** 27).length`,
		"ropes written out": `let a = []; for (let i = 0; i < 100; i++) { const s = "x".repeat(5e5) + i + "y".repeat(5e5); s.charCodeAt(500003); a.push(s) } a.length`,
		"wrapped symbols":   `let a = []; for (let i = 0; i < 100; i++) a.push(Object(Symbol("x".repeat(1e6) + i))); a.length`,
		"a doubled rope":    `let s = "ab".repeat(100); for (let i = 0; i < 30; i++) s += s; s.indexOf("zz")`,
		"concat":            `let s = "ab".repeat(100); for (let i = 0; i < 30; i++) s = s.concat(s); s.indexOf("zz")`,
		"padding":           `"x".padStart(2 ** 26).length`,
		"a shared buffer":   `new SharedArrayBuffer(200 * 1024 * 1024).byteLength`,
		"caught":            `try { new ArrayBuffer(200 * 1024 * 1024) } catch (e) { "caught" }`,
		"arrays":            `let a = []; for (let i = 0; i < 1e5; i++) a.push(new Array(100).fill(i)); a.length`,
		// A BigInt result is reserved before it is computed, which for
		// these would take minutes past the limit (a fuzzer's program).
		"a squared BigInt": `let x = 5n; for (let i = 0; i < 40; i++) x = -x * x; x > 0n`,
		"a BigInt power":   `3n ** 400000000n > 0n`,
		"a shifted BigInt": `(1n << 800000000n) > 0n`,
	} {
		rt := quickjs.New(quickjs.WithMemoryLimit(limit))
		v, err := rt.Eval(src)
		if !errors.Is(err, quickjs.ErrMemoryLimit) {
			t.Errorf("%s: = %v, %v, want ErrMemoryLimit", name, v, err)
		}
		rt.Close()
	}
}

// TestMemoryLimitDoubling pins that the limit stops a value grown by
// doubling it in a short loop, by each way the engine can write out as much
// as an operation's inputs hold at once. Twenty-two turns are far too few
// for the interrupt check to measure the heap, so each of these is stopped
// by what the operation charges as it makes its result; the loop is short
// enough that one which is not stops at a few hundred megabytes, not at the
// machine's memory.
func TestMemoryLimitDoubling(t *testing.T) {
	t.Parallel()
	// 0.8 GB at its peak on a 32-bit platform.
	heavy(t)
	const limit = 16 << 20
	loop := func(init, step, out string) string {
		return fmt.Sprintf(`function f() { %s; for (var i = 0; i < 22; i++) { %s } return %s } f().length`, init, step, out)
	}
	str := `var s = "ab".repeat(10)`
	arr := `var a = [1, 2, 3, 4]`
	for name, src := range map[string]string{
		"s += s":              loop(str, `s += s`, "s"),
		"o.s += o.s":          loop(`var o = {s: "ab".repeat(10)}`, `o.s += o.s`, "o.s"),
		"a[0] += a[0]":        loop(`var a = ["ab".repeat(10)]`, `a[0] += a[0]`, "a[0]"),
		"a template":          loop(str, "s = `${s}${s}`", "s"),
		"join":                loop(str, `s = [s, s].join("")`, "s"),
		"JSON.stringify":      loop(str, `s = JSON.stringify([s, s])`, "s"),
		"replaceAll":          loop(str, `s = s.replaceAll("a", "aa")`, "s"),
		"padEnd":              loop(str, `s = s.padEnd(s.length * 2, s)`, "s"),
		"an array's concat":   loop(arr, `a = a.concat(a)`, "a"),
		"an array spread":     loop(arr, `a = [...a, ...a]`, "a"),
		"a spread call":       loop(arr, `a.push(...a)`, "a"),
		"flat":                loop(arr, `a = [a, a].flat()`, "a"),
		"Array.from a length": `Array.from({length: 2e7}).length`,
		"fill":                `new Array(2e7).fill(0).length`,
		"a string's spread":   `[..."x".repeat(2e7)].length`,
	} {
		rt := quickjs.New(quickjs.WithMemoryLimit(limit))
		v, err := rt.Eval(src)
		if !errors.Is(err, quickjs.ErrMemoryLimit) {
			t.Errorf("%s: = %v, %v, want ErrMemoryLimit", name, v, err)
		}
		rt.Close()
	}
}

// TestMemoryLimitBeforeTheElements pins that a built-in writing as many
// elements as a length the script gave -- Array.from of an array-like,
// fill, the change-by-copy methods -- is stopped before it writes them,
// and Array.from of an iterator as its result grows, not once its result
// is made. Under a 16 MB limit each of these had allocated 300 MB to 1.7
// GB of elements before it was stopped, Array.from({length: 2e8}) 12.8
// GB, and windows/386, whose process has 2 GB of address space, ran out
// of memory in TestMemoryLimitDoubling.
//
// It is not parallel: what it measures is the process's allocations, which
// a test running beside it would add to. They are held to eight times the
// limit: an array grown to the limit element by element allocates about
// five times it on the way, each larger block copied from the last.
func TestMemoryLimitBeforeTheElements(t *testing.T) {
	const limit = 16 << 20
	for name, src := range map[string]string{
		"Array.from a length":    `Array.from({length: 2e7}).length`,
		"Array.from mapped":      `Array.from({length: 2e7}, () => 1).length`,
		"Array.from an iterator": `Array.from(Array(2e7).keys()).length`,
		"Array.from a generator": `Array.from(function* () { for (let i = 0; i < 2e7; i++) yield 1 }()).length`,
		"fill":                   `new Array(2e7).fill(0).length`,
		"toReversed":             `Array.prototype.toReversed.call({length: 2e7}).length`,
		"toSorted":               `Array.prototype.toSorted.call({length: 2e7}).length`,
		"toSpliced":              `Array.prototype.toSpliced.call({length: 2e7}).length`,
		"with":                   `Array.prototype.with.call({length: 2e7}, 0, 1).length`,
		"an array's toReversed":  `Array(2e7).toReversed().length`,
		"past what an int holds": `Array.from.call(function () {}, {length: 2 ** 40}).length`,
	} {
		rt := quickjs.New(quickjs.WithMemoryLimit(limit))
		before := hostaccess.Made(rt)
		v, err := rt.Eval(src)
		after := hostaccess.Made(rt)
		rt.Close()
		if !errors.Is(err, quickjs.ErrMemoryLimit) {
			t.Errorf("%s: = %v, %v, want ErrMemoryLimit", name, v, err)
		}
		if n := after - before; n > 8*limit {
			countErrorf(t, "%s: %d MB allocated under a limit of %d MB", name, n>>20, limit>>20)
		}
	}
}

// TestMemoryLimitCountsRegExpStacks pins that the limit sees what the
// regular expressions a script keeps hold of their matches: the stacks a
// match leaves as large as it grew them, over an ASCII subject's bytes and
// by native code as over code units (KI-84). Each pattern here keeps about
// half a megabyte; uncounted over an ASCII subject, 500 of them took a
// process past a 32 MB limit to 287 MB, with no ErrMemoryLimit. The inner
// loop is there for the interrupt check, which measures the heap every few
// thousand back edges.
func TestMemoryLimitCountsRegExpStacks(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		for name, subject := range map[string]string{
			"ascii": `"ab".repeat(2000) + "c"`,
			"wide":  `"ab".repeat(2000) + "Āc"`,
		} {
			opts := []quickjs.Option{quickjs.WithMemoryLimit(16 << 20)}
			if jit {
				opts = append(opts, quickjs.WithJIT())
			}
			rt := quickjs.New(opts...)
			v, err := rt.Eval(`var keep = [], s = ` + subject + `;
				for (var i = 0; i < 500; i++) {
					var r = /(a|b)*Ā?c/; r.test(s); keep.push(r)
					for (var j = 0; j < 100; j++);
				}
				keep.length`)
			if !errors.Is(err, quickjs.ErrMemoryLimit) {
				t.Errorf("%s, jit %v: = %v, %v, want ErrMemoryLimit", name, jit, v, err)
			}
			rt.Close()
		}
	}
}

// TestMemoryLimitResultsCountedOnce pins that what a built-in returns is not
// held against the limit twice when the script already holds it -- the array
// sort returns, a string returned unchanged -- nor what it lets go of: a
// script using about half its limit, over and over, runs to its end.
func TestMemoryLimitResultsCountedOnce(t *testing.T) {
	t.Parallel()
	// About 6 MB held, and at most about 3 MB more made at once.
	const src = `
		let a = new Array(2e5).fill(1), s = "x".repeat(3e6), n = 0;
		for (let i = 0; i < 40; i++) {
			n += a.sort().length + s.trim().length + s.toString().length;
			n += a.slice().length + [s, "y"].join("").length + [...a].length;
			n += JSON.stringify(a).length;
		}
		n`
	free := quickjs.New()
	want, err := free.Eval(src)
	free.Close()
	if err != nil {
		t.Fatal(err)
	}
	rt := quickjs.New(quickjs.WithMemoryLimit(16 << 20))
	defer rt.Close()
	if v, err := rt.Eval(src); err != nil || v.Float() != want.Float() {
		t.Errorf("= %v, %v, want %v", v, err, want)
	}
}

// TestMemoryLimitCountsWhatIsHeld pins that the limit is on what a script
// holds, not on what it has allocated: memory it lets go of is not counted,
// and a script that allocates far more than its limit over its life, a
// little at a time, runs to its end.
func TestMemoryLimitCountsWhatIsHeld(t *testing.T) {
	t.Parallel()
	rt := quickjs.New(quickjs.WithMemoryLimit(16 << 20))
	defer rt.Close()
	v, err := rt.Eval(`
		let total = 0;
		for (let round = 0; round < 20; round++) {
			let a = [];
			for (let i = 0; i < 1000; i++) a.push("y".repeat(10000) + i);
			total += a.length;
		}
		let s = 0;
		for (let i = 0; i < 1e6; i++) { let o = {i, a: [1, 2, 3]}; s += o.a.length }
		total + s`)
	if err != nil || v.Int() != 20000+3e6 {
		t.Fatalf("= %v, %v", v, err)
	}
	// The same runtime is still usable, and the limit still holds.
	if _, err := rt.Eval(`new ArrayBuffer(64 << 20)`); !errors.Is(err, quickjs.ErrMemoryLimit) {
		t.Errorf("a buffer over the limit: %v", err)
	}
	if v, err := rt.Eval(`new ArrayBuffer(1 << 20).byteLength`); err != nil || v.Int() != 1<<20 {
		t.Errorf("a buffer within it: %v, %v", v, err)
	}
}

// TestNoMemoryLimit pins that a runtime without a limit is not measured.
func TestNoMemoryLimit(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if v, err := rt.Eval(`new ArrayBuffer(64 << 20).byteLength`); err != nil || v.Int() != 64<<20 {
		t.Errorf("= %v, %v", v, err)
	}
}

// TestReserveMemory pins what a host that asks for room is told, and what becomes
// of the script it asks for.
func TestReserveMemory(t *testing.T) {
	t.Parallel()
	const limit = 16 << 20
	rt := quickjs.New(quickjs.WithMemoryLimit(limit))
	defer rt.Close()
	var got []error
	if err := rt.Set("reserve", func(n float64) {
		got = append(got, rt.ReserveMemory(int64(n))) // and says nothing of it
	}); err != nil {
		t.Fatal(err)
	}
	if err := rt.Set("caught", false); err != nil {
		t.Fatal(err)
	}

	// More than there is stops the script, whatever the function returns, and
	// the script cannot catch it.
	for _, n := range []string{"2 ** 25", "2 ** 52"} {
		got = nil
		_, err := rt.Eval(`try { reserve(` + n + `); for (;;) {} } catch { caught = true } finally { caught = true }`)
		if !errors.Is(err, quickjs.ErrMemoryLimit) || len(got) != 1 || !errors.Is(got[0], quickjs.ErrMemoryLimit) {
			t.Fatalf("a reserve of %s gave %v, and the script ended with %v; want ErrMemoryLimit twice", n, got, err)
		}
		if v, err := rt.Eval("caught"); err != nil || v.Bool() {
			t.Fatalf("a reserve of %s: caught is %v, %v", n, v, err)
		}
	}

	// What was reserved and never made counts until the next measurement
	// alone: twenty times three quarters of the limit fit one after another.
	got = nil
	if _, err := rt.Eval(`for (let i = 0; i < 20; i++) reserve(12 * 2 ** 20)`); err != nil {
		t.Fatal(err)
	}
	for i, err := range got {
		if err != nil {
			t.Fatalf("reserve %d of what fits: %v", i, err)
		}
	}
	// What the script does hold counts with it.
	if _, err := rt.Eval(`var held = new Uint8Array(8 * 2 ** 20); reserve(12 * 2 ** 20)`); !errors.Is(err, quickjs.ErrMemoryLimit) {
		t.Fatalf("a reserve past what the script leaves free ended it with %v", err)
	}

	// Outside a script there is none to stop: a job the host has queued runs.
	p := rt.NewPromise()
	if err := rt.Set("p", p); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`var ran = 0; p.then(v => { ran = v }); 0`); err != nil {
		t.Fatal(err)
	}
	p.Resolve(7)
	if err := rt.ReserveMemory(limit); !errors.Is(err, quickjs.ErrMemoryLimit) {
		t.Fatalf("a reserve of the whole limit outside a script gave %v", err)
	}
	if err := rt.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if v, err := rt.Eval("ran"); err != nil || v.Int() != 7 {
		t.Fatalf("the job queued before the reserve: ran is %v, %v", v, err)
	}

	for _, n := range []int64{0, -1, math.MinInt64} {
		if err := rt.ReserveMemory(n); err != nil {
			t.Errorf("a reserve of %d gave %v", n, err)
		}
	}
	free := quickjs.New()
	if err := free.ReserveMemory(math.MaxInt64); err != nil {
		t.Errorf("a reserve without a limit gave %v", err)
	}
	free.Close()
	for _, n := range []int64{0, 1} {
		if err := free.ReserveMemory(n); !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("a reserve of %d in a closed runtime gave %v", n, err)
		}
	}
}

// TestMemoryLimitCountsCode keeps functions of texts of 64 KB, all comment, and
// functions of some length, called once, 64 of each, under limits that a few of
// them fill: a text counts where the script makes the function of it, and not
// where the host has the runtime evaluate it; and code counts where it is compiled
// for the runtime, as a program is by one with a debugger, and not where runtimes
// share it.
func TestMemoryLimitCountsCode(t *testing.T) {
	t.Parallel()
	comment := "/*" + strings.Repeat("x", 64<<10) + "*/"
	long := "keep.push(function (a) {" + strings.Repeat("a = a * 2 + 1; if (a > 1e6) a = a - 1;", 300) + "}); keep.at(-1)(1)"
	eval := func(src string) func(rt *quickjs.Runtime, i int) error {
		return func(rt *quickjs.Runtime, i int) error { _, err := rt.Eval(src); return err }
	}
	program, err := quickjs.Compile("long.js", long)
	if err != nil {
		t.Fatal(err)
	}
	run := func(rt *quickjs.Runtime, i int) error { _, err := rt.RunProgram(program); return err }
	for _, c := range []struct {
		name  string
		limit int64
		opts  []quickjs.Option
		turn  func(rt *quickjs.Runtime, i int) error
		stops bool
	}{
		{"a script's text", 1 << 20, nil, eval(`keep.push(new Function("/*" + "x".repeat(65536) + "*/"))`), true},
		{"the host's text", 1 << 20, nil, eval("keep.push(function () {}) " + comment), false},
		{"evaluated code", 512 << 10, nil, eval(long), true},
		{"a module", 512 << 10, nil, func(rt *quickjs.Runtime, i int) error {
			_, err := rt.EvalModule(fmt.Sprintf("m%d.js", i), "const keep = globalThis.keep; "+long)
			return err
		}, true},
		{"a program", 512 << 10, nil, run, false},
		{"a program, with a debugger", 512 << 10, []quickjs.Option{quickjs.WithDebugger()}, run, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New(append(c.opts, quickjs.WithMemoryLimit(c.limit))...)
			defer rt.Close()
			if _, err := rt.Eval("var keep = []"); err != nil {
				t.Fatal(err)
			}
			turns, err := 0, error(nil)
			for ; turns < 64 && err == nil; turns++ {
				err = c.turn(rt, turns)
				if err == nil {
					_, err = rt.Eval(`"x".repeat(1 << 18).length`) // has the limit looked at
				}
			}
			if stopped := errors.Is(err, quickjs.ErrMemoryLimit); stopped != c.stops || err != nil && !stopped {
				t.Errorf("%d functions kept: %v; stopped by the limit %v, want %v", turns, err, stopped, c.stops)
			}
		})
	}
}
