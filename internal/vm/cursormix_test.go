package vm

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// cursorMixSetup is what the programs cursorMix writes use: src, what a loop, a
// pattern or a spread takes from, of every kind that has a cursor, of n elements;
// hold, step and drain, loops held in the middle by generators, begun, gone on
// with and ended wherever a program says so; pairs, elements that are patterns'
// sources; obj, an object whose getters and keys start others; and fuel, which
// ends a program that runs on.
const cursorMixSetup = `
	var fuel = 0, held = [], shared, out = '', closes = 0;
	const burn = () => { if (--fuel < 0) throw new RangeError('fuel') };
	const upto = (n) => { const a = []; for (let i = 0; i < n; i++) a.push(i); return a };
	const twos = (n) => upto(n).map(i => [i, i + 1]);
	function* made(k, n) { try { for (const x of src(k, n)) { burn(); yield x } } finally { closes++ } }
	function* plain(n) { for (let i = 0; i < n; i++) yield i }
	const byHand = (n, ret) => ({ [Symbol.iterator]() { let i = 0; const it = { next() { return { value: i, done: i++ >= n } } }; if (ret) it.return = function () { closes++; for (const x of src(ret, 1)) closes += 10; return {} }; return it } });
	function src(k, n) {
		burn();
		switch (k) {
		case 0: return upto(n);
		case 1: return new Map(twos(n));
		case 2: return new Set(upto(n));
		case 3: return new Map(twos(n)).keys();
		case 4: return new Map(twos(n)).values();
		case 5: return new Map(twos(n)).entries();
		case 6: return new Set(upto(n)).entries();
		case 7: return new Set(upto(n)).values();
		case 8: return '\u{1F600}123'.slice(0, n && n + 1);
		case 9: return plain(n);
		case 10: return byHand(n, 0);
		case 11: return byHand(n, 1);
		case 12: return byHand(n, 2);
		case 13: { const a = upto(n); delete a[1]; return a }
		case 14: return upto(n).values();
		case 15: return upto(n).entries();
		case 16: return twos(n);
		case 17: return new Uint8Array(upto(n));
		case 18: return made(1, n);
		case 19: return made(0, n);
		case 20: return made(9, n);
		case 21: return new Set([new Map(twos(n)), upto(n), new Set(upto(n))].slice(0, n));
		default: return shared[Symbol.iterator] ? shared : [];
		}
	}
	// A number is a source too, so that an element or a default is a pattern's.
	Number.prototype[Symbol.iterator] = function () { return src(Math.abs(this | 0) % 10, 2)[Symbol.iterator]() };
	const share = (k, n) => { const s = src(k, n); shared = s[Symbol.iterator](); return n };
	const hold = (k, n) => { const it = made(k, n); held.push(it); return str(it.next().value) };
	const step = (i) => { if (!held.length) return 'none'; const r = held[i % held.length].next(); return r.done ? 'done' : str(r.value) };
	const end = (i) => { if (!held.length) return 'none'; const [it] = held.splice(i % held.length, 1); return i & 1 ? str(it.return('r').value) : [...it].map(str).join('.') };
	const str = (x) => {
		if (x === undefined) return 'u';
		if (Array.isArray(x)) return '[' + x.map(str).join() + ']';
		if (typeof x === 'object' && x !== null) return x instanceof Map ? 'M' + x.size : x instanceof Set ? 'S' + x.size : 'o' + Object.keys(x).join();
		return String(x);
	};
	const obj = (k, n) => ({ a: n, get b() { let s = 0; for (const x of src(k, n)) s++; return s }, c: undefined, get d() { return hold(k, n) }, get e() { return src(k, n) }, k0: 1, k1: 2, k2: undefined });
	const key = (k, n) => { let i = 0; for (const x of src(k, n)) if (++i === 2) break; return 'k' + i };
	function run(round, turns) {
		out = ''; held = []; shared = []; closes = 0;
		for (let i = 0; i < turns; i++) {
			fuel = 700;
			try { out += f0(i + round, i % 4) + ';' } catch (e) { out += e instanceof Error ? e.name : '!' + str(e) }
			if (held.length > 9) held.length = 3;
		}
		for (const it of held) { fuel = 50; try { for (const x of it) out += str(x) + '.' } catch (e) { out += e.name } }
		return out + '|' + closes;
	}`

