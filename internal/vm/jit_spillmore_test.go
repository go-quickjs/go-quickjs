//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// spillMoreSource is a function of a loop whose n values are all live at
// once, past every register, so that its code spills most of them, into
// slots of its frame (mir's spillDisp): int32s, which the
// general registers' pass spills first, then references and doubles, whose
// slots are past them. The int32s and most doubles are read first; the
// references and the last keep doubles live on across a collection, whose
// junk reuses what it freed, and a guard that a string deoptimizes, and
// are read after it. No exit or call is made while more than
// abi.MaxRecords values live but where each is in its slot (mir's
// recordRoom), and none while all of them do.
func spillMoreSource(name string, n, keep int) string {
	const refs = 30
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, b, c, o, p, rounds) {\nvar s = 0, z = 0;\nfor (var r = 0; r < rounds; r++) {\n", name)
	ints := n / 3
	for i := range ints {
		fmt.Fprintf(&b, "var i%d = (a * %d + r) | 0;\n", i, i+3)
	}
	for i := range refs {
		fmt.Fprintf(&b, "var o%d = (r + %d) & 1 ? o : p;\n", i, i)
	}
	doubles := n - ints - refs
	for i := range doubles {
		fmt.Fprintf(&b, "var d%d = a * %d + b + r;\n", i, i+1)
	}
	for i := range ints {
		fmt.Fprintf(&b, "s = s * 0.5 + i%d;\n", i)
	}
	for i := range doubles - keep {
		fmt.Fprintf(&b, "s = s * 0.5 + d%d;\n", i)
	}
	b.WriteString("collect(); junk();\nz = c + 1;\n")
	for i := range refs {
		fmt.Fprintf(&b, "s = s * 0.5 + (typeof o%d === 'string' ? o%d.length : o%d.v);\n", i, i, i)
	}
	for i := doubles - keep; i < doubles; i++ {
		fmt.Fprintf(&b, "s = s * 0.5 + d%d;\n", i)
	}
	b.WriteString("}\nreturn z + ':' + s;\n}\n")
	return b.String()
}

const spillMoreHelpers = `
function junk() { var t = []; for (var i = 0; i < 3000; i++) t.push({ v: -i, w: 'junk' + i }); return t.length }
`

// spillMoreObject is {v: 100 + i}, made in r.
func spillMoreObject(r *Runtime, i int) Value {
	o := Obj(r.NewObject())
	if err := r.SetProp(o, r.Intern("v"), Float(float64(100+i))); err != nil {
		panic(err)
	}
	return o
}

// spillMoreCollect defines collect, a collection, in r.
func spillMoreCollect(r *Runtime) {
	r.objSetOwnRaw(r.global, r.atoms.intern("collect"), Obj(r.newNativeFunc("collect", 0,
		func(*Runtime, Value, []Value) (Value, error) {
			runtime.GC()
			return Undefined, nil
		})), propDefault)
}

// Functions whose values need about 1,400 and 6,700 spill slots compile
// and run natively from their register code, their slots in the frame past
// its values (mir's spillDisp), with the collector idle and marking:
// references live in those slots across a collection, and a
// deoptimization with values live in them, the exit reading them. Each
// answer is an ordinary call's.
func TestJITSpillMore(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	sizes := []int{1000, 5000}
	if testing.Short() {
		sizes = sizes[:1]
	}
	for _, n := range sizes {
		name := fmt.Sprintf("spill%d", n)
		src := spillMoreHelpers + spillMoreSource(name, n, 150)
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("reg/%d/marking=%v", n, marking), func(t *testing.T) {
				if marking {
					jitMarkingForTest(t)
				}
				spills := 0
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.codeHook = func(f JITFunction, _ []byte, c *mir.Code) {
						if f.Name == name {
							spills = max(spills, c.Spills)
						}
					}
				})
				rts := regNativeRuntimes(t, src)
				for _, r := range rts {
					spillMoreCollect(r)
					r.jitMemoryLimit = 1 << 36
				}
				for i, c := range []any{Float(7), Float(9), "q"} {
					makeArgs := func(rt *Runtime) []Value {
						cv, ok := c.(Value)
						if !ok {
							cv = Str(rt.newString(c.(string)))
						}
						return []Value{Float(1.25 + float64(i)), Float(0.5), cv, spillMoreObject(rt, i), Str(rt.newString("pp" + fmt.Sprint(i))), Float(2)}
					}
					fn0, _ := rts[0].GetProp(Obj(rts[0].Global()), rts[0].Intern(name))
					guards := rts[0].RegNativeStats().Guards
					res := rts[0].RegNativeCall(fn0, makeArgs(rts[0]), false)
					if res.Skipped != "" || res.Entered < 0 {
						t.Fatalf("%s: not native: %q", name, res.Skipped)
					}
					got := regNativeShow(rts[0], res.Value, res.Err)
					if i == 2 && rts[0].RegNativeStats().Guards == guards {
						t.Errorf("%s: no deoptimization at the string", name)
					}
					fn1, _ := rts[1].GetProp(Obj(rts[1].Global()), rts[1].Intern(name))
					v, err := rts[1].Call(fn1, Undefined, makeArgs(rts[1]))
					if want := regNativeShow(rts[1], v, err); got != want {
						t.Fatalf("%s(%d): natively %q, called %q", name, i, got, want)
					}
				}
				if spills < n/2 {
					t.Errorf("%s: %d spill slots, want at least %d", name, spills, n/2)
				} else {
					t.Logf("%s: %d spill slots", name, spills)
				}
			})
		}
	}
}

