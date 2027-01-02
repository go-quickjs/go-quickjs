package quickjs_test

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// A storage longer than the heap can hold stops the script, before anything is changed:
// what was to grow is as it was, and the runtime goes on. Here one holds 600 values.
const mostHere = 600

// boundCases have x, of some length, given more by add. holds is how many make has it hold
// for the next add to be the first that does not fit.
var boundCases = []struct {
	name            string
	make, add, seen string
	holds           int
}{
	{"push", `x = upTo(N)`, `x.push(1)`, `sum(x)`, mostHere},
	{"push of three", `x = upTo(N)`, `x.push(1, 2, 3)`, `sum(x)`, mostHere - 2},
	{"push by apply", `x = upTo(N)`, `x.push.apply(x, [1, 2])`, `sum(x)`, mostHere - 1},
	{"at its end", `x = upTo(N)`, `x[x.length] = 1`, `sum(x)`, mostHere},
	{"at its end, in a loop", `x = upTo(N)`, `for (let i = 0; i < 40; i++) x[x.length] = 1`, `x.length >= N && sum(x.slice(0, N))`, mostHere - 39},
	{"by a key made up", `x = upTo(N)`, `x[String(N)] = 1`, `sum(x)`, mostHere},
	{"at its end, where sparse ones are stored to", `x = upTo(N); var far = []; far[1e6] = 1; far.x = 1`, `for (const a of [far, far, x]) a[a.x ? 5e5 + ++far.x : a.length] = 1`, `sum(x)`, mostHere},
	{"of arguments", `x = (function() { return arguments }).apply(null, upTo(N))`, `x[N] = 1`, `sum(x)`, mostHere},
	{"of arguments by a key made up", `x = (function() { return arguments }).apply(null, upTo(N))`, `x[String(N)] = 1`, `sum(x)`, mostHere},
	{"defineProperty", `x = upTo(N)`, `Object.defineProperty(x, N, {value: 1, writable: true, enumerable: true, configurable: true})`, `sum(x)`, mostHere},
	{"concat", `x = upTo(N)`, `x = x.concat(1)`, `sum(x)`, mostHere},
	{"concat with an array", `x = upTo(N)`, `x = x.concat([1, 2])`, `sum(x)`, mostHere - 1},
	{"concat with holes", `x = upTo(N)`, `x = x.concat([, 2])`, `sum(x)`, mostHere - 1},
	{"spread", `x = upTo(N)`, `x = [...x, 1]`, `sum(x)`, mostHere},
	{"spread of two", `x = upTo(N)`, `x = [...x, ...[1, 2]]`, `sum(x)`, mostHere - 1},
	{"spread with holes", `x = upTo(N)`, `x = [...x, ...[, 2]]`, `sum(x)`, mostHere - 1},
	{"spread of an iterator", `x = upTo(N)`, `x = [...x.values(), 1]`, `sum(x)`, mostHere},
	{"spread of a Set", `x = upTo(N)`, `x = [1, ...new Set(x.slice(0, 300)), ...x.slice(300)]`, `sum(x)`, mostHere},
	{"spread of an iterator to be closed", `x = upTo(N)`, `var y = [...closing()]`, `sum(x)`, mostHere},
	{"a pattern's rest of an iterator to be closed", `x = upTo(N)`, `var [...y] = closing()`, `sum(x)`, mostHere},
	{"Array.from of an iterator to be closed", `x = upTo(N)`, `var y = Array.from(closing())`, `sum(x)`, mostHere},
	{"splice", `x = upTo(N)`, `x.splice(2, 0, 1)`, `sum(x)`, mostHere},
	{"splice for more", `x = upTo(N)`, `x.splice(2, 1, 1, 2)`, `sum(x)`, mostHere},
	{"unshift", `x = upTo(N)`, `x.unshift(1)`, `sum(x)`, mostHere},
	{"unshift of two", `x = upTo(N)`, `x.unshift(1, 2)`, `sum(x)`, mostHere - 1},
	{"fill", `x = upTo(N)`, `var y = new Array(100000).fill(1, 0, N + 1)`, `sum(x)`, mostHere},
	{"a pattern's rest", `x = upTo(N)`, `var [...y] = [...x.values(), 1].values()`, `sum(x)`, mostHere},
	{"Array.from of an iterator", `x = upTo(N)`, `var y = Array.from(more())`, `sum(x)`, mostHere},
	{"toArray", `x = upTo(N)`, `var y = more().toArray()`, `sum(x)`, mostHere},
	{"flat", `x = upTo(N)`, `var y = [x, [1]].flat()`, `sum(x)`, mostHere},
	{"flatMap", `x = upTo(N)`, `var y = x.flatMap(v => v ? v : [1, 2])`, `sum(x)`, mostHere},
	{"toSpliced", `x = upTo(N)`, `var y = x.toSpliced(1, 0, 1)`, `sum(x)`, mostHere},
	{"Object.keys", `x = {}; for (let i = 0; i < N; i++) x[i] = i`, `x.a = 1; var y = Object.keys(x)`, `Reflect.has(x, 0) && x[N - 1]`, mostHere},
	{"Object.values", `x = {}; for (let i = 0; i < N; i++) x[i] = i`, `x.a = 1; var y = Object.values(x)`, `Reflect.has(x, 0) && x[N - 1]`, mostHere},
	{"Reflect.ownKeys", `x = {}; for (let i = 0; i < N; i++) x[i] = i`, `x.a = 1; var y = Reflect.ownKeys(x)`, `Reflect.has(x, 0) && x[N - 1]`, mostHere},
	{"chunks", `x = upTo(N)`, `var y = more().chunks(N + 1).next()`, `sum(x)`, mostHere},
	{"windows", `x = upTo(N)`, `var y = more().windows(N + 1).next()`, `sum(x)`, mostHere},
	{"an AggregateError's errors", `x = upTo(N)`, `var y = new AggregateError(more())`, `sum(x)`, mostHere},
	{"Object.groupBy", `x = upTo(N)`, `var y = Object.groupBy([...x, 1].slice(0, N).concat([[]]).flat().values(), v => 'a'); x.push(1)`, `sum(x)`, mostHere},
	{"JSON.parse", `x = upTo(N)`, `var y = JSON.parse('[' + x.join() + ',1]')`, `sum(x)`, mostHere},
	{"split", `x = upTo(N)`, `var y = 'a'.repeat(N + 1).split('')`, `sum(x)`, mostHere},
	{"split by a pattern", `x = upTo(N)`, `var y = 'a'.repeat(N + 1).split(/(?:)/)`, `sum(x)`, mostHere},
	{"split by a pattern's own exec", `x = upTo(N)`, `var y = 'a'.repeat(N + 1).split(new Own(''))`, `sum(x)`, mostHere},
	{"match", `x = upTo(N)`, `var y = 'a'.repeat(N + 1).match(/a/g)`, `sum(x)`, mostHere},
	{"match of letters", `x = upTo(N)`, `var y = 'ab'.repeat(N + 1).match(/b/g)`, `sum(x)`, mostHere},
	{"match in a long text", `x = upTo(N)`, `var y = ('b' + 'a'.repeat(99)).repeat(N + 1).match(/b/g)`, `sum(x)`, mostHere},
	{"match of a class in a long text", `x = upTo(N)`, `var y = ('b' + 'a'.repeat(99)).repeat(N + 1).match(/[bc]/g)`, `sum(x)`, mostHere},
	{"match of a class", `x = upTo(N)`, `var y = 'a'.repeat(N + 1).match(/[ab]/g)`, `sum(x)`, mostHere},
	{"match by a pattern's own exec", `x = upTo(N)`, `var y = 'a'.repeat(N + 1).match(new Own('a', 'g'))`, `sum(x)`, mostHere},
	{"Map", `x = new Map; for (let i = 0; i < N; i++) x.set(i, i)`, `x.set(-1, 1)`, `sum(x.values())`, mostHere / 2},
	{"Map of deleted ones", `x = new Map; for (let i = 0; i < N; i++) x.set(i, i); for (let i = 1; i < 9; i++) x.delete(N - i); for (let i = 1; i < 9; i++) x.set(N - i, N - i)`,
		`x.set(-1, 1)`, `sum(x.values())`, mostHere / 2},
	{"Map of entries", `x = upTo(N)`, `var y = new Map([...x, -1].map(v => [v, v]))`, `sum(x)`, mostHere / 2},
	{"Map of an iterator's entries", `x = upTo(N)`, `var y = new Map((function*() { for (const v of x) yield [v, v]; yield [-1, 1] })())`, `sum(x)`, mostHere / 2},
	{"Set of an iterator to be closed", `x = upTo(N)`, `var y = new Set((function*() { for (const v of closing()) yield v == 1 ? y : v; yield x })())`, `sum(x)`, mostHere / 2},
	{"getOrInsert", `x = new Map; for (let i = 0; i < N; i++) x.set(i, i)`, `x.getOrInsert(-1, 1)`, `sum(x.values())`, mostHere / 2},
	{"getOrInsertComputed", `x = new Map; for (let i = 0; i < N; i++) x.set(i, i)`, `x.getOrInsertComputed(-1, () => 1)`, `sum(x.values())`, mostHere / 2},
	{"Map.groupBy", `x = upTo(N)`, `var y = Map.groupBy([...x, -1], v => v)`, `sum(x)`, mostHere / 2},
	{"Set", `x = new Set; for (let i = 0; i < N; i++) x.add(i)`, `x.add(-1)`, `sum(x.values())`, mostHere / 2},
	{"Set of an array", `x = upTo(N)`, `var y = new Set([...x, -1])`, `sum(x)`, mostHere / 2},
	{"Set of strings", `x = upTo(N)`, `var y = new Set([...x, -1].map(String))`, `sum(x)`, mostHere / 2},
	{"union", `x = new Set(upTo(N))`, `var y = x.union(new Set([-1]))`, `sum(x.values())`, mostHere / 2},
	{"symmetricDifference", `x = new Set(upTo(N))`, `var y = x.symmetricDifference(new Set([-1]))`, `sum(x.values())`, mostHere / 2},
	{"WeakMap", `x = new WeakMap; var keys = upTo(N).map(i => ({i})); for (const k of keys) x.set(k, k.i)`, `x.set(globalThis, 1)`,
		`sum(keys.map(k => x.get(k))) + String(x.has(globalThis))`, 128},
	{"WeakSet", `x = new WeakSet; var keys = upTo(N).map(i => ({i})); for (const k of keys) x.add(k)`, `x.add(globalThis)`,
		`String(keys.every(k => x.has(k))) + x.has(globalThis)`, 128},
}

