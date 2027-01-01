//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestJITOperatorSweep runs every operator, and every built-in and statement
// that converts its operand, on an operand read from every kind of place
// native code reads one from -- a parameter, a captured variable, a
// property, an element, a typed array, an accessor, arguments -- warmed with
// one kind of value and then called with every other, back and forth, and
// compares each call's answer, what is left in the place and how often a
// conversion ran with the interpreter's. A fault it is there for: ++ of a
// property that held a string, warmed with numbers, had joined the 1 to it.
//
// It takes one form in opSweepEvery of each place, with one kind of value each,
// both by the forms' and the places' numbers; QUICKJS_OPERATOR_SWEEP=1 runs
// every form in every place warmed with every kind, some minutes of all
// CPUs.
func TestJITOperatorSweep(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	full := os.Getenv("QUICKJS_OPERATOR_SWEEP") != ""
	forms := opSweepForms()
	for pi, p := range opSweepPlaces {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			var fns []opSweepFn
			for fi, f := range forms {
				if full {
					for w := range opSweepKinds {
						fns = append(fns, opSweepFn{f, w})
					}
				} else if (fi+pi)%opSweepEvery == 0 {
					fns = append(fns, opSweepFn{f, (fi/opSweepEvery + 3*pi) % opSweepKinds})
				}
			}
			const chunk = 100
			for at := 0; at < len(fns); at += chunk {
				part := fns[at:min(at+chunk, len(fns))]
				if !full {
					opSweepRun(t, pi, part)
					continue
				}
				t.Run(fmt.Sprint(at), func(t *testing.T) {
					t.Parallel()
					opSweepRun(t, pi, part)
				})
			}
		})
	}
}

// opSweepEvery is how many forms the sweep not asked for whole takes one of
// in each place, and opSweepKinds how many values opSweepHarness's kinds has.
const opSweepEvery, opSweepKinds = 4, 20

// opSweepForm is an operation of the sweep: its body, in which L is the place
// and y the other operand, and whether y is read.
type opSweepForm struct {
	body string
	two  bool
}

// opSweepFn is a function of the sweep: a form, and the kind of value it is
// warmed with.
type opSweepFn struct {
	form opSweepForm
	warm int
}

// opSweepSource is the program of fns, their operand at place pi, whose value
// is a line for each answer.
func opSweepSource(pi int, fns []opSweepFn) string {
	p := opSweepPlaces[pi]
	var b strings.Builder
	b.WriteString(opSweepHarness)
	table := "const forms = ["
	for id, fn := range fns {
		src := p.before + " let r; " + p.init + " " + strings.ReplaceAll(fn.form.body, "L", p.load) + " " + p.after
		src = strings.ReplaceAll(src, "f@ =", fmt.Sprintf("F0[%d] =", id))
		b.WriteString(strings.ReplaceAll(src, "@", fmt.Sprint(id)) + "\n")
		table += fmt.Sprintf("[%v, %d],", fn.form.two, fn.warm)
	}
	b.WriteString(table + "];\n" + opSweepDriver)
	return b.String()
}

// opSweepRun runs fns, their operand at place pi, with the JIT and by the
// interpreter.
func opSweepRun(t *testing.T, pi int, fns []opSweepFn) {
	t.Helper()
	p := opSweepPlaces[pi]
	code := compileForTest(t, opSweepSource(pi, fns))
	run := func(cfg Config) ([]string, *Runtime) {
		r := newTestRuntime(t, cfg.withNative(true))
		t.Cleanup(func() { r.Close() })
		if cfg.JIT {
			r.SetJITBackground(false)
			r.SetJITWarmUp(8, 8)
		}
		v, err := r.Run(code)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(r.strGo(v.String()), "\n"), r
	}
	want, _ := run(Config{})
	got, r := run(Config{JIT: true})
	if len(got) != len(want) {
		t.Fatalf("%d answers, the interpreter %d", len(got), len(want))
	}
	bad := 0
	for i := range want {
		if got[i] == want[i] {
			continue
		}
		if bad++; bad <= 10 {
			// An answer begins with its function's number.
			var id int
			fmt.Sscan(want[i], &id)
			t.Errorf("%s: %s: %s, the interpreter %s", p.name, strings.ReplaceAll(fns[id].form.body, "L", p.load), got[i], want[i])
		}
	}
	if bad > 10 {
		t.Errorf("%s: %d answers differ", p.name, bad)
	}
	if r.JITStats().SSAEntries == 0 {
		t.Error("nothing ran natively")
	}
}

