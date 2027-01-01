package vm

import (
	"strconv"
	"strings"
	"testing"
)

// sites16Body asks each operation that has a cache site an instruction's
// 16 bits name -- named reads, writes, updates and methods, of data,
// accessors and primitives; globals read, written and checked; literals of
// objects and of constants, each made anew; private members read and
// written -- and what throws of them. A ~ is a template's backquote.
const sites16Body = `
	const r = [];
	r.push(o.x, o.x = 2, o.x, o.x += 3, o.x++, ++o.x, o.x -= 1, o.x);
	o.x += 4; o.x++; o.y += i; r.push(o.x, o.y);
	r.push(o.m(5), o.q.m(6), o?.m(7), o.m(...[8]), o.n?.(), o.tag~a~, o.q.k, o.q.k.deep);
	r.push(s.charCodeAt(i), "abc".charCodeAt(i), s.at(0), (5).toFixed(1));
	r.push(o.acc, o.acc = 9, o.none, o.none ??= 3, o.none, delete o.none);
	const { x, y: z, w = 4, ...rest } = o; r.push(x, z, w, Object.keys(rest).length);
	for (let k = 0; k < 2; k++) {
		const a = [1, "b", null], l = { ka: k, kb: 2 }, e = {}; r.push(a.join("-"), l.ka + l.kb, "ka" in e);
		a.push(4); a[0] = 7; l.ka = 9; l.kc = 1; e.ka = 1;
		const p = { ka: k, kb: [1, 1], kc() { return this.ka }, "3": 5 }; r.push(p.kc(), p.kb.length, p[3]);
	}
	r.push(gv, gv = 5, gv, ++gv, typeof gv, typeof nothing);
	try { nothing; r.push("read") } catch (e) { r.push(e.name) }
	try { o.none.deep; r.push("deep") } catch (e) { r.push(e.name) }
	try { o.none.deep = 1; r.push("deep") } catch (e) { r.push(e.name) }
	try { nothing2 = 1; r.push("written") } catch (e) { r.push(e.name) }
	r.push(o instanceof C, #f in o, #f in this);
	r.push(this.#f, this.#f = 6, this.#f += 2, this.#f++, this.#f, this.#m(), typeof this.#m, this.#g, this.#g = 3);
	try { this.#m = 5; r.push("written") } catch (e) { r.push(e.name) }
	try { this.#m += 5; r.push("written") } catch (e) { r.push(e.name) }
	r.push(typeof this.#m);
	return r.join(" ") + " " + log.splice(0).join();`

// sites16Src has ask run sites16Body, at BODY, in a method of a class it
// makes, after statements that take sites, at FILLER, and a read of q,
// which has one where the names after FILLER have none.
const sites16Src = `
	var gv = 1, log = [];
	function make() {
		return class {
			#f = 1; #m() { return "pm" } get #g() { return "pg" } set #g(v) { log.push("set " + v) }
			run(o, C, i, s) { if (!o) o.q; FILLER BODY }
		};
	}
	function ask() {
		const o = { x: 1, y: 1, q: { k: 12, m(v) { return v + 1 } }, m(v) { return v * 2 }, tag(s) { return s[0] + "!" },
			get acc() { return "got" }, set acc(v) { log.push("acc " + v) } };
		gv = 1;
		return new (make())().run(o, Object, 1, "xyz");
	}
	ask() + "|" + ask() + "|" + ask()`

// sites16Want is ask's answer, whatever comes before.
const sites16Want = "1 2 2 5 5 7 6 6 11 2 10 7 14 16  a! 12  121 98 x 5.0 got 9  3 3 true 11 2 4 4 " +
	"1-b- 2 false 0 2 5 1-b- 3 false 1 2 5 1 5 5 6 number undefined ReferenceError TypeError TypeError ReferenceError " +
	"true false true 1 6 8 8 9 pm function pg 3 TypeError TypeError function acc 9,set 3"

