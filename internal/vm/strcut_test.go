package vm

import (
	"errors"
	"fmt"
	"math/bits"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// strCutCase is a built-in that returns a cut string: each parent, mk(i), is
// held by nothing but its turn of the loop, and keep gets the cut. A short cut
// is copied, and leaves almost nothing live; a long one, at least half of its
// parent, shares, is counted at its size, and goes over the limit.
type strCutCase struct {
	name        string
	mk          string
	short, long string
}

var strCutRoots = map[string]int64{"Segmenter": 1 << 20}

const strCutLimit = 8 * 4 << 20

func strCutTurns(limit, root int64) int64 { return 3 * limit / root }

const (
	strCutPlain  = `"  ab,cd " + i + "x".repeat(4e6) + i + ",ef  "`
	strCutWide   = `"  é漢,cd " + i + "é".repeat(2e6) + i + ",ef  "`
	strCutSpace  = `" ".repeat(2e6) + "ab" + i + " ".repeat(2e6)`
	strCutHan    = `"漢".repeat(14e5) + i`
	strCutSource = `"x".repeat(4e6) + i`
)

var strCutCases = []strCutCase{
	{"slice", strCutPlain, `p.slice(2, 6)`, `p.slice(1000)`},
	{"slice, not ASCII", strCutWide, `p.slice(2, 8)`, `p.slice(0, 15e5)`},
	{"substring", strCutPlain, `p.substring(2, 6)`, `p.substring(1000)`},
	{"substring, swapped", strCutPlain, `p.substring(6, 2)`, ``},
	{"substr", strCutPlain, `p.substr(2, 4)`, `p.substr(1000)`},
	{"at, not Latin-1", strCutHan, `p.at(3)`, ``},
	{"charAt, not Latin-1", strCutHan, `p.charAt(3)`, ``},
	{"index, not Latin-1", strCutHan, `p[3]`, ``},
	{"substring of one, not Latin-1", strCutHan, `p.substring(3, 4)`, ``},
	{"for-of, not Latin-1", strCutHan, `(() => { for (const c of p) return c })()`, ``},
	{"spread, not Latin-1", strCutHan, `[...p.slice(0, 8)][1]`, ``},
	{"split", strCutPlain, `p.split(",")[0]`, `p.split(",")[1]`},
	{"split, limit", strCutPlain, `p.split(",", 1)[0]`, ``},
	{"split, regexp", strCutPlain, `p.split(/,/)[0]`, `p.split(/,/)[1]`},
	{"split, regexp group", strCutPlain, `p.split(/(,)/)[1]`, ``},
	{"trim", strCutSpace, `p.trim()`, ``},
	{"trimStart", strCutSpace, `p.trimStart().trimEnd()`, ``},
	{"trimEnd", strCutPlain, `p.slice(0, 4).trimEnd()`, `(" " + p).trimEnd()`},
	{"match", strCutPlain, `p.match(/ab/)[0]`, `p.match(/x+/)[0]`},
	{"match, group", strCutPlain, `p.match(/(a)(b)/)[2]`, ``},
	{"match, g", strCutPlain, `p.match(/ab/g)[0]`, ``},
	{"matchAll", strCutPlain, `[...p.matchAll(/(a)b/g)][0][1]`, ``},
	{"exec", strCutPlain, `/ab/.exec(p)[0]`, `/x+/.exec(p)[0]`},
	{"exec, group", strCutPlain, `/(a)(b)/.exec(p)[1]`, `/(x+)/.exec(p)[1]`},
	{"exec, named group", strCutPlain, `/(?<a>a)b/.exec(p).groups.a`, ``},
	{"exec, indices", strCutPlain, `/(a)b/d.exec(p)[1]`, ``},
	{"exec, sticky", strCutPlain, `(() => { const r = /ab/y; r.lastIndex = 2; return r.exec(p)[0] })()`, ``},
	{"Symbol.replace's argument", strCutPlain, `(() => { let m; p.replace(/ab/, x => (m = x, "")); return m })()`, ``},
	{"Symbol.replace's group", strCutPlain, `(() => { let m; p.replace(/(a)b/, (x, a) => (m = a, "")); return m })()`, ``},
	{"RegExp.$1", strCutPlain, `(/(a)b/.test(p), RegExp.$1)`, ``},
	{"RegExp.lastMatch", strCutPlain, `(/ab/.test(p), RegExp.lastMatch)`, ``},
	{"RegExp.leftContext", strCutPlain, `(/ab/.test(p), RegExp.leftContext)`, ``},
	{"RegExp.rightContext", strCutPlain, `(/,ef/.test(p), RegExp.rightContext)`, ``},
	{"padEnd's filler", `"é".repeat(2e6) + i`, `"x".padEnd(40, p)`, ``},
	{"Segmenter", `"  ab,cd " + i + "x".repeat(1e6) + i + ",ef  "`,
		`new Intl.Segmenter("en").segment(p.slice(0, 5e5)).containing(4).segment`, ``},
	{"JSON.parse", `'["ab",' + JSON.stringify("x".repeat(4e6) + i) + ']'`, `JSON.parse(p)[0]`, `JSON.parse(p)[1]`},
	{"JSON.parse, not ASCII", `'["éb",' + JSON.stringify("é".repeat(2e6) + i) + ']'`, `JSON.parse(p)[0]`, `JSON.parse(p)[1]`},
	{"JSON.parse, escaped", `'["a\\nb",' + JSON.stringify("x".repeat(4e6) + i) + ']'`, `JSON.parse(p)[0]`, ``},
	{"JSON.parse, key", `'{"ab":' + JSON.stringify("x".repeat(4e6) + i) + '}'`, `Object.keys(JSON.parse(p))[0]`, ``},
	{"JSON.parse, a number's source", `'[1, ' + JSON.stringify("x".repeat(4e6) + i) + ']'`,
		`(() => { let m; JSON.parse(p, (k, v, c) => (k === "0" && (m = c.source), v)); return m })()`, ``},
	{"ShadowRealm", strCutPlain, `new ShadowRealm().evaluate("(s) => s.slice(2, 6)")(p)`, ``},
	{"eval's constant", strCutSource, "eval(`'ab' /*${p}*/`)", ``},
	{"eval's tagged template", strCutSource, "eval(`((s) => s[0])\\`ab\\` /*${p}*/`)", ``},
	{"eval's template's raw", strCutSource, "eval(`((s) => s.raw[0])\\`ab\\` /*${p}*/`)", ``},
	{"eval's function's text", strCutSource, "eval(`(function () {}) /*${p}*/`).toString()", ``},
	{"eval's function's name", strCutSource, "eval(`(function ab() {}) /*${p}*/`).name", ``},
	{"eval's variable", strCutSource, "eval(`var v${i} /*${p}*/`)", ``},
	{"eval's property name", strCutSource, "eval(`({}).p${i} /*${p}*/`)", ``},
	{"eval's regexp", strCutSource, "eval(`/ab/ /*${p}*/`)", ``},
	{"eval's regexp's source", strCutSource, "eval(`/ab/g /*${p}*/`).source", ``},
	{"Function's result", strCutSource, "new Function(`return 'ab' /*${p}*/`)()", ``},
}

// TestStringCutsUnderALimit runs every built-in that returns a cut string,
// under a limit, with a parent nothing else holds: a short cut leaves nothing
// of its parent, with no error, and a long one is counted, and ends in
// ErrMemoryLimit.
func TestStringCutsUnderALimit(t *testing.T) {
	// Serial: reads the process's heap (heapNow) and runs runtime.GC.
	if testing.Short() {
		t.Skip("makes gigabytes of strings")
	}
	const limit = strCutLimit
	for _, c := range strCutCases {
		root := strCutRoots[c.name]
		if root == 0 {
			root = 4 << 20
		}
		turns := strCutTurns(limit, root)
		run := func(t *testing.T, r *Runtime, cut string) error {
			t.Helper()
			_, err := r.Run(compileForTest(t, fmt.Sprintf(
				`for (let i = 0; i < %d; i++) { let p = %s; keep.push(%s) }`, turns, c.mk, cut)))
			return err
		}
		t.Run(c.name, func(t *testing.T) {
			// Serial: calls heapNow (runtime.GC) and checks process heap delta.
			r := newTestRuntime(t, Config{MemoryLimit: limit})
			defer r.Close()
			r.SetEvaluator(func(source string, _ EvalRequest) (*bytecode.Function, error) {
				return compileForTest(t, source), nil
			})
			if _, err := r.Run(compileForTest(t, `var keep = []`)); err != nil {
				t.Fatal(err)
			}
			before, at := liveBytes(r), r.meter.walk(r)
			if err := run(t, r, c.short); err != nil {
				t.Fatalf("short cut: %v", err)
			}
			if held, counted := liveBytes(r)-before, r.meter.walk(r)-at; held-counted > limit/2 {
				t.Errorf("%d short cuts hold %.1f MB, counted at %.1f", turns, float64(held)/(1<<20), float64(counted)/(1<<20))
			}
			if c.long == "" {
				return
			}
			r2 := newTestRuntime(t, Config{MemoryLimit: limit})
			defer r2.Close()
			r2.SetEvaluator(r.evaluator)
			if _, err := r2.Run(compileForTest(t, `var keep = []`)); err != nil {
				t.Fatal(err)
			}
			if err := run(t, r2, c.long); !errors.Is(err, ErrMemoryLimit) {
				t.Errorf("long cut: %v, want ErrMemoryLimit", err)
			}
		})
	}
}

// TestStringCutChains verifies that repeated halvings never retain an
// arbitrarily larger parent across slice, normalize, Symbol, or RegExp routes.
func TestStringCutChains(t *testing.T) {
	// Serial: reads the process's heap (heapNow) and runs runtime.GC.
	if testing.Short() {
		t.Skip("makes gigabytes of strings")
	}
	for _, c := range []struct{ name, route string }{
		{"slice", `s`},
		{"normalize", `s.normalize()`},
		{"Symbol's description", `Symbol(s).description`},
		{"Symbol.for's key", `Symbol.keyFor(Symbol.for(s))`},
		{"RegExp's source", `new RegExp(s).source`},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: calls heapNow (runtime.GC) and checks process heap delta.
			r := newTestRuntime(t, Config{MemoryLimit: 1 << 30})
			defer r.Close()
			if _, err := r.Run(compileForTest(t, `var keep = []`)); err != nil {
				t.Fatal(err)
			}
			before, at := liveBytes(r), r.meter.walk(r)
			if _, err := r.Run(compileForTest(t, fmt.Sprintf(`
				for (let i = 0; i < 12; i++) {
					let s = "x".repeat(4e6) + i
					while (s.length > 2) { s = s.slice(s.length >> 1); s = %s }
					keep.push(s)
				}`, c.route))); err != nil {
				t.Fatal(err)
			}
			if held, counted := liveBytes(r)-before, r.meter.walk(r)-at; held-counted > 1<<20 {
				t.Errorf("twelve chains hold %.1f MB, counted at %.1f", float64(held)/(1<<20), float64(counted)/(1<<20))
			}
		})
	}
}