// opSweepPlaces are the places the operand is read from: @ is the function's
// number, x and y its arguments, init what puts x in the place, load the
// place, after what tells the answer and what the place holds.
var opSweepPlaces = []struct{ name, before, init, load, after string }{
	{"param", "f@ = function (x, y) {", "", "x", "return tell(r, x) };"},
	{"local", "f@ = function (x, y) {", "let u = x;", "u", "return tell(r, u) };"},
	{"captured", "f@ = function (x, y) {", "let u = x; const c = () => u;", "u", "return tell(r, c()) };"},
	{"upval", "f@ = (() => { let u; return function (x, y) {", "u = x;", "u", "return tell(r, u) } })();"},
	{"gvar", "var g@; f@ = function (x, y) {", "g@ = x;", "g@", "return tell(r, g@) };"},
	{"glet", "let h@; f@ = function (x, y) {", "h@ = x;", "h@", "return tell(r, h@) };"},
	{"prop", "f@ = function (x, y) {", "O.p = x;", "O.p", "return tell(r, O.p) };"},
	{"own", "f@ = function (x, y) {", "const o = { q: 1, p: x };", "o.p", "return tell(r, o.p) };"},
	{"elemk", "f@ = function (x, y) {", "A[1] = x;", "A[1]", "return tell(r, A[1]) };"},
	{"elemv", "f@ = function (x, y) {", "const k = K.k; A[k] = x;", "A[k]", "return tell(r, A[k]) };"},
	{"elems", "f@ = function (x, y) {", "const k = K.s; D[k] = x;", "D[k]", "return tell(r, D[k]) };"},
	{"f64", "f@ = function (x, y) {", "const k = K.k; F[k] = typeof x == 'number' || typeof x == 'string' ? x : 4;", "F[k]", "return tell(r, F[k]) };"},
	{"i32", "f@ = function (x, y) {", "const k = K.k; I[k] = typeof x == 'number' || typeof x == 'string' ? x : 4;", "I[k]", "return tell(r, I[k]) };"},
	{"b64", "f@ = function (x, y) {", "const k = K.k; B[k] = typeof x == 'bigint' ? x : 4n;", "B[k]", "return tell(r, B[k]) };"},
	{"priv", "f@ = (() => { const c = new class { #p = 0; m(x, y) {", "this.#p = x;", "this.#p", "return tell(r, this.#p) } }; return (x, y) => c.m(x, y) })();"},
	{"super", "f@ = (() => { const c = { __proto__: { p: 0 }, m(x, y) {", "Object.getPrototypeOf(this).p = x;", "super.p", "return tell(r, this.p) } }; return (x, y) => c.m(x, y) })();"},
	{"acc", "f@ = function (x, y) {", "G.p = x;", "G.p", "return tell(r, G.p) };"},
	{"args", "f@ = function (x, y) {", "", "arguments[0]", "return tell(r, x) };"},
}

// opSweepSteps is how many of opSweepForms are those of ++ and --, its first.
const opSweepSteps = 8