// A function whose values need some 13,000 spill slots compiles, with
// amd64's backend and arm64's, on any host: past 4,096 slots beyond the
// context's own, arm64 adds to SpillMore's address in steps. Its code is
// past 1 MB, which is placed as any code is (TestJITLongCode, which runs
// code of that length); here it is compiled only. Its frame states share
// their slots (TestJITSpillStatesLinear), so the two builds of it take
// memory linear in its length.
func TestJITSpillMoreCompiles(t *testing.T) {
	if !jitSSABackend || testing.Short() {
		t.Skip("no SSA backend on this architecture, or short")
	}
	const n = 10000
	name := fmt.Sprintf("spill%d", n)
	rts := regNativeRuntimes(t, spillMoreHelpers+spillMoreSource(name, n, 150))
	r := rts[0]
	spillMoreCollect(r)
	r.jitMemoryLimit = 1 << 36
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
	r.RegNativeCall(fn, []Value{Float(1.25), Float(0.5), Float(7), spillMoreObject(r, 0), Str(r.newString("pp")), Float(2)}, false)
	cl := r.objFn(fn.Object()).closure
	e := r.jit.regCache[r.jitRegKeyOf(cl)]
	if e == nil || e.p == nil {
		t.Fatalf("%s: not lowered", name)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		f, err := ssa.BuildWith(e.p, r.jitRegFeedbackFor(cl, e.p))
		if err != nil {
			t.Fatal(err)
		}
		jitRegShape(f, e.p, cl, cl.reg)
		ssa.Optimize(f)
		compile := mir.CompileAMD64
		if arch == "arm64" {
			compile = mir.CompileARM64
		}
		mc, err := compile(f, jitEncoding)
		if err != nil {
			t.Fatalf("%s: %v", arch, err)
		}
		if mc.Spills < n {
			t.Errorf("%s: %d spill slots, want at least %d", arch, mc.Spills, n)
		}
		t.Logf("%s: %d spill slots, %d bytes", arch, mc.Spills, len(mc.Bytes))
	}
}