// strCutChain cuts s from its start until one code unit remains, checking the
// SliceString retention bound: a slice only shares a parent when it is at
// least half the parent's byte size under a memory limit, and total copied
// bytes stay linear (<= 2x).
func strCutChain(t *testing.T, r *Runtime, s String, step func(String) int) (copied, copies int) {
	t.Helper()
	root := s
	for r.strLen(s) > 1 {
		sc := r.heap.OpenHandleScope()
		r.heap.PinValue(Str(s).HeapValue())
		r.heap.PinValue(Str(root).HeapValue())
		n := step(s)
		v := r.kept(s, r.strSubstring(s, n, r.strLen(s)))
		r.heap.PinValue(Str(v).HeapValue())
		if parent, isSlice := r.heap.StringSliceParent(heap.Ref(v)); isSlice {
			if parent != heap.Ref(root) {
				t.Fatalf("nested slice parent %v != root %v", parent, root)
			}
			_, vb, _ := r.heap.StringMeta(heap.Ref(v))
			_, rb, _ := r.heap.StringMeta(heap.Ref(root))
			if 2*vb < rb {
				t.Fatalf("a cut of %d bytes shares a root of %d", vb, rb)
			}
		} else {
			_, vb, _ := r.heap.StringMeta(heap.Ref(v))
			root, copied, copies = v, copied+int(vb), copies+1
		}
		// Their bytes where they lie: a cut that shares its parent's is
		// compared by address, and the chain of a megabyte is linear.
		whole, ok := r.heap.StringFlatView(heap.Ref(s))
		end, okEnd := r.heap.StringFlatView(heap.Ref(v))
		if !ok || !okEnd || !strings.HasSuffix(whole, end) {
			t.Fatal("the cut is not the string's end")
		}
		s = v
		r.heap.CloseHandleScope(sc)
	}
	return copied, copies
}