func opSweepForms() []opSweepForm {
	var fs []opSweepForm
	for _, s := range []string{"++L; r = 0;", "--L; r = 0;", "L++; r = 0;", "L--; r = 0;", "r = ++L;", "r = --L;", "r = L++;", "r = L--;"} {
		fs = append(fs, opSweepForm{s, false})
	}
	add := func(two bool, f string, a ...any) { fs = append(fs, opSweepForm{fmt.Sprintf(f, a...), two}) }
	bin := []string{"+", "-", "*", "/", "%", "**", "&", "|", "^", "<<", ">>", ">>>"}
	for _, o := range bin {
		add(true, "r = L %s y;", o)
		add(true, "r = y %s L;", o)
		add(true, "r = 1; if (L %s y) r = 2;", o)
		add(true, "r = 0; L %s y;", o)
		for _, c := range []string{"1", "(-1)", "31", "0.5", "'s'", "2n"} {
			add(false, "r = L %s %s;", o, c)
		}
		for _, c := range []string{"1", "'s'"} {
			add(false, "r = %s %s L;", c, o)
		}
		add(true, "r = (L %s y) | 0;", o)
		add(false, "r = (L %s 3) | 0;", o)
		add(true, "r = (L %s y) >>> 0;", o)
		add(true, "r = L %s y %s y;", o, o)
		add(true, "r = -(L %s y);", o)
		add(true, "L %s= y; r = 0;", o)
		add(true, "r = (L %s= y);", o)
		for _, c := range []string{"3", "(-1)", "'s'", "0.5"} {
			add(false, "L %s= %s; r = 0;", o, c)
			add(false, "r = (L %s= %s);", o, c)
		}
	}
	for _, o := range []string{"<", "<=", ">", ">=", "==", "!=", "===", "!=="} {
		add(true, "r = L %s y;", o)
		add(true, "r = y %s L;", o)
		add(true, "r = 1; if (L %s y) r = 2;", o)
		add(true, "r = 1; if (!(y %s L)) r = 2;", o)
		add(true, "r = 0; while (L %s y) { if (++r > 2) break }", o)
		for _, c := range []string{"1", "2.5", "'7'", "null", "undefined", "true", "10n", "''"} {
			add(false, "r = L %s %s;", o, c)
			add(false, "r = 1; if (L %s %s) r = 2;", o, c)
		}
	}
	for _, o := range []string{"-", "+", "~", "!", "!!", "typeof ", "void ", "- -", "-+", "~~"} {
		add(false, "r = %sL;", o)
		add(false, "r = 1; if (%sL) r = 2;", o)
	}
	for _, o := range []string{"&&", "||", "??"} {
		add(true, "r = L %s y;", o)
		add(true, "r = y %s L;", o)
		add(true, "L %s= y; r = 0;", o)
		add(true, "r = (L %s= y);", o)
		add(true, "r = 1; if (L %s y) r = 2;", o)
		add(false, "L %s= 3; r = 0;", o)
	}
	for _, s := range []string{"r = '' + L;", "r = L + '';", "r = `a${L}b`;", "r = 1; if (L) r = 2;", "r = L ? 1 : 2;", "r = typeof L == 'string';", "r = typeof L === 'object' ? 1 : 2;",
		"r = L == null ? 1 : 2;", "switch (L) { case 1: r = 1; break; case '7': r = 2; break; case 2.5: r = 3; break; case 5: r = 5; break; default: r = 4 }",
		"switch (L) { case 3: case 4: r = 1; break; case 5: r = 2; break; case 6: r = 3; break; case 0: r = 5; break; default: r = 4 }",
		"switch (L) { case '3': case 'x': r = 1; break; case '': r = 2; break; case '7': r = 3; break; default: r = 4 }",
		"switch (typeof L) { case 'number': r = 1; break; case 'string': r = 2; break; default: r = 4 }", "r = String(L);", "r = Number(L);", "r = isNaN(L);",
		"r = Math.floor(L);", "r = L.length;", "r = L[0];", "r = [L] + '';", "r = 0; for (const c of [L]) r += c;", "r = L.toString();", "r = Math.abs(L);", "r = Math.max(L, 3);",
		"r = L instanceof Object;", "r = 'p' in L;", "r = 0 in L;", "r = L in A;", "r = { a: L }.a;", "r = [1, 2, 3][L];", "r = 'abcdefgh'[L];", "r = 'abcdefgh'.charCodeAt(L);", "r = L.valueOf();", "r = parseInt(L);", "r = Object.is(L, -0);", "r = 0; r += L;", "r = 's'; r += L;", "r = ''; r += L; r += L;", "r = 0; r -= L;",
		"r = [...L].join();", "const [a = 7] = [L]; r = a;", "const { p: a = 7 } = { p: L }; r = a;", "r = ((a = 7) => a)(L);", "const [a = 7, ...b] = L; r = show(a) + b.length;", "const { length: a = 7 } = L; r = a;", "r = Object.keys({ ...L }).join();", "r = Math.max(...[L, 2]);", "r = L?.length;", "r = 0; for (const c in L) r += c;", "r = { [L]: 1 }; r = Object.keys(r).join();",
		"r = delete D[L];", "r = Boolean(L);", "r = BigInt(L);", "r = L.p;", "r = 0; for (const c of L) r += c;"} {
		add(false, "%s", s)
	}
	for _, s := range []string{"r = `${L}${y}`;", "r = L + y + L;", "r = L + y * 2;", "r = L * 2 + y;", "r = L - y - 1;", "r = L * y + L;", "r = Math.max(L, y);", "r = Math.min(L, y);", "r = Math.imul(L, y);", "r = Math.pow(L, y);",
		"r = [1, 2, y][L];", "r = [L, y].join();", "r = [L].indexOf(y);", "r = [L].includes(y);", "r = 0; r += L; r += y;", "r = 's'; r += L; r += y;", "r = L < y && y < 9;", "r = L < y || L > 9;", "r = L < y ? L : y;", "r = 'abc' + L + y;",
		"r = y in L;", "r = L[y];", "r = Object.is(L, y);", "r = (L, y);", "switch (L) { case y: r = 1; break; case 5: r = 2; break; default: r = 3 }", "r = L == y ? 1 : L === y ? 2 : L < y ? 3 : 4;",
		"const [a = y] = [L]; r = a;", "const { p: a = y } = { p: L }; r = a;", "r = [...[L], y].length;"} {
		add(true, "%s", s)
	}
	return fs
}

