//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// keepCellShapes are functions f(x) of n values alive at once, each in a
// keep cell: strings that grow by an append a turn, and those copied
// between the appends; literals; closures; and built-ins' answers.
var keepCellShapes = []struct {
	name, setup string
	body        func(b *strings.Builder, n int)
}{
	{"strings", ``, func(b *strings.Builder, n int) {
		for i := range n {
			fmt.Fprintf(b, "var s%d = '';\n", i)
		}
		b.WriteString("for (var r = 0; r < 8; r++) {\n")
		for i := range n {
			fmt.Fprintf(b, "s%d += x;\n", i)
		}
		b.WriteString("}\nvar t = '';\n")
		for i := range n {
			fmt.Fprintf(b, "t += s%d.length + s%d[%d];\n", i, i, i%8)
		}
		b.WriteString("return t;\n")
	}},
	{"copies", ``, func(b *strings.Builder, n int) {
		b.WriteString("var s = '';\n")
		for i := range n {
			fmt.Fprintf(b, "var t%d = '';\n", i)
		}
		b.WriteString("for (var r = 0; r < 8; r++) {\n")
		for i := range n {
			fmt.Fprintf(b, "if (r & %d) t%d = s;\ns += x;\n", i%7+1, i)
		}
		b.WriteString("}\nvar t = s.length;\n")
		for i := range n {
			fmt.Fprintf(b, "t += t%d.length;\n", i)
		}
		b.WriteString("return t;\n")
	}},
	{"literals", `var last`, func(b *strings.Builder, n int) {
		b.WriteString("var a = null;\n")
		for i := range n {
			fmt.Fprintf(b, "const a%d = [%d, a]; a = a%d;\n", i, i, i)
		}
		// All out of the function's hands, and a built-in run past them:
		// each is an object, read from memory.
		b.WriteString("last = a;\nvar c = Array.of(x.length)[0];\n")
		for i := range n {
			fmt.Fprintf(b, "c += a%d[0];\n", i)
		}
		b.WriteString("return c;\n")
	}},
	{"closures", `var one = [0]`, func(b *strings.Builder, n int) {
		for i := range n {
			fmt.Fprintf(b, "const f%d = () => x + %d; Array.of(f%d);\n", i, i, i)
		}
		b.WriteString("var c = '';\n")
		// Called by a built-in: a script function's call has room to
		// describe no more than 320 values alive over it (abi.MaxRecords).
		for i := range n {
			fmt.Fprintf(b, "c += Array.from(one, f%d)[0];\n", i)
		}
		b.WriteString("return c;\n")
	}},
	{"answers", ``, func(b *strings.Builder, n int) {
		for i := range n {
			fmt.Fprintf(b, "var a%d = Array.of(%d);\n", i, i)
		}
		b.WriteString("var c = 0;\n")
		for i := range n {
			fmt.Fprintf(b, "c += a%d[0];\n", i)
		}
		b.WriteString("return c;\n")
	}},
}

// A function's code has as many keep cells as its values alive at once
// need, slots of its frame, and leaves none of its operations to Go for
// want of one: a function of 255 such values, or 300, or 2,500 -- cells
// past what arm64's loads and stores reach from the operands' register --
// is compiled as often as one of 100, and its runs leave native code no
// more often. Of the 256 cells a function had, each operation past them
// was made by Go at an exit, after which the code had no entry: the
// function was compiled again for each, a loop of 300 strings each
// appended to 97 times. Each answer is the interpreter's.
func TestJITKeepCellsPerValue(t *testing.T) {
	t.Parallel()
	for _, c := range keepCellShapes {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			// What the function of 100 values costs, which each larger one
			// may.
			var builds, exits int
			for _, n := range []int{100, 255, 256, 257, 300, 400, 2500} {
				if n > 400 && (testing.Short() || c.name != "literals" && c.name != "answers") {
					continue
				}
				var b strings.Builder
				b.WriteString(c.setup + "\nfunction f(x) {\n")
				c.body(&b, n)
				b.WriteString("}\n")
				run := `var t = ''; for (var k = 0; k < 40; k++) t = f('abcdefgh') + ':' + f('x' + k); String(t)`
				setup := compileForTest(t, b.String())
				want := newTestRuntime(t, Config{})
				if _, err := want.Run(setup); err != nil {
					t.Fatal(err)
				}
				wv, err := want.Run(compileForTest(t, run))
				if err != nil {
					t.Fatal(err)
				}
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
				nb, keeps := 0, 0
				jitTestSwitch(t, func(jc *jitTestConfig) {
					// The passes' checks of every value at every pass are
					// not what is asked here.
					jc.ssaChecked = false
					jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
						if fn.Name == "f" {
							nb++
						}
					}
				})
				if _, err := r.Run(setup); err != nil {
					t.Fatal(err)
				}
				gv, err := r.Run(compileForTest(t, run))
				if err != nil {
					t.Fatal(err)
				}
				if got, want := gv.String().Go(), wv.String().Go(); got != want {
					t.Fatalf("%d values: %.200s, interpreter %.200s", n, got, want)
				}
				cl := jitGlobalClosureForTest(r, "f")
				e := jitRegOfForTest(r, cl)
				if e == nil || e.code == nil || e.life.ssaStats.entries == 0 {
					t.Fatalf("%d values: f never ran natively: %+v", n, e)
				}
				keeps = e.keeps
				ne := int(e.life.ssaStats.hosts + e.life.ssaStats.guards)
				t.Logf("%d values: %d compiles, %d keep cells, %d entries, %d exits", n, nb, keeps, e.life.ssaStats.entries, ne)
				if n == 100 {
					builds, exits = nb, ne
					continue
				}
				if keeps < n*9/10 {
					t.Errorf("%d values: %d keep cells: the values are not each in one", n, keeps)
				}
				if !regNativeDefault {
					// What a site met is the native handlers' to record:
					// without them the code learns each at an exit.
					continue
				}
				if nb > builds || nb > 2 {
					t.Errorf("%d values: f compiled %d times, %d with 100", n, nb, builds)
				}
				if ne > exits {
					t.Errorf("%d values: f's code left %d times, %d with 100", n, ne, exits)
				}
			}
		})
	}
}