// TestStringCutBound verifies that repeated slice(1) and halving cuts under a
// memory limit never retain more than 2x their byte size and perform O(n)
// total copying.
func TestStringCutBound(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{MemoryLimit: 1 << 30})
	defer r.Close()
	for _, n := range []int{2, 3, 4, 5, 7, 8, 9, 100, 1023, 1024, 1025, 4095, 4096, 4097, 65536, 65537, 1<<20 - 1, 1 << 20, 1<<20 + 1} {
		s := r.newString(strings.Repeat("ab", n)[:n])
		copied, copies := strCutChain(t, r, s, func(String) int { return 1 })
		// A cut shorter than 64 bytes is a copy (AllocSliceString): the last
		// 63 of a chain, 63*64/2 = 2016 bytes in all.
		if copied > 2*n+2048 {
			t.Errorf("%d bytes: slice(1) copied %d", n, copied)
		}
		if limit := bits.Len(uint(n)) + 66; copies > limit {
			t.Errorf("%d bytes: slice(1) made %d copies, want at most %d", n, copies, limit)
		}
	}
	for _, n := range []int{1024, 1025, 1 << 20, 1<<20 + 7} {
		s := r.newString(strings.Repeat("x", n))
		strCutChain(t, r, s, func(s String) int { return r.strLen(s) - r.strLen(s)/2 })
	}
	s := r.newString(strings.Repeat("é", 1000))
	strCutChain(t, r, s, func(String) int { return 1 })
}