// sites16Run holds ask's answer to sites16Want where 66,000 statements,
// filler's of each number, come before it, on the native handlers, on the
// Go table and with the JIT; and to another two evaluations of the class,
// whose private names differ and whose sites are the same.
func sites16Run(t *testing.T, filler func(i int) string) {
	t.Helper()
	var b strings.Builder
	for i := range 66000 {
		b.WriteString(filler(i) + ";")
	}
	src := strings.NewReplacer("BODY", strings.ReplaceAll(sites16Body, "~", "`"), "FILLER", b.String()).Replace(sites16Src)
	for _, c := range []struct {
		name string
		cfg  Config
	}{
		{"native handlers", Config{}.withNative(true)},
		{"Go handlers", Config{}.withNative(false)},
		{"JIT", Config{JIT: true}.withNative(true)},
	} {
		if notBuilt(c.cfg) {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, c.cfg)
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != sites16Want+"|"+sites16Want+"|"+sites16Want {
				t.Errorf("got  %s\nwant %s, three times", got, sites16Want)
			}
		})
	}
}

// A function with more cache sites than 16 bits number, whose operations
// on one name share a site, does what any other does: each operation asks
// what it is allowed itself. A private method's write had shared the
// method's read's site, and replaced the method.
func TestSharedSites(t *testing.T) {
	t.Parallel()
	for name, filler := range map[string]func(i int) string{
		"few sites": func(int) string { return "" },
		"reads":     func(i int) string { return "o.p" + strconv.Itoa(i%50) },
		// The operations asked of below, never run.
		"uses": func(i int) string {
			return "if (!o) { " + []string{"o.x", "o.x = 1", "o.m()", "gv", "gv = 1", "this.#m", "this.#g", "this.#f = 1", "s.charCodeAt(i)", "o.x++"}[i%10] + " }"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sites16Run(t, filler)
		})
	}
}

// A function whose operations have more distinct names, literals and
// constants than 16 bits number sites for, or more sites of an operation
// that shares none, runs as any other: what is past the last site is
// compiled without one. It had been an internal error, "has no register
// code".
func TestNoSiteLeft(t *testing.T) {
	t.Parallel()
	for name, filler := range map[string]func(i int) string{
		"reads":           func(i int) string { return "o.p" + strconv.Itoa(i) },
		"writes":          func(i int) string { return "if (!o) o.p" + strconv.Itoa(i) + " = i" },
		"updates":         func(i int) string { return "if (!o) o.p" + strconv.Itoa(i) + " += i" },
		"methods":         func(i int) string { return "if (!o) o.p" + strconv.Itoa(i) + "()" },
		"globals":         func(i int) string { return "if (!o) p" + strconv.Itoa(i) },
		"global writes":   func(i int) string { return "if (!o) p" + strconv.Itoa(i) + " = r" },
		"objects":         func(i int) string { return "({ p" + strconv.Itoa(i) + ": 1 })" },
		"constant arrays": func(i int) string { return "[" + strconv.Itoa(i) + ", 1]" },
		"keyed stores":    func(i int) string { return "if (!o) o[i] = " + strconv.Itoa(i%9) },
		"instanceof":      func(int) string { return "o instanceof C" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sites16Run(t, filler)
		})
	}
}

// A script of data, a literal of more distinct literals than 16 bits
// number sites for, has every element, the first and the last of them
// among them.
func TestLiteralsPast16BitSites(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ element, want string }{
		{"[%, 1]", "66000 2177967000|0,1|65999,1"},
		{"{ id: %, at: [%, 2] }", "66000 2177967000|0,0,2|65999,65999,2"},
		{"{ p%: % }", "66000 2177967000|0|65999"},
	} {
		t.Run(c.element, func(t *testing.T) {
			t.Parallel()
			var b strings.Builder
			b.WriteString("var data = [")
			for i := range 66000 {
				b.WriteString(strings.ReplaceAll(c.element, "%", strconv.Itoa(i)) + ",")
			}
			b.WriteString("]; function flat(x) { return typeof x === 'object' ? Object.values(x).flatMap(flat) : [x] }" +
				"data.length + ' ' + data.reduce((s, x) => s + flat(x)[0], 0) + '|' + flat(data[0]) + '|' + flat(data[65999])")
			for _, native := range nativeModes {
				r := newTestRuntime(t, Config{}.withNative(native))
				v, err := r.Run(compileForTest(t, b.String()))
				if err != nil {
					t.Fatalf("native handlers %v: %v", native, err)
				}
				if got := r.strGo(v.String()); got != c.want {
					t.Errorf("native handlers %v: got %s, want %s", native, got, c.want)
				}
			}
		})
	}
}