// n arrays alive over a call and summed after it: one compile, and no run
// of its code leaves it, at a count on either side of the 256 cells a
// function had, and of the 320 values its exits' records had room for.
// With 256 cells the code of 276 arrays left at each of the last twenty,
// writing all the others to the frame each time, and ran several times
// slower than the interpreter.
func TestJITArraysAliveOverCall(t *testing.T) {
	t.Parallel()
	for _, call := range []struct {
		name, expr string
		most       int
	}{
		{"built-in", "Array.of(x)[0]", 400},
		// A script function's call describes no more than abi.MaxRecords
		// values alive over it: a function of more is not compiled.
		{"script", "g(x)", 320},
	} {
		for _, n := range []int{268, 276, 320, 400} {
			if n > call.most {
				continue
			}
			t.Run(fmt.Sprintf("%s/%d", call.name, n), func(t *testing.T) {
				t.Parallel()
				var b strings.Builder
				b.WriteString("function g(x) { return x + 1 }\nfunction f(x) {\n")
				for i := range n {
					fmt.Fprintf(&b, "const a%d = [x, %d];\n", i, i)
				}
				fmt.Fprintf(&b, "let t = %s;\n", call.expr)
				for i := range n {
					fmt.Fprintf(&b, "t += a%d[0] + a%d[1];\n", i, i)
				}
				b.WriteString("return t }\nfunction drive(k) { let q = 0; for (let i = 0; i < k; i++) q += f(i); return q }")
				r := jitRuntimeForTest(t, Config{JIT: true})
				r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
				nb := 0
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.ssaChecked = false
					jc.ssaOptimized = func(fn *bytecode.Function, _ *ssa.Func) {
						if fn.Name == "f" {
							nb++
						}
					}
				})
				if _, err := r.Run(compileForTest(t, b.String())); err != nil {
					t.Fatal(err)
				}
				// f(i) is n + 1 times i, the sum of 0 to n-1, and the one
				// g adds.
				const runs = 60
				want := (n+1)*runs*(runs-1)/2 + runs*n*(n-1)/2
				if call.name == "script" {
					want += runs
				}
				for range 2 {
					v, err := r.Run(compileForTest(t, fmt.Sprintf("String(drive(%d))", runs)))
					if err != nil {
						t.Fatal(err)
					}
					if got := v.String().Go(); got != strconv.Itoa(want) {
						t.Fatalf("drive answers %s, want %d", got, want)
					}
				}
				e := jitRegOfForTest(r, jitGlobalClosureForTest(r, "f"))
				if e == nil || e.code == nil || e.life.ssaStats.entries == 0 {
					t.Fatalf("f never ran natively: %+v", e)
				}
				if st := &e.life.ssaStats; nb != 1 || st.hosts != 0 || st.guards != 0 {
					t.Errorf("f compiled %d times, its code left for Go's operations %d times and at guards %d, want 1, 0 and 0", nb, st.hosts, st.guards)
				}
			})
		}
	}
}

