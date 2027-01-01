//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// Where Go finds no frame of the calling level's for a comparison or an
// operator native code left to it, it runs nothing: the level leaves at the
// call's exit, which makes the rest on the frame it writes, or on the
// inlined callee's it makes, from the operands as far as they are
// converted. Each conversion is called once, in order, and sees the stack
// the interpreter has, a comparison a conversion's script makes meanwhile,
// left so itself, among them; a throw goes to the frame's handler; a branch
// goes both ways; a postfix step writes both its registers.
func TestJITCompareLeftToItsExit(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// What this tests is reached with the native handlers alone.
	nativeForTest(t, true)
	const setup = `
		var log = [], tracing = false;
		function note(n) { if (tracing) log.push(n + new Error().stack.split("\n").slice(2).map(l => l.trim().replace(/^at (\S+).*?(:\d+:\d+).*$/, "$1$2")).join("<")) }
		class Num { constructor(n) { this.n = n } valueOf() { note("n"); return this.n } }
		class Late { constructor(n) { this.n = n } valueOf() { note("l"); return {} } toString() { note("s"); return String(this.n) } }
		class Prim { constructor(n) { this.n = n } [Symbol.toPrimitive](h) { note(h); return this.n } }
		class Getter { constructor(n) { this.n = n } get valueOf() { note("g"); return () => this.n } }
		function under(a, b) { let n = 0; for (let i = 0; i < 2; i++) if (a < b) n += i + 1; return n }
		function once(a, b) { let n = 0; for (let i = 0; i < 2; i++) n += i; if (a < b) n += 3; return n }
		class Nests { constructor(n) { this.n = n } valueOf() { note("u"); under(new Num(this.n), new Getter(6)); once(new Late(2), twist); return this.n } }
		class Under { constructor(n) { this.n = n } get valueOf() { note("U"); once(new Getter(this.n), new Num("6")); return () => { under(new Num("7"), new Getter(1)); once(new Num(7), new Getter(1)); return this.n } } }
		class Throws { constructor(n) { this.n = n } valueOf() { note("t"); if (tracing) throw new Error("no " + this.n); return this.n } }
		const twist = new Proxy({}, { get(t, k) { note(String(k)); return k === "valueOf" ? () => 4 : undefined } });
		var uses = [], pairs = [];
		function pair(v, w) { pairs.push([v, w]) }
		pair(new Num(3), new Num(5)); pair(new Num(5), new Num(3)); pair(new Num("3"), new Late(5)); pair(new Late(3), new Num(5));
		pair(new Prim("a"), new Num(7)); pair(new Num(1), new Throws(2)); pair(new Throws(1), new Num(2)); pair(new Num(1), new Getter(9));
		pair(new Getter("x"), new Getter(2)); pair(new Late(8), twist); pair(twist, new Num(2)); pair(new Num(3n), new Num(5n));
		pair(new Prim(7n), new Late("5")); pair(new Num(2), new Num(3n)); pair(new Num(4), 4); pair("4", new Late(4)); pair(new Prim({}), new Num(1));
		pair(new Nests(3), new Under(5)); pair(new Under("5"), new Nests(3)); pair(new Nests("2"), new Throws(2));
		function warmUnder() { for (let i = 0; i < 400; i++) { under(new Num(i), new Getter(i)); once(new Late(i), new Getter(i)) } }`
	levels := []struct{ name, inlined, src string }{
		{"own", "", `function live(v, w) { let r = ""; for (let i = 0; i < 2; i++) { USE } return r }`},
		{"callee", "", `function low(v, w, i) { let r = ""; USE; return r } function live(v, w) { let r = ""; for (let i = 0; i < 2; i++) r += low(v, w, i); return r }`},
		{"deep", "", `function low(v, w, n) { if (n) return low(v, w, n - 1) + "."; let r = ""; USE; return r } function live(v, w) { return low(v, w, 4) }`},
		{"inlined", "use mid ", `function use(v, w) { let r = ""; USE; return r } function mid(v, w) { return use(v, w) + "." }
			function live(v, w) { let r = ""; for (let i = 0; i < 2; i++) r += mid(v, w); return r }`},
		{"inlined below a call", "use ", `function use(v, w) { let r = ""; USE; return r } function low(v, w) { return use(v, w) + "." }
			function live(v, w) { let r = ""; for (let i = 0; i < 2; i++) r += low(v, w); return r }`},
		{"a callback", "cb ", `function live(v, w) { let r = ""; [1, 2].forEach(function cb(i) { USE }); return r }`},
		{"a construction", "Made ", `function Made(v, w) { let r = ""; USE; this.r = r } function live(v, w) { return new Made(v, w).r }`},
	}
	uses := []struct{ name, src string }{
		{"<", "if (v < w) r += 1; else r += 2"}, {"not >=", "if (!(v >= w)) r += 1; else r += 2"}, {"==", "if (v == w) r += 1; else r += 2"},
		{"a value", "r += v > w"}, {"+", "r += v + w"}, {"-", "r += v - w"}, {"%", "r += v % w"}, {"**", "r += v ** w"}, {"|", "r += (v | w)"},
		{"-v", "r += -v"}, {"v++", "let q = v; r += q++; r += typeof q + q"}, {"--w", "let q = w; r += --q"}, {"+ string", `r += "<" + v + w + ">"`},
		{"caught", "try { r += v * w } catch (e) { r += e.message }"}, {"caught <", "try { if (v < w) r += 1; else r += 2 } catch (e) { r += e.message }"},
		{"a loop", "while (v < w) { r += 1; if (r.length > 4) break }"},
	}
	// The uses in which native code left something to Go: all but those it
	// makes itself or leaves whole to an exit.
	var met atomic.Int64
	t.Cleanup(func() {
		if n := met.Load(); n < int64(len(levels)*len(uses)*3/4) {
			t.Errorf("a frame refused in %d of %d uses", n, len(levels)*len(uses))
		}
	})
	for _, level := range levels {
		for _, use := range uses {
			t.Run(level.name+"/"+use.name, func(t *testing.T) {
				t.Parallel()
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.noInline = func(fn *bytecode.Function) bool { return !strings.Contains(level.inlined, fn.Name+" ") }
				})
				src := setup + strings.Replace(level.src, "USE", use.src, 1) + `
					function one(v, w) { try { return live(v, w) } catch (e) { return "threw " + e.message } }
					function warm() { for (let i = 0; i < 40; i++) for (const p of pairs) one(p[0], p[1]) }
					function go() { tracing = true; log = []; const r = pairs.map(p => one(p[0], p[1])); tracing = false; return r.join() + "\n" + log.join("\n") }`
				answer := func(native, every bool) (string, int) {
					r := jitRuntimeForTest(t, Config{JIT: native})
					if native {
						r.SetJITWarmUp(8, 8)
						r.jitBackground = jitOnSpot
					}
					if _, err := r.Run(compileForTest(t, src)); err != nil {
						t.Fatal(err)
					}
					if _, err := r.Run(compileForTest(t, `warmUnder(); warm()`)); err != nil {
						t.Fatal(err)
					}
					asked, refused := 0, 0
					jitNoFrames.Store(r, &jitNoFrame{ask: func() bool {
						if asked++; every || asked%2 == 0 {
							refused++
							return true
						}
						return false
					}})
					defer jitNoFrames.Delete(r)
					v, err := r.Run(compileForTest(t, `go()`))
					if err != nil {
						t.Fatal(err)
					}
					if n := r.JITStats().Unframed; n[0]+n[1] != uint64(refused) {
						t.Errorf("%d counted as found no frame, %d refused one", n[0]+n[1], refused)
					}
					return r.strGo(v.String()), refused
				}
				want, _ := answer(false, true)
				for _, every := range []bool{true, false} {
					got, refused := answer(true, every)
					if got != want {
						t.Errorf("every %v:\n%s", every, jitFirstDiffForTest(got, want))
					}
					if every && refused != 0 {
						met.Add(1)
					}
				}
			})
		}
	}
}

// jitFirstDiffForTest is the first line in which got is not want.
func jitFirstDiffForTest(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range g {
		if i >= len(w) || g[i] != w[i] {
			x := "none"
			if i < len(w) {
				x = w[i]
			}
			return fmt.Sprintf("line %d of %d, %d wanted:\n%.600s\nwant\n%.600s", i, len(g), len(w), g[i], x)
		}
	}
	return fmt.Sprintf("%d lines, want %d", len(g), len(w))
}