// boundScript is what the cases' code uses.
const boundScript = `
	function upTo(n) { const a = []; for (let i = 0; i < n; i++) a[i] = i; return a }
	function sum(l) { let n = 0, s = 0; for (const v of l) { n++; s += v } return n + ":" + s }
	function* more() { yield* x; yield 1 }
	function closing() { const i = more(); return {[Symbol.iterator]() { return this }, next: () => i.next(), return() { log.n++; return {} }} }
	class Own extends RegExp { exec(s) { return super.exec(s) } }
`

func TestStorageBound(t *testing.T) {
	t.Parallel()
	for _, c := range boundCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			// No limit was set that it could be over: it is told how many there may be.
			list := fmt.Sprintf("array of more than %d elements", mostHere)
			switch c.holds {
			case mostHere / 2:
				list = fmt.Sprintf("Map or Set of more than %d entries", c.holds)
			case 128:
				list = "WeakMap or WeakSet of more than 128 entries"
			}
			want := "out of memory: no room for the runtime's " + list
			for less := range 3 {
				n := c.holds - less
				rt := quickjs.New()
				apitest.Heap(rt).SetMaxElems(mostHere)
				apitest.CollectSeldom(rt, 50)
				mustEval(t, rt, fmt.Sprintf(boundScript+`var x, N = %d
					function add() { %s }
					%s`, n, c.add, c.make))
				before := mustEval(t, rt, c.seen).String()
				_, err := rt.Eval(`add()`)
				if fits := less > 0; fits != (err == nil) || !fits && (!errors.Is(err, quickjs.ErrMemoryLimit) || err.Error() != want) {
					t.Errorf("%d and what is added: %v, want it to fit: %v, or %s", n, err, fits, want)
				}
				if less == 0 {
					if got := mustEval(t, rt, c.seen).String(); got != before {
						t.Errorf("%d: after the stop there is %q, and there was %q", n, got, before)
					}
				}
				if got := mustEval(t, rt, `upTo(400).concat(upTo(200)).length + new Set(upTo(250)).size`).String(); got != "850" {
					t.Errorf("%d: the runtime goes on with %q", n, got)
				}
				rt.Close()
			}
		})
	}
}