// Values in keep cells across exits: a function that makes n closures over
// a binding it goes on changing and n literals, all alive to its end, and
// leaves native code between them -- Go making an operation, a guard
// failing at a turn, a scope's end that closes the closures of a loop's
// turn -- answers as the interpreter does, whether the collector marks or
// not: what each cell held goes to the frame, and is read from there.
func TestJITKeepCellsAcrossExits(t *testing.T) {
	t.Parallel()
	for _, n := range []int{3, 40, 300} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			var b strings.Builder
			b.WriteString(`
				function P() { this.n = 1 }
				P.prototype.parse = function (k, parent) {
					var modifiers = 0
					function isA() { return (modifiers & 2) != 0 || (parent & 2) != 0 }
					function mark() { modifiers |= 1 }
					var acc = 0
					for (var i = 0; i < 4; i++) {
						if (isA()) acc++
						if ((k + i) % 3 == 0) mark()
						modifiers |= i
						acc += this.n + modifiers
					}
					return acc
				}
				function lets(n) { const fs = []; for (let i = 0; i < n; i++) { const j = i * 2; fs.push(() => i + j) } let s = 0; for (const f of fs) s += f(); return s }
				var one = [0], last
				function many(k, o) {
					var m = k, t = ''
`)
			for i := range n {
				fmt.Fprintf(&b, "const f%d = () => m + %d, a%d = [k, { v: %d }];\n", i, i, i, i)
				switch {
				case i == n/3:
					// A shape at some calls that the read has not met.
					b.WriteString("m += o.v;\n")
				case i == n/2:
					// Go's, code of its own.
					b.WriteString("last = [f0, a0]; try { null.x } catch (e) { m += e.message.length }\n")
				case i == 2*n/3:
					// Called by a built-in, as each closure is below.
					b.WriteString("m += Array.from([k % 4], lets)[0];\n")
				}
			}
			for i := range n {
				fmt.Fprintf(&b, "t += Array.from(one, f%d)[0] + a%d[1].v + a%d[0];\n", i, i, i)
				if i == n/2 {
					b.WriteString("m = m + o.w; if (k % 7 == 0) a0[1] = { v: o.w };\n")
				}
			}
			b.WriteString(`return t }
				function drive(n, at) {
					const p = new P(); let s = 0, u = ''
					for (let i = 0; i < n; i++) {
						s += p.parse(i, i & 2) + lets(i % 5)
						u = many(i, i % at == 0 ? { w: 'w', v: 1.5 } : { v: i, w: 2 })
					}
					return s + u
				}`)
			setup := b.String()
			regBothMarking(t, func(t *testing.T) {
				both := jitBothForTest(t, setup)
				r := both.jit
				r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
				for k := range 6 {
					both.agree(t, fmt.Sprintf("drive(24, %d)", 25-4*k))
				}
				for _, name := range []string{"many", "lets"} {
					jitNativeForTest(t, r, name)
				}
			})
		})
	}
}

// A function whose code has n keep cells throws the RangeError of a
// recursion without end at the depth the interpreter does, whatever its
// frame takes, where it calls itself: Go makes the native levels the
// interpreter's frames where the stack ends. Below a built-in's callback
// they stay, with their cells and operands past the registers, and the
// stack ends at up to a tenth fewer calls.
func TestJITKeepCellsRecursionDepth(t *testing.T) {
	t.Parallel()
	for _, how := range []struct{ name, call string }{
		{"call", "f(x + 1)"},
		{"callback", "Array.from(one, () => f(x + 1))[0]"},
	} {
		for _, n := range []int{10, 300, 2500} {
			t.Run(fmt.Sprintf("%s/%d", how.name, n), func(t *testing.T) {
				t.Parallel()
				var b strings.Builder
				b.WriteString("var one = [0], depth = 0, limit = 2, last\nfunction f(x) {\n")
				for i := range n {
					fmt.Fprintf(&b, "var a%d = [x + %d];\n", i, i)
				}
				fmt.Fprintf(&b, "last = a0; depth = x;\nvar t = x < limit ? %s : 0;\n", how.call)
				for i := range n {
					fmt.Fprintf(&b, "t += a%d[0];\n", i)
				}
				b.WriteString(`return t }
					function deep() { limit = 1e9; try { f(0) } catch (e) { return depth + e.name + e.message } finally { limit = 2 } }
					function warm() { var t = 0; for (var i = 0; i < 40; i++) t += f(i % 3); return t }`)
				both := jitBothForTest(t, b.String())
				r := both.jit
				r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
				both.agree(t, "warm()")
				if e := jitRegOfForTest(r, jitGlobalClosureForTest(r, "f")); e != nil && e.code != nil {
					t.Logf("%d values: %d keep cells, %d slots past the registers", n, e.keeps, e.frameEnd())
				} else if n <= 300 {
					t.Errorf("%d values: f has no code", n)
				}
				for range 2 {
					if how.name == "call" {
						both.agree(t, "deep()")
						continue
					}
					var depth [2]float64
					for i, r := range []*Runtime{both.want, both.jit} {
						v, err := r.Run(compileForTest(t, "deep()"))
						if err != nil {
							t.Fatal(err)
						}
						d, ok := strings.CutSuffix(v.String().Go(), "RangeErrormaximum call stack size exceeded")
						if depth[i], err = strconv.ParseFloat(d, 64); !ok || err != nil {
							t.Fatalf("deep: %s", v.String().Go())
						}
					}
					if depth[1] > depth[0] || depth[1] < 0.9*depth[0] {
						t.Errorf("the stack ends %v calls deep, the interpreter's %v", depth[1], depth[0])
					}
				}
			})
		}
	}
}