// cursorMix is the functions f0 to f3 of the program seed gives, each calling
// only those after it: loops, patterns and spreads over what src makes, nested by
// their bodies, their defaults, their keys and the getters they read, each of
// which may begin another of the same kind, left by breaks, continues of an outer
// loop, returns and throws.
func cursorMix(seed uint64) string {
	g := &cursorMixer{r: rand.New(rand.NewPCG(seed, 29))}
	for f := range 4 {
		g.f, g.vars, g.loops = f, 0, 0
		fmt.Fprintf(&g.b, "function f%d(i, n) {\nlet s = '';\n", f)
		g.block(4+g.r.IntN(4), 0)
		g.b.WriteString("return s\n}\n")
		fmt.Fprintf(&g.b, "function* g%d(i, n) {\nlet s = '';\n", f)
		g.gen, g.vars, g.loops = true, 0, 0
		g.block(2+g.r.IntN(3), 1)
		g.gen = false
		g.b.WriteString("return s\n}\n")
	}
	return g.b.String()
}

type cursorMixer struct {
	r     *rand.Rand
	b     strings.Builder
	f     int
	vars  int
	loops int
	gen   bool
}

func (g *cursorMixer) one(n int) bool { return g.r.IntN(n) == 0 }

func (g *cursorMixer) pick(choices ...string) string { return choices[g.r.IntN(len(choices))] }

// kind is a kind of src's: most often a Map's or a Set's, whose cursors and an
// array's are one another's.
func (g *cursorMixer) kind() string {
	switch g.r.IntN(5) {
	case 0:
		return "(i + " + strconv.Itoa(g.r.IntN(23)) + ") % 23"
	case 1, 2:
		return strconv.Itoa(1 + g.r.IntN(7))
	default:
		return strconv.Itoa(g.r.IntN(23))
	}
}

func (g *cursorMixer) count() string { return g.pick("0", "1", "2", "3", "n", "n", "i & 1", "i % 3") }

func (g *cursorMixer) source(depth int) string {
	k, n := g.kind(), g.count()
	if depth < 3 {
		switch g.r.IntN(12) {
		case 0:
			return "[" + g.expr(depth+1) + ", " + g.expr(depth+1) + "]"
		case 1:
			return "new Set([" + g.expr(depth+1) + ", " + g.expr(depth+1) + "])"
		case 2:
			return "new Map([[0, " + g.expr(depth+1) + "], [" + g.expr(depth+1) + ", 1]])"
		case 3:
			return "[..." + g.source(depth+1) + "]"
		case 4:
			if g.f < 3 {
				return fmt.Sprintf("g%d(i + 1, %s)", g.f+1+g.r.IntN(3-g.f), n)
			}
		}
	}
	return "src(" + k + ", " + n + ")"
}

func (g *cursorMixer) expr(depth int) string {
	k, n := g.kind(), g.count()
	switch g.r.IntN(12) {
	case 0, 1, 2:
		return "hold(" + k + ", " + g.pick("2", "3", "n") + ")"
	case 3:
		return "step(i)"
	case 4:
		return "end(i)"
	case 5:
		return "key(" + k + ", " + n + ")"
	case 6:
		if g.f < 3 {
			return fmt.Sprintf("f%d(i + 1, %s)", g.f+1+g.r.IntN(3-g.f), n)
		}
	case 7:
		if depth < 3 {
			return "[..." + g.source(depth+1) + "].length"
		}
	case 8:
		return "obj(" + k + ", " + n + ")." + g.pick("b", "d", "e")
	case 9:
		if depth < 3 {
			// A loop in an expression.
			return "(() => { let c = 0; for (const x of " + g.source(depth+1) + ") { c++; " + g.pick("", "if (c === 1) break", "if (c === 2) return x", "s += str(x)") + " } return c })()"
		}
	case 10:
		return "share(" + k + ", " + n + ")"
	}
	return g.pick("i", "n", "'c'", "7")
}