// A function's compile takes memory linear in its size, however many
// values its states name: the states of a function of n values live at
// once and an exit at each of its instructions share their slots
// (internal/jit/ssa's slots.go) rather than each name all n, which had
// made a compile of 13,000 slots take some seven gigabytes. Eight times
// the values take some eight times the memory, not sixty-four.
func TestJITSpillStatesLinear(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	alloc := func(n int) uint64 {
		name := fmt.Sprintf("spill%d", n)
		rts := regNativeRuntimes(t, spillMoreHelpers+spillMoreSource(name, n, 150))
		r := rts[0]
		spillMoreCollect(r)
		r.jitMemoryLimit = 1 << 36
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		r.RegNativeCall(fn, []Value{Float(1.25), Float(0.5), Float(7), spillMoreObject(r, 0), Str(r.newString("pp")), Float(2)}, false)
		cl := r.objFn(fn.Object()).closure
		e := r.jit.regCache[r.jitRegKeyOf(cl)]
		if e == nil || e.p == nil {
			t.Fatalf("%s: not lowered", name)
		}
		var ms runtime.MemStats
		// Go's alone: a compile makes nothing of the engine's.
		runtime.ReadMemStats(&ms)
		before := ms.TotalAlloc
		f, err := ssa.BuildWith(e.p, r.jitRegFeedbackFor(cl, e.p))
		if err != nil {
			t.Fatal(err)
		}
		jitRegShape(f, e.p, cl, cl.reg)
		ssa.Optimize(f)
		if _, err := mir.CompileAMD64(f, jitEncoding); err != nil {
			t.Fatal(err)
		}
		runtime.ReadMemStats(&ms)
		return ms.TotalAlloc - before
	}
	small, big := alloc(500), alloc(4000)
	t.Logf("500 values: %.1f MB, 4,000: %.1f MB", float64(small)/(1<<20), float64(big)/(1<<20))
	if big > 12*small {
		t.Errorf("eight times the values took %.1f times the memory", float64(big)/float64(small))
	}
}

// frameSpillsSource is functions whose values outnumber the registers,
// so that their code keeps some in spill slots of its frame (mir's
// spillDisp), and that Go reads or writes there: at an exit (exitsAt's
// deoptimization, a string past numbers), from a loop entered at its
// header (osr), at a throw a call of Go makes that the function's handler
// takes (caught), across a generator's yields as a loop's step resumes it
// (gen), and as a call of Go's operand (gocall, Math.pow of a spilled
// value). vals is the values each keeps live.
func frameSpillsSource(vals int) string {
	var b strings.Builder
	decl := func(p string) {
		for i := range vals {
			fmt.Fprintf(&b, "var %s%d = a * %d + %d;\n", p, i, i+1, i)
		}
	}
	sum := func(p string) {
		for i := range vals {
			fmt.Fprintf(&b, "s = s * 0.5 + %s%d;\n", p, i)
		}
	}
	b.WriteString("function exitsAt(a, x) {\nvar s = 0;\n")
	decl("e")
	b.WriteString("s += x * 2;\n")
	sum("e")
	b.WriteString("return s;\n}\n")
	b.WriteString("function osr(a, n) {\nvar s = 0;\n")
	decl("o")
	b.WriteString("for (var i = 0; i < n; i++) { s = (s + i * a) % 1000003; }\n")
	sum("o")
	b.WriteString("return s;\n}\n")
	b.WriteString("function caught(a, o) {\nvar s = 0;\n")
	decl("c")
	b.WriteString("try { s += o.p.q; } catch (e) { s += 1; }\n")
	sum("c")
	b.WriteString("return s;\n}\n")
	b.WriteString("function* gen(a) {\nvar s = 0;\n")
	decl("g")
	b.WriteString("for (var k = 0; k < 3; k++) { yield s + k; }\n")
	sum("g")
	b.WriteString("yield s;\n}\n")
	b.WriteString("function genSum(a) { var t = 0; for (var v of gen(a)) t += v; return t; }\n")
	b.WriteString("function gocall(a) {\nvar s = 0;\n")
	decl("p")
	b.WriteString("s += Math.pow(p0, 2) + Math.atan2(p1, p2);\n")
	sum("p")
	b.WriteString("return s;\n}\n")
	b.WriteString(`function main(r) {
	var out = [];
	for (var i = 0; i < 12; i++) {
		out.push(exitsAt(1.5 + i, r > 2 && i == 11 ? "s" : i));
		out.push(caught(0.25 * i, i % 3 ? {p: {q: i}} : {}));
		out.push(genSum(i + 0.5));
		out.push(gocall(i + 0.75));
	}
	out.push(osr(1.25 + r, 3000));
	return out.join(",");
}
`)
	return b.String()
}