// Once the script is stopped it writes nothing and calls nothing of the host's, whichever
// code runs it: what comes right after the add, with no loop between.
func TestNothingAfterTheBound(t *testing.T) {
	t.Parallel()
	for _, c := range boundCases {
		for name, opts := range map[string][]quickjs.Option{"": nil, " compiled": jitOnTheSpot} {
			t.Run(c.name+name, func(t *testing.T) {
				t.Parallel()
				rt := quickjs.New(opts...)
				defer rt.Close()
				hostaccess.VM(rt).SetJITWarmUp(8, 8)
				h, calls, rounds := apitest.Heap(rt), 0, 400
				if h.Forced() {
					rounds = 30
				}
				if err := rt.Set("host", func() { calls++ }); err != nil {
					t.Fatal(err)
				}
				mustEval(t, rt, fmt.Sprintf(boundScript+`var x, y, keys, far, N = 3, log = {n: 0}
					function make() { %s }
					function add() { %s; log.n++; host() }
					for (let i = 0; i < %d; i++) { make(); add() }`, strings.Replace(c.make, "var ", "", 1), c.add, rounds))
				if calls != rounds {
					t.Fatalf("%d calls of the host's function, want %d", calls, rounds)
				}
				if opts != nil && hostaccess.VM(rt).JITStats().Compiled == 0 {
					t.Skip("no JIT here")
				}
				h.SetMaxElems(mostHere)
				mustEval(t, rt, fmt.Sprintf(`N = %d; make()`, c.holds))
				_, err := rt.Eval(`add()`)
				if !errors.Is(err, quickjs.ErrMemoryLimit) {
					t.Errorf("the add past the bound: %v", err)
				}
				if got := mustEval(t, rt, `log.n`).String(); calls != rounds || got != strconv.Itoa(rounds) {
					t.Errorf("after the stop %d calls of the host's function and %s writes, want %d of each", calls, got, rounds)
				}
			})
		}
	}
}