// target is one variable or element a pattern writes, declared where decl says.
func (g *cursorMixer) target(decl bool) string {
	if !decl {
		return g.pick("o.a", "o.b", "o[key("+g.kind()+", 2)]", "o.c")
	}
	g.vars++
	return "v" + strconv.Itoa(g.vars)
}

func (g *cursorMixer) pattern(depth int, decl bool) string {
	var b strings.Builder
	if g.one(5) {
		b.WriteString("{ ")
		for range 1 + g.r.IntN(3) {
			fmt.Fprintf(&b, "%s: %s = %s, ", g.pick("a", "b", "c", "d", "[key("+g.kind()+", 2)]"), g.target(decl), g.expr(depth+1))
		}
		if depth < 2 && g.one(3) {
			fmt.Fprintf(&b, "e: %s, ", g.array(depth+1, decl))
		}
		if g.one(3) {
			b.WriteString("..." + g.target(decl))
		}
		return b.String() + " } = obj(" + g.kind() + ", " + g.count() + ")"
	}
	return g.array(depth, decl) + " = " + g.source(depth+1)
}

func (g *cursorMixer) array(depth int, decl bool) string {
	var b strings.Builder
	b.WriteString("[")
	for range 1 + g.r.IntN(5) {
		switch g.r.IntN(9) {
		case 0:
			b.WriteString(", ")
		case 1:
			if depth < 2 {
				// An element that is a pattern, of its default where the
				// source is done.
				b.WriteString(g.array(depth+1, decl) + " = " + g.source(depth+1) + ", ")
				continue
			}
			fallthrough
		case 2, 3:
			b.WriteString(g.target(decl) + ", ")
		default:
			b.WriteString(g.target(decl) + " = " + g.expr(depth+1) + ", ")
		}
	}
	if g.one(3) {
		b.WriteString("..." + g.target(decl))
	}
	return b.String() + "]"
}

func (g *cursorMixer) block(n, depth int) {
	for range n {
		g.statement(depth)
	}
}

// said is a statement that adds the variables made since from to s.
func (g *cursorMixer) said(from int) {
	g.b.WriteString("s += ")
	for v := from + 1; v <= g.vars; v++ {
		fmt.Fprintf(&g.b, "str(v%d) + ", v)
	}
	g.b.WriteString("' ';\n")
}

func (g *cursorMixer) statement(depth int) {
	from := g.vars
	switch k := g.r.IntN(14); {
	case k < 5 && depth < 3:
		g.loops++
		loop := g.loops
		target := ""
		if g.one(3) {
			target = g.array(1, true)
		} else {
			target = g.target(true)
		}
		fmt.Fprintf(&g.b, "l%d: for (const %s of %s) {\nburn();\n", loop, target, g.source(0))
		g.said(from)
		g.block(1+g.r.IntN(2), depth+1)
		if g.one(3) {
			fmt.Fprintf(&g.b, "if ((i + s.length) %% 3 === %d) %s;\n", g.r.IntN(3), g.pick("break", "continue", "return s", "throw s.length", "break l"+strconv.Itoa(loop)))
		}
		if loop > 1 && depth > 0 && g.one(4) {
			g.b.WriteString("if (s.length > 40) return s;\n")
		}
		g.b.WriteString("}\n")
		g.loops--
	case k < 8:
		g.b.WriteString("{ const " + g.pattern(0, true) + ";\n")
		g.said(from)
		g.b.WriteString("}\n")
	case k == 8:
		g.b.WriteString("{ const o = {}; (" + g.pattern(0, false) + "); s += str(o) + str(o.a) + str(o.b) + ' ' }\n")
	case k == 9 && depth < 3:
		g.b.WriteString("try {\n")
		g.block(2, depth+1)
		if g.one(2) {
			g.b.WriteString("if (i & 1) throw n;\n")
		}
		g.b.WriteString("} catch (e) { if (e instanceof RangeError) throw e; s += '!' + (e instanceof Error ? e.name : e);\n")
		g.block(1, depth+1)
		g.b.WriteString("}")
		if g.one(2) {
			g.b.WriteString(" finally {\n")
			g.block(1, depth+1)
			g.b.WriteString("}")
		}
		g.b.WriteString("\n")
	case k == 10:
		fmt.Fprintf(&g.b, "for (const k in %s) s += k;\n", g.pick("obj(1, n)", "upto(n)", "{ x: 1, y: 2 }"))
	case k == 11 && g.gen:
		g.b.WriteString("yield " + g.expr(1) + ";\n")
	case k == 12 && g.gen:
		g.b.WriteString("s += str(yield* " + g.source(1) + ");\n")
	default:
		g.b.WriteString("s += str(" + g.expr(0) + ") + ' ';\n")
	}
	g.vars = from
}