// Go reads and writes the spill slots a frame keeps past its values where
// native code keeps them (abi.ExitFrame's SpillBase, GoCallArg's frame
// offsets): at an exit, from a loop entered at its header, at a throw
// caught natively, across a generator's yields and as a call of Go's
// operand (frameSpillsSource), with the collector idle and marking. Each
// answer is the interpreter's, and each function's code spills.
func TestJITFrameSpillsReadByGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			spills := map[string]int{}
			var mu sync.Mutex
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.codeHook = func(f JITFunction, _ []byte, c *mir.Code) {
					mu.Lock()
					spills[f.Name] = max(spills[f.Name], c.Spills)
					mu.Unlock()
				}
			})
			rts := regNativeRuntimes(t, frameSpillsSource(40))
			rts[0].SetJITWarmUp(1, 1)
			for round := range 5 {
				var got [2]string
				for i, r := range rts {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("main"))
					v, err := r.Call(fn, Undefined, []Value{Float(float64(round))})
					got[i] = regNativeShow(r, v, err)
				}
				if got[0] != got[1] {
					t.Fatalf("round %d: with the JIT %.300q, without %.300q", round, got[0], got[1])
				}
			}
			mu.Lock()
			defer mu.Unlock()
			for _, name := range []string{"exitsAt", "osr", "caught", "gen", "gocall"} {
				if spills[name] == 0 {
					t.Errorf("%s's code spills nothing: %v", name, spills)
				}
			}
		})
	}
}

// A native call's callee that breaks a dependency of its caller's code --
// an accessor defined and deleted on the prototype the caller's inlined
// construction adds its properties on -- returns into the caller's lazy
// exit, which Go makes the caller's frame of from the call's state
// (jitLazyLeft): the call's operands, spill slots among them, where the
// code kept them as it called. f, called natively by run with its
// parameters alone, keeps x1 in a spill slot across hook's call; read once
// Go had readied f's frame for the interpreter, which moves its operands'
// first past every register (jitRegExpanded), x1 was the slot of another
// value there, and sink was given a number.
func TestJITLazyExitReadsTheCallsSpills(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function P(a, b) { this.a = a; this.b = b }
var log = ''
function hook(i, at) {
	if (i === at + 1) {
		Object.defineProperty(P.prototype, 'd', { get() { return 5 }, configurable: true })
		delete P.prototype.d
	}
}
function sink(o) { log += typeof o === 'object' ? 'o' : typeof o + o }
function f(i, at, c) {
	let x0 = new P(i, 1), x1 = { a: 1, b: 2 }, x2 = new P(0, i), n0 = 0, n1 = 1, n2 = 2
	if (i === at) return 0
	for (let j2 = 0; j2 < 4; j2++) {
		hook(i, at)
		if (i & 1) {
			sink(x1)
			for (let j3 = 0; j3 < 3; j3++) {
			}
		}
	}
}
function run(n, at, c) {
	log = ''
	for (let i = 0; i < n; i++) f(i, at, c)
	return log
}`
	var rounds []string
	for range 10 {
		rounds = append(rounds, "run(30, -5, 0)", "run(30, -5, 1)")
	}
	rounds = append(rounds, "run(30, 14, 0)", "run(30, 16, 0)", "run(30, 18, 0)")
	r := jitAgreesForTestWith(t, jitStressConfig{}, src, rounds...)
	if r.RegNativeStats().Entries == 0 {
		t.Fatal("no native code entered")
	}
}
