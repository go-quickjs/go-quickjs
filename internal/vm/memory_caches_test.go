package vm

import (
	"errors"
	"fmt"
	"testing"
)

// TestMemoryMeterCountsWhatIsKeptToFindAgain: what the runtime keeps only to
// find it again, and a script can make as large as it likes, is measured, and
// is what a script over its limit has let go of first: the patterns of
// RegExp literals, and the keys a for...in has listed, with the layout or the
// record they are of where its object is gone.
func TestMemoryMeterCountsWhatIsKeptToFindAgain(t *testing.T) {
	t.Parallel()
	const n = 20000
	for _, c := range []struct {
		name, src   string
		least, most int64 // of what is kept, by itself: of each pattern, where it is patterns
		keys        bool
	}{
		{"nothing", `0`, 0, 0, false},
		// How many of the hundred are kept their constants' addresses decide (regexpLitSlot).
		{"patterns of literals", `for (let i = 0; i < 100; i++) new Function("s", "return /" + "ab".repeat(n / 10) + i + "/.test(s)")("abc"); dropCache()`, n, 3 * n, false},
		{"patterns of literals not matched", `for (let i = 0; i < 100; i++) new Function("return /" + "ab".repeat(n / 10) + i + "/")(); dropCache()`, n, 3 * n, false},
		// A key listed is 12 bytes, its string some 24 and its place among those 4, one of a layout 12
		// and as many in its index, and one of a record a value and a number.
		{"keys of an object", `return named()`, 41 * n, 48 * n, true},
		{"keys of an object that is gone", `named()`, 60 * n, 96 * n, true},
		{"keys of a record", `return indexed()`, 30 * n, 42 * n, true},
		{"keys of a record that is gone", `indexed()`, 46 * n, 84 * n, true},
	} {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s native %v", c.name, native), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{MemoryLimit: 1 << 40, JIT: jitBuilt && native}.withNative(native))
				r.SetEvaluator(captureEvaluator)
				define := func(name string, f func() bool) {
					r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
						return Bool(f()), nil
					})), propDefault)
				}
				var kept, again, held int64
				define("dropCache", func() bool { r.regexpCache = nil; return true })
				define("look", func() bool {
					if c.keys && r.dictKeys.keys == nil {
						return false // a collection has let go of them
					}
					for i := range r.regexpLits {
						if r.regexpLits[i].re != nil {
							held++
						}
					}
					with := r.meter.walk(r)
					r.cachesLetGo()
					without := r.meter.walk(r)
					kept, again = with-without, r.meter.walk(r)-without
					return true
				})
				if v, err := r.Run(compileForTest(t, fmt.Sprintf(`const n = %d; let looked = false
					function list(o) { for (const k in o) return o }
					function named() { const o = {}; for (let i = 0; i < n; i++) o["key" + i] = 1; delete o.key3; return list(o) }
					function indexed() { const o = {}; for (let i = 0; i < n; i++) o[i * 7 + 1e6] = 1; return list(o) }
					function work() { %s }
					for (let i = 0; i < 20 && !looked; i++) { const kept = work(); looked = look() }
					looked`, n, c.src))); err != nil || !v.BoolValue() {
					t.Fatalf("looked %v, %v", v.BoolValue(), err)
				}
				t.Logf("%d bytes kept, %d patterns", kept, held)
				if held > 1 {
					kept /= held
				}
				if kept < c.least || kept > c.most {
					t.Errorf("%d bytes are let go of, want %d to %d", kept, c.least, c.most)
				}
				if again != 0 {
					t.Errorf("a second walk counts %d bytes more", again)
				}
			})
		}
	}
}

// TestMemoryLimitHoldsPatterns: a script that evaluates one long RegExp literal
// after another, or makes RegExps so, and keeps none, goes on for as long as it
// likes, and one that keeps them is stopped: whichever, what is held of patterns
// stays within the limit, each being charged as it is compiled.
func TestMemoryLimitHoldsPatterns(t *testing.T) {
	// Serial: measures Go's heap.
	const limit = 16 << 20
	for _, c := range []struct {
		name, src string
		want      error
	}{
		{"literals", `new Function("s", "return /" + "ab".repeat(1e5) + i + "/.test(s)")("abc")`, nil},
		{"RegExps", `new RegExp("ab".repeat(1e5) + i).test("abc")`, nil},
		{"RegExps kept", `keep.push(new RegExp("ab".repeat(1e5) + i))`, ErrMemoryLimit},
	} {
		r := newTestRuntime(t, Config{MemoryLimit: limit})
		r.SetEvaluator(captureEvaluator)
		at, held := liveBytes(r), int64(0)
		r.objSetOwnRaw(r.global, r.atoms.intern("look"), Obj(r.newNativeFunc("look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			held = max(held, liveBytes(r)-at)
			return Undefined, nil
		})), propDefault)
		_, err := r.Run(compileForTest(t, `var keep = []; for (let i = 0; i < 100; i++) { `+c.src+`; if (i % 20 == 19) look() }`))
		if !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
		held = max(held, liveBytes(r)-at)
		t.Logf("%s: %.1f MB held", c.name, float64(held)/(1<<20))
		if held > limit*5/4 {
			t.Errorf("%s: %d bytes held under a limit of %d", c.name, held, limit)
		}
		r.Close()
	}
}