// cursorMixAgrees runs the program of each of seeds in a runtime made by each of
// makes, and has the answer of each round be the first one's.
func cursorMixAgrees(t *testing.T, seeds []uint64, rounds int, makes ...func(*testing.T) *Runtime) {
	t.Helper()
	for _, seed := range seeds {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()
			program := cursorMixSetup + "\n" + cursorMix(seed)
			var want []string
			for k, made := range makes {
				r := made(t)
				if _, err := r.Run(compileForTest(t, program)); err != nil {
					t.Fatalf("%v\n%s", err, program)
				}
				for round := range rounds {
					v, err := r.Run(compileForTest(t, fmt.Sprintf("run(%d, 12)", round)))
					if err != nil {
						t.Fatalf("runtime %d, round %d: %v", k, round, err)
					}
					got := r.strGo(v.String())
					if k == 0 {
						want = append(want, got)
					} else if got != want[round] {
						t.Fatalf("runtime %d, round %d:\n%s\nwant\n%s\nof\n%s", k, round, got, want[round], cursorMix(seed))
					}
				}
			}
		})
	}
}

// cursorMixSeeds are the seeds of a test's programs: n of them from 1, or those
// that QUICKJS_CURSORMIX=FROM:COUNT names.
func cursorMixSeeds(t *testing.T, n uint64) []uint64 {
	from := uint64(1)
	if s := os.Getenv("QUICKJS_CURSORMIX"); s != "" {
		if _, err := fmt.Sscanf(s, "%d:%d", &from, &n); err != nil {
			t.Fatal(err)
		}
	}
	var seeds []uint64
	for k := range n {
		seeds = append(seeds, from+k)
	}
	return seeds
}

// Loops and patterns that begin others of their kind wherever one may, each with
// a cursor of its own or one another gave back (Runtime.ofLast, genLast), answer
// the same by the native handlers and by Go's, in a plain heap and in those that
// collect at every step and write over what is given back. With -short half of the
// programs run.
func TestCursorMix(t *testing.T) {
	t.Parallel()
	with := func(c testConfig, native bool) func(*testing.T) *Runtime {
		return func(t *testing.T) *Runtime {
			c := c
			return newTestRuntime(t, Config{test: &c}.withNative(native))
		}
	}
	plain := testConfig{heapChecks: &heap.Checks{}}
	makes := []func(*testing.T) *Runtime{with(cursorHeaps["poison"], true), with(cursorHeaps["minors"], true), with(cursorHeaps["steps"], false)}
	for _, native := range nativeModes {
		makes = append([]func(*testing.T) *Runtime{with(plain, native)}, makes...)
	}
	programs := uint64(40)
	if testing.Short() {
		programs = 20
	}
	cursorMixAgrees(t, cursorMixSeeds(t, programs), 3, makes...)
}
