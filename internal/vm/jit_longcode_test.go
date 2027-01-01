//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// longCodeSource is a function of a loop around n statements: a test
// of a's at the loop's top
// that leaves it for the end of the function, a read of o.v whose guard's
// exit is past all the statements -- a string there deoptimizes at the
// top, a string in o.w at the bottom -- branches over a statement each,
// and the loop's back edge across all of them. Element reads and writes
// that have met an array and a typed array have their
// bounds', class's and elements' checks, a write barrier and cold
// stubs each.
func longCodeSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, o, rounds) {\nvar s = 0, t = 0, buf, arr = [1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16], ints = new Int32Array(arr);\nfor (var r = 0; r < rounds; r++) {\nbuf = a < -1 ? ints : arr;\n", name)
	b.WriteString("if (a > 1000) { t = -1; break; }\nvar v = o.v;\n")
	for i := range n {
		switch i % 3 {
		case 0:
			fmt.Fprintf(&b, "s = (s * 31 + v + %d) | 0; buf[s & 15] = s;\n", i)
		case 1:
			fmt.Fprintf(&b, "if (s & %d) { s = (s + a) | 0; } else { s = (s ^ %d) | 0; }\n", 1<<(i%7), i)
		default:
			fmt.Fprintf(&b, "t = (t + buf[(s >> %d) & 15]) | 0;\n", i%5)
		}
	}
	b.WriteString("t = (t + o.w) | 0;\n}\nreturn s + ':' + t;\n}\n")
	// Both kinds met before anything is compiled.
	fmt.Fprintf(&b, "%[1]s(-2, { v: 1, w: 1 }, 1); %[1]s(1, { v: 1, w: 1 }, 1);\n", name)
	return b.String()
}

// longCodeStatements is how many statements the functions have whose jumps the
// tests below put far apart: what they find depends on the jumps' distance
// alone, which the filling gives (mir.Filling), not on the function's length.
// What grows with the length of a program -- a compile's time and memory, one
// after deoptimizations among them -- is TestJITCompileLinear's and
// TestJITCompileWork's.
const longCodeStatements = 300

// longCodeWorkStatements is TestJITCompileWork's long function's statements.
const longCodeWorkStatements = 6000

// longCodeFilling is a filling the long functions are compiled with, and the
// least distance that the loop's back edge, the break at its top and that
// place's guard's way to its exit are then to cross, as the finished code has
// them.
type longCodeFilling struct {
	name  string
	fill  mir.Filling
	least int
}

// longCodeFillings are the distances: past a conditional branch's reach on
// arm64, a megabyte; and past eight of them, where arm64's veneers are
// reached through veneers. With either, every block ends in a jump of its
// own over the filling after it, one to the next block where there was none:
// that jump is one of the cases too, a B across the filling on arm64, and with
// the growing filling a jump at a byte's displacement's reach, and just past
// it, on amd64. Blocks that run on into the next are every other test's
// matter; the growing filling has them beside filled ones.
func longCodeFillings() []longCodeFilling {
	return []longCodeFilling{
		{"1MB", 5 << 18, 1 << 20},
		{"15MB", 15 << 20, 14 << 20},
		{"growing", mir.FillGrowing, 0},
	}
}

// longCodeSpansOf is how far the jumps of code go.
func longCodeSpansOf(code *mir.Code) longCodeSpans {
	var s longCodeSpans
	if code == nil || code.Filled == nil {
		return s
	}
	cold := code.Filled.Cold
	for _, j := range code.Filled.Jumps {
		d := j.To - j.From
		switch {
		case d < 0 && j.From < cold:
			s.back = max(s.back, -d)
		case d < 0 && j.To < cold:
			s.again = max(s.again, -d)
		case j.From < cold && j.To < cold:
			s.ahead = max(s.ahead, d)
		case j.From < cold:
			s.exit = max(s.exit, d)
		}
		// A jump of two bytes reaches 127 past its end.
		switch k := d - 2 - 127; {
		case k > 0 && k <= 16:
			s.past++
		case k == 0:
			s.reach++
		case k < 0 && k > -32:
			s.under++
		}
	}
	return s
}

// longCodeSpans is how far the jumps of a compile's finished code go: the
// farthest back among the blocks, which is the loop's back edge, and the
// farthest ahead, the break's; the farthest from a block to an exit or a cold
// path; and the farthest from one of those back to a block. Then how many go
// as far as a byte's displacement takes a jump on amd64, how many up to
// sixteen bytes farther, and how many less than that by up to 31.
type longCodeSpans struct{ back, ahead, exit, again, reach, past, under int }

func (s longCodeSpans) String() string {
	return fmt.Sprintf("the back edge goes %d, the break %d, a guard's exit %d, a cold path's way back %d; %d jumps at a byte's reach, %d under it, %d past it", s.back, s.ahead, s.exit, s.again, s.reach, s.under, s.past)
}

// check fails where the filling did not put the jumps as far apart as f says.
// enc is what the code was made for: on a CPU whose jumps are padded (PadJCC)
// one is shortened only with sixteen bytes to spare, so that none need be at
// the reach itself.
func (s longCodeSpans) check(t *testing.T, f longCodeFilling, arch string, enc abi.Encoding) {
	t.Helper()
	if min(s.back, s.ahead, s.exit, s.again) < f.least {
		t.Errorf("%s, %s: %v; want %d at least", f.name, arch, s, f.least)
	}
	if f.fill == mir.FillGrowing && arch == "amd64" && (s.past == 0 || s.under == 0 || s.reach == 0 && !enc.PadJCC) {
		t.Errorf("%s, %s: %v; want some of each", f.name, arch, s)
	}
}

// longCodeObject is an object of v and w, given them in that order each time:
// its layout is then the one that the function's calls have taught it.
func longCodeObject(r *Runtime, v, w Value) Value {
	o := Obj(r.NewObject())
	for i, k := range []string{"v", "w"} {
		if err := r.SetProp(o, r.Intern(k), []Value{v, w}[i]); err != nil {
			panic(err)
		}
	}
	return o
}

// A function whose jumps lie across a megabyte of code and across fifteen
// (longCodeFillings), run natively with the collector resting and with it
// marking: through the loop's back edge, the test that leaves it for the
// function's end, a deoptimization at the top and one at the bottom of
// the body, each branching across all of it -- on arm64 through the
// assembler's veneers and branches made of others. Each answer is an
// ordinary call's. How far the jumps go is measured in the code of each
// compile, so that a filling that does nothing fails here.
func TestJITLongCode(t *testing.T) {
	if !jitSSABackend || testing.Short() {
		t.Skip("no SSA backend on this architecture, or short")
	}
	for _, fill := range longCodeFillings() {
		const name = "long"
		src := longCodeSource(name, longCodeStatements)
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", fill.name, marking), func(t *testing.T) {
				if marking {
					jitMarkingForTest(t)
				}
				var spans longCodeSpans
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.fill = fill.fill
					jc.codeHook = func(_ JITFunction, _ []byte, code *mir.Code) { spans = longCodeSpansOf(code) }
				})
				rts := regNativeRuntimes(t, src)
				for _, r := range rts {
					r.jitMemoryLimit = 1 << 36
				}
				call := func(i int, a Value, v, w any) {
					t.Helper()
					valFor := func(rt *Runtime, x any) Value {
						switch u := x.(type) {
						case Value:
							return u
						case string:
							return Str(rt.newString(u))
						}
						panic("unexpected arg")
					}
					args := []Value{a, Undefined, Float(3)}
					args[1] = longCodeObject(rts[1], valFor(rts[1], v), valFor(rts[1], w))
					fn1, _ := rts[1].GetProp(Obj(rts[1].Global()), rts[1].Intern(name))
					want1, err1 := rts[1].Call(fn1, Undefined, args)
					want := regNativeShow(rts[1], want1, err1)
					fn0, _ := rts[0].GetProp(Obj(rts[0].Global()), rts[0].Intern(name))
					args[1] = longCodeObject(rts[0], valFor(rts[0], v), valFor(rts[0], w))
					st := rts[0].RegNativeStats()
					start := time.Now()
					res := rts[0].RegNativeCall(fn0, args, false)
					if res.Skipped != "" || res.Entered < 0 {
						t.Fatalf("%s(%d): not native: %q", name, i, res.Skipped)
					}
					if got := regNativeShow(rts[0], res.Value, res.Err); got != want {
						t.Fatalf("%s(%d): natively %q, called %q", name, i, got, want)
					}
					after := rts[0].RegNativeStats()
					t.Logf("%s(%d): %q, compiled %v, %v; guards %d, hosts %d, interpreted %d", name, i, want, res.Compiled, time.Since(start).Round(time.Millisecond),
						after.Guards-st.Guards, after.Hosts-st.Hosts, after.Interpreted-st.Interpreted)
				}
				// Feedback first, from the interpreter.
				rts[0].jitEnabled = false
				for i := range 2 {
					fn0, _ := rts[0].GetProp(Obj(rts[0].Global()), rts[0].Intern(name))
					if _, err := rts[0].Call(fn0, Undefined, []Value{Float(float64(i)), longCodeObject(rts[0], Float(5), Float(1)), Float(2)}); err != nil {
						t.Fatal(err)
					}
				}
				jitOnAgainForTest(rts[0])
				call(0, Float(7), Float(5), Float(1))
				fn0, _ := rts[0].GetProp(Obj(rts[0].Global()), rts[0].Intern(name))
				cl := rts[0].objFn(fn0.Object()).closure
				e := rts[0].jit.regCache[rts[0].jitRegKeyOf(cl)]
				if e == nil || e.code == nil {
					t.Fatalf("%s: no code", name)
				}
				spans.check(t, fill, runtime.GOARCH, rts[0].jit.enc)
				t.Logf("%s: %d bytes of code; %v", name, e.code.Size(), spans)
				// Counted against the budget, all of it.
				if s := rts[0].jit; e.bytes < e.code.Size() || s.regHeld < e.bytes {
					t.Errorf("%s: %d bytes of code, the entry counts %d, the cache %d", name, e.code.Size(), e.bytes, s.regHeld)
				}
				// The test that leaves the loop, at its top.
				call(1, Float(2000), Float(5), Float(1))
				call(2, Float(9), Float(6), Float(2))
				// A deoptimization at the top, and one at the bottom.
				guards := rts[0].RegNativeStats().Guards
				call(3, Float(9), "x", Float(2))
				call(4, Float(9), Float(6), "y")
				if rts[0].RegNativeStats().Guards == guards {
					t.Errorf("%s: no deoptimization", name)
				}
				// The code made after the deoptimizations too.
				spans.check(t, fill, runtime.GOARCH, rts[0].jit.enc)
			})
		}
	}
}