// TestStringCutLoopStaysLinear verifies that s = s.slice(1) on a 4 MB string
// finishes in linear time and returns the exact final character and count.
func TestStringCutLoopStaysLinear(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{MemoryLimit: 256 << 20})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		let s = "x".repeat(4e6) + "y", n = 0
		while (s.length > 1) { s = s.slice(1); n++ }
		s + n`))
	if err != nil || r.strGo(v.String()) != "y4000000" {
		t.Fatalf("got %v, %v", v, err)
	}
}

// TestStringCutsOfKI77 verifies that sixty 11 MB strings sliced down to 2
// characters under a 32 MB limit do not retain their parents, while 6 MB
// slices trigger ErrMemoryLimit.
func TestStringCutsOfKI77(t *testing.T) {
	// Serial: reads the process's heap (heapNow) and runs runtime.GC.
	if testing.Short() {
		t.Skip("makes gigabytes of strings")
	}
	const loop = `var keep = []; for (let i = 0; i < 60; i++) { let p = "x".repeat(11e6) + i; keep.push(p.slice(%s)) }`
	r := newTestRuntime(t, Config{MemoryLimit: 32 << 20})
	defer r.Close()
	before := liveBytes(r)
	if _, err := r.Run(compileForTest(t, fmt.Sprintf(loop, `0, 2`))); err != nil {
		t.Fatalf("short cuts: %v", err)
	}
	if held := liveBytes(r) - before; held > 1<<20 {
		t.Errorf("sixty short cuts hold %.1f MB", float64(held)/(1<<20))
	}
	r2 := newTestRuntime(t, Config{MemoryLimit: 32 << 20})
	defer r2.Close()
	if _, err := r2.Run(compileForTest(t, fmt.Sprintf(loop, `0, 6e6`))); !errors.Is(err, ErrMemoryLimit) {
		t.Fatalf("long cuts: %v, want ErrMemoryLimit", err)
	}
}

// TestStringCutsOfAProgramRunAgain verifies that running the same compiled
// program repeatedly copies short cuts and shares long cuts of its constant
// strings without mutating the constant.
func TestStringCutsOfAProgramRunAgain(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{MemoryLimit: 16 << 20})
	defer r.Close()
	big := strings.Repeat("x", 1<<20)
	prog := compileForTest(t, `var big = "`+big+`"; globalThis.keep ??= []; keep.push(big.slice(2, 6), big.slice(1000)); keep.length`)
	for i := 1; i <= 3; i++ {
		v, err := r.Run(prog)
		if err != nil || v.Number() != float64(2*i) {
			t.Fatalf("run %d: %v, %v", i, v, err)
		}
		keep := r.objElems(r.objGetOwn(r.global, r.atoms.intern("keep")).value().Object())
		parent := r.objGetOwn(r.global, r.atoms.intern("big")).value().String()
		short, long := keep[2*i-2].String(), keep[2*i-1].String()
		_, shortSlice := r.heap.StringSliceParent(heap.Ref(short))
		longParent, longSlice := r.heap.StringSliceParent(heap.Ref(long))
		if shortSlice || !longSlice || longParent != heap.Ref(parent) {
			t.Fatalf("run %d: shortSlice=%v longSlice=%v longParentMatch=%v", i, shortSlice, longSlice, longParent == heap.Ref(parent))
		}
	}
}

// TestMemoryWalkKeepsNothing verifies that memoryMeter.walk clears all its
// temporary traversal slices and maps before returning so it retains no heap
// references after a walk.
func TestMemoryWalkKeepsNothing(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{MemoryLimit: 1 << 30})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `var keep = [{a: new Map([[1, "x".repeat(9999)]])}]; keep.push(keep[0].a.get(1) + "y")`)); err != nil {
		t.Fatal(err)
	}
	m := r.meter
	m.walk(r)
	if m.seen.n != 0 || cap(m.objects) == 0 || cap(m.strings) == 0 || cap(m.parts) == 0 {
		t.Fatalf("seen %d, lists %d, %d, %d", m.seen.n, cap(m.objects), cap(m.strings), cap(m.parts))
	}
	for _, o := range m.objects[:cap(m.objects)] {
		if o != 0 {
			t.Fatal("the objects' list holds an object")
		}
	}
	for _, s := range m.strings[:cap(m.strings)] {
		if s != 0 {
			t.Fatal("the strings' list holds a string")
		}
	}
	for _, p := range m.parts[:cap(m.parts)] {
		if p.at != nil {
			t.Fatal("the runs' list holds a run")
		}
	}
}