// What is past the bound with no element for it is as it is anywhere: a property.
func TestStorageBoundSparse(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	apitest.Heap(rt).SetMaxElems(1000)
	for _, c := range [][2]string{
		{`var a = new Array(990).fill(1); a.length = 1005; a.push(7); a.length + ":" + a[1005] + ":" + (1004 in a) + ":" + a[989]`, "1006:7:false:1"},
		{`var a = new Array(990).fill(1); a[1003] = 7; a[1000] = 6; a.length + ":" + a[1003] + ":" + a[1000] + ":" + (995 in a) + ":" + a[989]`, "1004:7:6:false:1"},
		{`var a = new Array(990).fill(1); a.length = 1500; for (let i = 990; i < 1500; i++) a[i] = 2; let s = 0; for (const v of a) s += v; a.length + ":" + s`, "1500:2010"},
		{`var a = []; for (let i = 1500; i-- > 600;) a[i] = 1; let s = 0; for (const v of a) s += v ?? 0; a.length + ":" + s`, "1500:900"},
		{`var a = Array.from({length: 1200}, (_, i) => i); let s = 0; for (const v of a) s += v; a.length + ":" + s`, "1200:719400"},
	} {
		if got, err := rt.Eval("(function() { return eval(" + strconv.Quote(c[0]) + ") })()"); err != nil || got.String() != c[1] {
			t.Errorf("%s: %v, %v, want %s", c[0], got, err, c[1])
		}
	}
}

// The arrays of a literal share their elements until one is written to, or given another
// length: that has a copy of those it has then, and the rest go on with theirs.
func TestLiteralAfterALongLength(t *testing.T) {
	t.Parallel()
	for _, length := range []uint32{2, 3, 4, 100, 70_000, 5e8, 1<<29 - 4, 1<<29 - 3, 4e9, 1<<32 - 1} {
		rt := quickjs.New()
		h := apitest.Heap(rt)
		was := h.MemoryStats().CommittedHeapBytes
		got := mustEval(t, rt, fmt.Sprintf(`function lit() { return [1, 2, 3] }
			lit(); const a = lit(), b = lit()
			a.length = %d; const n = a.length; a[0] = 9; a[1] = "x";
			[n, a[0], a[1], a[2], b, lit()].join()`, length)).String()
		third := "3"
		if length < 3 {
			third = ""
		}
		if want := fmt.Sprintf("%d,9,x,%s,1,2,3,1,2,3", length, third); got != want {
			t.Errorf("of length %d: %s, want %s", length, got, want)
		}
		if more := h.MemoryStats().CommittedHeapBytes - was; more > 4<<20 {
			t.Errorf("of length %d: %d bytes more for three elements", length, more)
		}
		rt.Close()
	}
}

// A host's list is as long as fits, or an error, whatever its length is as 32 bits.
func TestStorageBoundOfAHost(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	apitest.Heap(rt).SetMaxElems(mostHere)
	lengths := []int{mostHere - 1, mostHere, mostHere + 1, 1 << 29}
	if strconv.IntSize == 64 {
		for _, more := range []int{0, 5, mostHere, mostHere + 1} {
			lengths = append(lengths, 1<<(strconv.IntSize/2)+more)
		}
	}
	for _, n := range lengths {
		list := func(name string, v any) {
			err := rt.Set("x", v)
			if n > mostHere {
				if !errors.Is(err, quickjs.ErrMemoryLimit) {
					t.Errorf("%s of %d: %v", name, n, err)
				}
				return
			}
			if err != nil {
				t.Errorf("%s of %d: %v", name, n, err)
			} else if got := mustEval(t, rt, `x.length`).String(); got != strconv.Itoa(n) {
				t.Errorf("%s of %d has %s", name, n, got)
			}
		}
		list("a slice", make([]struct{}, n))
		if n <= mostHere+1 {
			list("bytes", make([]byte, n))
			list("numbers", make([]float64, n))
			vals, err := rt.NewArray(make([]any, n)...)
			if (err == nil) != (n <= mostHere) || err != nil && !errors.Is(err, quickjs.ErrMemoryLimit) {
				t.Errorf("NewArray of %d: %v, %v", n, vals, err)
			}
		}
	}
	if got := mustEval(t, rt, `x.length + [1, 2].concat([3]).length`).String(); got != strconv.Itoa(mostHere+3) {
		t.Errorf("then %s", got)
	}
}
