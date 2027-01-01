package vm

import (
	"cmp"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/goheap"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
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
		made, turn := patternsMade{}, 0
		look := func(when int) {
			// Each word that a call left on this goroutine's stack and that names a RegExp keeps
			// its pattern, 2 MB, for one collection: what is asked is what the runtime holds.
			collectApart(r)
			now := liveBytes(r) - at
			if held = max(held, now); now <= limit*5/4 {
				return
			}
			turns, first := made.alive(r)
			t.Errorf("%s, turn %d: %d bytes held under a limit of %d, of %d patterns of the runtime's and of those of the turns %v; "+
				"after two cycles more %d; of what was sampled the most is of%s; the first of the turns' is held by %s",
				c.name, when, now, limit, len(r.regexpCache), turns, liveBytes(r)-at, sampledMost(3), ledTo(t, first))
		}
		r.objSetOwnRaw(r.global, r.atoms.intern("turn"), Obj(r.newNativeFunc("turn", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			if made.note(r, turn); turn%20 == 19 {
				look(turn)
			}
			turn++
			return Undefined, nil
		})), propDefault)
		_, err := r.Run(compileForTest(t, `var keep = []; for (let i = 0; i < 100; i++) { `+c.src+`; turn() }`))
		if !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
		look(100)
		t.Logf("%s: %.1f MB held", c.name, float64(held)/(1<<20))
		r.Close()
	}
}

// patternsMade are the patterns a script had compiled by each turn, held weakly.
type patternsMade []struct {
	turn int
	p    weak.Pointer[byte]
	at   uintptr
}

// note is that turn i has ended, which compiled one that the cache has.
func (m *patternsMade) note(r *Runtime, i int) {
	for key, re := range r.regexpCache {
		if strings.HasSuffix(key.source, fmt.Sprint("b", i)) {
			p, _, _, _ := re.Footprint()
			*m = append(*m, struct {
				turn int
				p    weak.Pointer[byte]
				at   uintptr
			}{i, weak.Make((*byte)(p)), uintptr(p)})
		}
	}
}

// alive is of which turns patterns are alive that r has no longer, and where the first is.
func (m patternsMade) alive(r *Runtime) (turns []int, first uintptr) {
	kept := map[uintptr]bool{}
	for _, re := range r.regexpCache {
		p, _, _, _ := re.Footprint()
		kept[uintptr(p)] = true
	}
	for _, e := range m {
		if e.p.Value() != nil && !kept[e.at] {
			if turns = append(turns, e.turn); first == 0 {
				first = e.at
			}
		}
	}
	return turns, first
}

// sampledMost is what allocated the most of Go's heap that is alive, by the heap's profile.
func sampledMost(n int) (say string) {
	all := make([]runtime.MemProfileRecord, 1<<16)
	n1, _ := runtime.MemProfile(all, false)
	all = all[:min(n1, len(all))]
	slices.SortFunc(all, func(a, b runtime.MemProfileRecord) int { return cmp.Compare(b.InUseBytes(), a.InUseBytes()) })
	for _, rec := range all[:min(n, len(all))] {
		say += fmt.Sprintf(" %d bytes by", rec.InUseBytes())
		frames := runtime.CallersFrames(rec.Stack())
		for range 6 {
			f, more := frames.Next()
			if say += " " + f.Function[strings.LastIndexByte(f.Function, '/')+1:]; !more {
				break
			}
		}
		say += ","
	}
	return strings.TrimSuffix(say, ",")
}

// ledTo is by what, from a root on, Go's collector comes to the object at the address at.
func ledTo(t *testing.T, at uintptr) string {
	if at == 0 {
		return "nothing, there being none"
	}
	d, err := goheap.Read(t.TempDir(), func(v uint64) bool { return v != 0 })
	if err != nil {
		return err.Error()
	}
	by := map[uint64][]goheap.Word{} // the words into each object, by where it begins
	size := map[uint64]int{}
	for _, w := range d.Words {
		if w.In == "object" {
			size[w.At] = w.Size
		}
	}
	for _, w := range d.Words {
		by[w.Value] = append(by[w.Value], w)
	}
	type step struct {
		at  uint64
		say string
	}
	seen := map[uint64]bool{uint64(at): true}
	for next := []step{{uint64(at), ""}}; len(next) != 0 && len(seen) < 1<<16; next = next[1:] {
		one := next[0]
		for off := uint64(0); off < uint64(max(size[one.at], 1)); off++ {
			for _, w := range by[one.at+off] {
				if w.In != "object" {
					return fmt.Sprintf("a word of %s %s+%d%s", w.In, w.Func, w.Off, one.say)
				}
				if !seen[w.At] {
					seen[w.At] = true
					next = append(next, step{w.At, fmt.Sprintf(" -> %d bytes at %d%s", w.Size, w.Off, one.say)})
				}
			}
		}
	}
	return "nothing that the dump shows"
}

// TestMeasuredAnewForWhatWentAlone: over the limit the heap is measured anew for each kind of
// what may go, where there was any of it, and not where there was none: a host with many
// values waits for each measurement. What it counts is the same either way.
func TestMeasuredAnewForWhatWentAlone(t *testing.T) {
	// Serial: Go's collections
	const large = 4 << 20
	for _, c := range []struct {
		name    string
		src     string
		dropped bool // the host has dropped what src comes to, and else keeps it
		walks   uint16
		fits    bool
	}{
		{"nothing goes", "'x'.repeat(4 << 20)", false, 2, false},
		{"what the host dropped", "'x'.repeat(4 << 20)", true, 2, true},
		{"and a generator waits", "globalThis.g = (function* () { yield 1 })(); g.next(); 'x'.repeat(4 << 20)", true, 3, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: Go's collections
			r := newTestRuntime(t, Config{MemoryLimit: 2 * large})
			v, err := r.Run(compileForTest(t, c.src))
			if err != nil {
				t.Fatal(err)
			}
			root := r.newHostRoot(heap.Value(v))
			v = Undefined
			r.cachesLetGo()
			if !r.measure(0, Undefined, 0, false) {
				t.Fatal("one text is over the limit")
			}
			if !c.dropped {
				defer runtime.KeepAlive(root)
			}
			root = nil
			was := r.meter.epoch
			fits := r.measure(large+large/2, Undefined, 0, false)
			if walks := r.meter.epoch - was; walks != c.walks || fits != c.fits {
				t.Errorf("measured %d times, fits %t, want %d, %t", walks, fits, c.walks, c.fits)
			}
		})
	}
}