// The same function's code from arm64's backend on any host, assembled
// with the veneers and branches across it that keep each in reach, and
// from amd64's: compiled for each CPU of jitCPUVariants, whatever the host
// is, each with its jumps as far apart as the filling says.
func TestJITLongCodeCompilesARM64(t *testing.T) {
	if !jitSSABackend || testing.Short() {
		t.Skip("no SSA backend on this architecture, or short")
	}
	const name = "long"
	r := regNativeRuntimes(t, longCodeSource(name, longCodeStatements))[0]
	r.jitMemoryLimit = 1 << 36
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
	r.RegNativeCall(fn, []Value{Float(1), longCodeObject(r, Float(5), Float(1)), Float(2)}, false)
	cl := r.objFn(fn.Object()).closure
	e := r.jit.regCache[r.jitRegKeyOf(cl)]
	if e == nil || e.p == nil {
		t.Fatalf("%s: not lowered", name)
	}
	for _, fill := range longCodeFillings() {
		for _, v := range jitCPUVariants {
			f, err := ssa.BuildWith(e.p, r.jitRegFeedbackFor(cl, e.p))
			if err != nil {
				t.Fatal(err)
			}
			jitRegShape(f, e.p, cl, cl.reg)
			ssa.Optimize(f)
			opts := r.jit.opts
			opts.Fill = fill.fill
			mc, err := v.compile(f, jitEncoding, opts)
			if err != nil {
				t.Fatalf("%s, %s: %v", fill.name, v.name, err)
			}
			spans := longCodeSpansOf(mc)
			spans.check(t, fill, v.arch, v.encoding(jitEncoding))
			t.Logf("%s, %s: %d bytes, %d footprint; %v", fill.name, v.name, len(mc.Bytes), jit.CodeFootprint(mc), spans)
		}
	}
}