// opSweepHarness is what the functions share: the places' objects, the kinds
// of values and their names, and a call that gives the answer or the error
// and how often a conversion ran.
const opSweepHarness = `
let log = 0;
const O = { q: 1, p: 0 }, A = [0, 0, 0], K = { k: 1, s: "p" }, D = { q: 1, p: 0 }, F = new Float64Array(3), I = new Int32Array(3), B = new BigInt64Array(3);
let held = 0; const G = { get p() { log += 100; return held }, set p(v) { log += 10000; held = v } };
const kinds = [5, 2.5, -0, NaN, 2147483647, 4294967301, "7", "x", "", " 2.5 ", null, undefined, true, 10n, -3n, { valueOf() { log++; return 3 } }, { toString() { log++; return "4" } }, { [Symbol.toPrimitive](h) { log += h.length; return h == "string" ? "1" : 2n } }, Symbol("q"), [2]];
const names = ["5", "2.5", "-0", "NaN", "2^31-1", "2^32+5", "'7'", "'x'", "''", "' 2.5 '", "null", "undefined", "true", "10n", "-3n", "{valueOf 3}", "{toString '4'}", "{toPrimitive}", "Symbol", "[2]"];
const show = v => { switch (typeof v) { case "symbol": return "sym"; case "object": return v === null ? "null" : "obj" + kinds.indexOf(v); case "function": return "fn"; case "string": return JSON.stringify(v); case "bigint": return v + "n"; default: return Object.is(v, -0) ? "-0" : String(v) } };
function tell(r, u) { return show(r) + "," + show(u) }
const call = function (f, a, b) { log = 0; held = 0; let s; try { s = f(a, b) } catch (e) { s = e.name + ":" + e.message } return s + "/" + log };
const F0 = [];
`

// opSweepDriver warms each function with its kind, calls it with every other
// -- of two operands one other of each -- each time and then a few times
// over, twice, and gives each answer on a line.
const opSweepDriver = `
const out = [];
function warm(f, a, b, n) { let s = ""; for (let i = 0; i < n; i++) s = call(f, a, b); return s }
for (let i = 0; i < forms.length; i++) {
	const f = F0[i], two = forms[i][0], w = forms[i][1], at = i + ", warmed with " + names[w] + ", ";
	for (let phase = 0; phase < 2; phase++) {
		out.push(at + "itself, phase " + phase + ": " + warm(f, kinds[w], kinds[w], 40));
		for (let a = 0; a < kinds.length; a++) {
			const b = two ? (a * 7 + w + phase * 3) % kinds.length : a;
			out.push(at + "of " + names[a] + (two ? " and " + names[b] : "") + ", phase " + phase + ": " + call(f, kinds[a], kinds[b]));
		}
		for (let a = 0; a < kinds.length; a += phase ? 1 : 3) {
			const b = (a * 7 + w) % kinds.length;
			out.push(at + "then " + names[a] + (two ? " and " + names[b] : "") + ", phase " + phase + ": " + warm(f, kinds[a], kinds[b], phase ? 3 : 12));
		}
	}
}
out.join("\n");
`