// What a keep cell held is the collector's once the program lets go of it:
// n objects a host function gave, all alive at once and then dropped, are
// gone while the function that held them still runs, in a loop of native
// code, and after a collection in it: the loop's polls empty the cells
// nothing reads (mir's rehomeDeadKeeps), however many there are.
func TestJITKeepCellsLetGo(t *testing.T) {
	// Serial: forces collections and waits for their count.
	for _, n := range []int{20, 300, 2500} {
		for _, native := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/jit=%v", n, native), func(t *testing.T) {
				// Serial: as the test.
				var b strings.Builder
				b.WriteString("function f(turns) {\nvar t = 0;\n")
				for i := range n {
					fmt.Fprintf(&b, "var a%d = give();\n", i)
				}
				for i := range n {
					fmt.Fprintf(&b, "t += a%d.v;\n", i)
				}
				for i := range n {
					fmt.Fprintf(&b, "a%d = null;\n", i)
				}
				b.WriteString(`
					collect()
					for (var i = 0; i < turns; i++) t = (t + i) & 0xffff
					collect()
					return alive() }`)
				r := newTestRuntime(t, Config{JIT: native})
				defer r.Close()
				jitDefaultsForTest(r)
				r.jitStress.background = false
				r.jitTest.pollSwept = nil
				r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
				// The host's functions do as they are named in the last
				// run alone, the one that counts.
				last := false
				var held []weak.Pointer[Object]
				set := func(name string, f func(r *Runtime) Value) {
					r.global.setOwnRaw(r.atoms.intern(name), Obj(r.newNativeFunc(name, 0,
						func(r *Runtime, _ Value, _ []Value) (Value, error) { return f(r), nil })), propDefault)
				}
				set("give", func(r *Runtime) Value {
					o := r.NewObject()
					o.setOwnRaw(r.atoms.intern("v"), Int32(1), propDefault)
					if last {
						held = append(held, weak.Make(o))
					}
					return Obj(o)
				})
				set("collect", func(r *Runtime) Value {
					if !last {
						return Undefined
					}
					e := gcEpoch.Load()
					runtime.GC()
					for end := time.Now().Add(10 * time.Second); gcEpoch.Load() == e && time.Now().Before(end); {
						time.Sleep(time.Millisecond)
					}
					return Undefined
				})
				set("alive", func(r *Runtime) Value {
					alive := 0
					for _, w := range held {
						if w.Value() != nil {
							alive++
						}
					}
					return Int32(int32(alive))
				})
				if _, err := r.Run(compileForTest(t, b.String())); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Run(compileForTest(t, `for (var i = 0; i < 40; i++) f(300)`)); err != nil {
					t.Fatal(err)
				}
				work := uint64(0)
				if native {
					e := jitNativeForTest(t, r, "f")
					work = e.ssaStats.work
					// Entered at its start, whatever it was judged: calls
					// of the host are most of what the runs above did.
					e.entrySlow = false
				}
				last = true
				v, err := r.Run(compileForTest(t, `f(400000)`))
				if err != nil {
					t.Fatal(err)
				}
				if len(held) != n || v.Number() != 0 {
					t.Errorf("%v of %d objects alive in the loop after they were dropped", v, len(held))
				}
				if native {
					if e := jitNativeForTest(t, r, "f"); r.jit.pollSweeps == 0 || e.ssaStats.work-work < 400000 {
						t.Errorf("f's loop did not run natively, or no poll of it swept: %d, %+v", r.jit.pollSweeps, e.ssaStats)
					}
				}
			})
		}
	}
}