// Long code counts against the JIT's budget as any code does: where the
// budget has no room for its footprint, its length among it, it is not
// placed, deferred until the cache lets code go -- no refusal, no mapping
// made -- and placed whole once there is room, the entry counting it all.
func TestJITLongCodeBudget(t *testing.T) {
	if !jitSSABackend || testing.Short() {
		t.Skip("no SSA backend on this architecture, or short")
	}
	const name = "long"
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.fill = 2 << 20 })
	rts := regNativeRuntimes(t, longCodeSource(name, longCodeStatements))
	r := rts[0]
	r.jitMemoryLimit = 1 << 36
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
	r.RegNativeCall(fn, []Value{Float(1), longCodeObject(r, Float(5), Float(1)), Float(2)}, false)
	cl := r.objFn(fn.Object()).closure
	key := r.jitRegKeyOf(cl)
	old := r.jit.regCache[key]
	if old == nil || old.p == nil || old.code == nil {
		t.Fatalf("%s: not compiled", name)
	}
	p := old.p
	rf := r.jitRegFeedbackFor(cl, p)
	f, err := ssa.BuildWith(p, rf)
	if err != nil {
		t.Fatal(err)
	}
	looped := jitRegShape(f, p, cl, cl.reg)
	ssa.Optimize(f)
	mc, err := mir.CompileWith(new(mir.Workspace), f, jitEncoding, r.jit.opts)
	if err != nil {
		t.Fatal(err)
	}
	need := jit.CodeFootprint(mc)
	if need < len(mc.Bytes) || len(mc.Bytes) < 2<<20 {
		t.Fatalf("%d bytes of code, footprint %d", len(mc.Bytes), need)
	}
	s := r.jit
	mapped, _ := s.arena.Mapped()
	e := &jitRegEntry{key: key, p: p, life: s.regLearnedOf(key)}
	// Placed as a compile places it, whose end settles (jitRegCompileFor):
	// a look meanwhile leaves the budget to it (keepWithin).
	s.settleAfter++
	defer func() { s.settleAfter-- }()
	// A budget short of the footprint alone, whatever the cache lets go.
	r.jitMemoryLimit = int64(need - 1)
	if r.jitRegPlace(e, cl.reg, rf, f, mc, looped, nil) || e.code != nil || e.refusal != "" || !e.life.deferred || e.life.generation != s.generation {
		t.Fatalf("no room: placed %v, refusal %q, deferred %v", e.code != nil, e.refusal, e.life.deferred)
	}
	if now, _ := s.arena.Mapped(); now != mapped || s.unavailable {
		t.Fatalf("no room: %d bytes mapped, %d before; unavailable %v", now, mapped, s.unavailable)
	}
	r.jitMemoryLimit = int64(s.held() + need)
	if !r.jitRegPlace(e, cl.reg, rf, f, mc, looped, nil) || e.code == nil || e.refusal != "" || e.life.deferred {
		t.Fatalf("room: placed %v, refusal %q, deferred %v", e.code != nil, e.refusal, e.life.deferred)
	}
	defer e.code.Close()
	if e.bytes != need || e.code.Size() < len(mc.Bytes) {
		t.Fatalf("%d bytes of code placed in %d, the entry counts %d of %d", len(mc.Bytes), e.code.Size(), e.bytes, need)
	}
	if now, _ := s.arena.Mapped(); now < mapped+e.code.Size() {
		t.Fatalf("%d bytes mapped, %d before, %d placed", now, mapped, e.code.Size())
	}
}
