//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// A frame the handlers made for a level of native code, given to another
// function deep in the stack, which Go then runs: the stack is walked while
// it runs, and the state each native loop keeps of its top frame is that
// frame's then (stackWalkCheck) -- at the end of a call the handlers made for
// a level (jitInEnd, jitLinkInEnd), whose level is the loop's top frame
// again, and at the end of a level Go unwound (jitLevelEnd), whose frame is
// the other function's. The traces are the interpreter's.
func TestJITLoopStateOfGivenFrames(t *testing.T) {
	t.Parallel()
	const ofHandlersCall = `
	function trace(x) {
		"use strict";
		return new Error("e").stack.split("\n").slice(1, 9).map(l => l.trim().split(" ")[1]).join("/") + x;
	}
	function make(y) { return function given(x, d) { "use strict"; var s = 0; for (var i = 0; i < 400; i++) s += i & 3; if (d > 0) return callee(x, d - 1) + y; return trace(s) + x + y; } }
	function handler(x, d, g) { "use strict"; return g(x, d); }
	function callee(x, d) { var r = ""; for (var i = 0; i < 2; i++) r = handler(x + i, d, make(i)); return r + "."; }
	function root(n) { var s = ""; for (var i = 0; i < n; i++) s = callee(i, 2); return s; }
	function outer(n) { var s = ""; for (var i = 0; i < 3; i++) s = root(n); return s; }
	function deep(d, n) { return d === 0 ? outer(n) : deep(d - 1, n) + ""; }`
	const ofUnwoundLevel = `
	function trace(x) {
		"use strict";
		return new Error("e").stack.split("\n").slice(1, 12).map(l => l.trim().split(" ")[1]).join("/") + x;
	}
	function busy(n) { "use strict"; var a = []; for (var i = 0; i < n; i++) a.push({ i: i, s: "k" + i }); return a.length; }
	function event(x) { "use strict"; walk(); var n = busy(300); for (var i = 0; i < 300; i++) n += i & 1; return trace(n); }
	function keeps(x, d, y) { "use strict"; var s = 0; for (var i = 0; i < arguments.length; i++) s += 1; return s + inner(x, d) + y; }
	function inner(x, d) { "use strict"; return d > 0 ? callee(x, d - 1) + ":" : event(x); }
	function make(y) { return function given(x, d) { "use strict"; var s = 0; for (var i = 0; i < 200; i++) s += i & 3; if (y & 1) return third(x, d, () => s); return inner(x, d) + y; } }
	function third(x, d, f) { "use strict"; return fourth(x, d, f); }
	function fourth(x, d, f) { "use strict"; var s = f(); for (var i = 0; i < 50; i++) s += i & 1; return inner(x, d) + s; }
	function h0(x, d, g) { "use strict"; return g(x, d); }
	function h1(x, d, g) { "use strict"; return keeps(x, d, 7); }
	function h2(x, d, g) { "use strict"; var c = 1; return g(x + c, d); }
	function h3(x, d, g) { "use strict"; return keeps(x + 1, d, "k"); }
	function h4(x, d, g) { "use strict"; return x + "p"; }
	function h5(x, d, g) { "use strict"; return b(x, d, g) + "q"; }
	function b(x, d, g) { var s = 0; for (var i = 0; i < 20; i++) s += i & 1; return c(x, d, g) + s; }
	function c(x, d, g) { "use strict"; return g(x, d); }
	function h6(x, d, g) { "use strict"; return g(x, d); }
	var hs = [h0, h1, h2, h3, h4, h5, h6];
	function callee(x, d) { var r = ""; for (var i = 0; i < 2; i++) r = hs[(x + i) % 7](x + i, d, make(i)); return r + "."; }
	function root(n) { var s = ""; for (var i = 0; i < n; i++) s = callee(i, 2) + s.slice(0, 200); return s; }
	function outer(n) { var s = ""; for (var i = 0; i < 2; i++) s = root(n); return s; }
	function deep(d, n) { return d === 0 ? outer(n) : deep(d - 1, n) + ""; }`
	run := func(t *testing.T, setup, call string, refused []string, warm int, jit, background bool) string {
		r := newTestRuntime(t, Config{JIT: jit}.withNative(jit))
		defer r.Close()
		r.objSetOwnRaw(r.global, r.atoms.intern("walk"), Obj(r.newNativeFunc("walk", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
			r.frameAt(0)
			return Undefined, nil
		})), propDefault)
		if jit {
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(background)
			r.jitTest.noInline = func(*bytecode.Function) bool { return true }
		}
		if _, err := r.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
		var out string
		for i := range 8 {
			if jit && i == warm {
				// The functions the handlers alone run, between levels of
				// native code, their code let go of where they had some.
				for _, name := range refused {
					if e := regEntryNamedForTest(r, name); e != nil {
						r.jit.regLetGo(r.jitRegKeyOf(jitGlobalClosureForTest(r, name)), e)
					}
					jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
				}
			}
			v, err := r.Run(compileForTest(t, call))
			if err != nil {
				t.Fatal(err)
			}
			out = r.strGo(v.String())
		}
		if jit && !background && r.jit.jitInEndRuns == 0 {
			t.Error("no call the handlers made ended in another function")
		}
		return out
	}
	for _, way := range []struct {
		name, setup, call string
		refused           []string
	}{
		{"a call the handlers made", ofHandlersCall, "deep(40, 12)", []string{"handler", "outer"}},
		{"a level Go unwound", ofUnwoundLevel, "deep(40, 40)", []string{"h0", "h1", "h2", "h3", "h4", "h5", "h6", "outer", "third"}},
	} {
		want := run(t, way.setup, way.call, way.refused, 0, false, false)
		for _, background := range []bool{false, true} {
			for _, warm := range []int{0, 2} {
				t.Run(fmt.Sprintf("%s, background %v, warm %d", way.name, background, warm), func(t *testing.T) {
					t.Parallel()
					if got := run(t, way.setup, way.call, way.refused, warm, true, background); got != want {
						t.Errorf("got %s, want %s", got, want)
					}
				})
			}
		}
	}
}

// Functions of one shape -- as many parameters, registers and captures, each
// with a constant and closures of its own -- call each other deep in the
// stack, in tail position and not, so that a frame goes from one to another
// that nothing but its code tells apart: run by a loop's words of the
// function that had it before, it would answer with that one's constants.
// They throw past frames given away and catch what such a frame throws,
// they run some as native code and some by the handlers, and a host stops a
// run while Go runs such a frame and starts another. Every way a loop of
// native code has its frame, or what its frame ended in, run by Go or by
// the loop below it is taken: the ends of a call the handlers made
// (jitInEndRuns), of a level Go unwound (levelGivenRuns, levelTailCalls)
// and of a loop at a header (nestGiven).
func TestJITFrameGivenBetweenLikes(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	programs := 48
	if testing.Short() {
		programs = 16
	}
	var ways [5]uint64
	for seed := range programs {
		src, refused := givenLikesProgram(int64(seed))
		want, _ := givenLikesRun(t, src, refused, seed, 0, false, false)
		for _, warm := range []int{0, 2} {
			for _, stops := range []bool{false, true} {
				got, w := givenLikesRun(t, src, refused, seed, warm, true, stops)
				if got != want {
					t.Errorf("program %d, warm %d, stopped between %v: got %s, want %s\n%s\nby the handlers: %v", seed, warm, stops, got, want, src, refused)
				}
				for i := range ways {
					ways[i] += w[i]
				}
			}
		}
	}
	for i, name := range []string{"a call the handlers made", "a level's frame run again", "a level's call in tail position", "a loop at a header", "a loop at a header"} {
		if ways[i] == 0 {
			countErrorf(t, "no frame of %s ended in another function", name)
		}
	}
	if ways[4] == 0 {
		countErrorf(t, "no run stopped")
	}
	t.Logf("ends in another function, by way: %v; runs stopped: %d", ways[:4], ways[4])
}

// givenLikesProgram is a program of nine functions of one shape and the
// names of those the handlers alone are to run.
func givenLikesProgram(seed int64) (src string, refused []string) {
	rng := rand.New(rand.NewSource(seed))
	const n = 9
	pick := func(of ...string) string { return of[rng.Intn(len(of))] }
	var b strings.Builder
	for i := range n {
		callee := func() string {
			at := rng.Intn(n)
			return pick(fmt.Sprintf("f%d", at), fmt.Sprintf("t[%d]", at), fmt.Sprintf("t[(x + %d) %% %d]", at, n))
		}
		begin := pick("", "walk(); ", "")
		if rng.Intn(4) == 0 {
			begin += fmt.Sprintf("if (x %% 13 === %d) throw c + s; ", rng.Intn(13))
		}
		if rng.Intn(3) == 0 {
			begin += pick("keep.push(() => (c + x) | 0); ", "keep.push(() => (c + s) | 0); ", "keep.push(() => ++c); ")
		}
		begin += pick("", "for (r = 0; r < 60; r++) s = (s + (r & c)) | 0; ")
		var body string
		switch rng.Intn(6) {
		case 0, 1:
			body = fmt.Sprintf("return %s(x + 1, d - 1, (s ^ c) | 0);", callee())
		case 2:
			body = fmt.Sprintf("r = %s(x + 1, d - 1, s); return (r * 31 + c + x + s) | 0;", callee())
		case 3:
			body = fmt.Sprintf("r = %s(x + 2, d - 3, s); return %s((r & 255) + (c & 1), d - 2, (r ^ c) | 0);", callee(), callee())
		case 4:
			body = fmt.Sprintf("try { r = %s(x + 1, d - 2, s); } catch (e) { r = (e ^ c) | 0; } return (r + c * 3 + s) | 0;", callee())
		case 5:
			body = fmt.Sprintf("r = 0; for (i = 0; i < 2; i++) r = (r + %s(x + i, d - 4, (s + c) | 0) + c) | 0; return %s(x & 63, d - 5, r);", callee(), callee())
		}
		fmt.Fprintf(&b, "function f%d(x, d, s) { %svar c = %d, r = 0, i = 0; %sif (d <= 0) return (c + x + s) | 0; %s }\n",
			i, pick(`"use strict"; `, `"use strict"; `, `"use strict"; `, ""), 1000003+7919*i, begin, body)
		if rng.Intn(3) == 0 {
			refused = append(refused, fmt.Sprintf("f%d", i))
		}
	}
	b.WriteString(`var t = [f0, f1, f2, f3, f4, f5, f6, f7, f8], keep = [];
		function kept() { var h = 7, n = keep.length; for (var i = 0; i < n; i++) h = (h * 31 + keep[i]()) | 0; keep = []; return n + ":" + h; }
		function top(x) { var a = []; for (var i = 0; i < 9; i++) { try { a.push(t[i](x + i, 14, i)); } catch (e) { a.push("t" + e); } } a.push(kept()); return a.join(); }
		function deep(d, x) { return d === 0 ? top(x) : deep(d - 1, x) + ""; }`)
	return b.String(), refused
}

// givenLikesRun is what src's runs answer, and how often a frame ended in
// another function by each way. walk reads the stack; stopped between, each
// run is made once more before, which the host stops at one of walk's calls.
func givenLikesRun(t *testing.T, src string, refused []string, seed, warm int, jit, stops bool) (string, [5]uint64) {
	t.Helper()
	r := newTestRuntime(t, Config{JIT: jit}.withNative(jit))
	defer r.Close()
	walks, stopAt, halts := 0, -1, 0
	stopped, stop := context.WithCancel(context.Background())
	stop()
	r.objSetOwnRaw(r.global, r.atoms.intern("walk"), Obj(r.newNativeFunc("walk", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		r.frameAt(0)
		if walks++; walks == stopAt {
			r.SetContext(stopped)
			r.interruptCounter = 1
		}
		return Undefined, nil
	})), propDefault)
	if jit {
		r.jitStress = jitStressConfig{}
		r.SetJITWarmUp(1, 1)
		r.SetJITBackground(seed&2 != 0)
		if seed&1 == 0 {
			r.jitTest.noInline = func(*bytecode.Function) bool { return true }
		}
	}
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for i := range 6 {
		if jit && i == warm {
			for _, name := range refused {
				if e := regEntryNamedForTest(r, name); e != nil {
					r.jit.regLetGo(r.jitRegKeyOf(jitGlobalClosureForTest(r, name)), e)
				}
				jitClosureOfForTest(t, r, name).closureCode.jitRegRefused = true
			}
		}
		call := compileForTest(t, fmt.Sprintf("deep(40, %d)", i*5))
		if stops {
			walks, stopAt = 0, 1+7*i*i
			if _, err := r.Run(call); err != nil {
				halts++
			}
			stopAt = -1
			r.SetContext(context.Background())
			if _, err := r.Run(compileForTest(t, "keep = []")); err != nil {
				t.Fatal(err)
			}
		}
		v, err := r.Run(call)
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString(r.strGo(v.String()) + "\n")
	}
	if !jit {
		return out.String(), [5]uint64{}
	}
	return out.String(), [5]uint64{r.jit.jitInEndRuns, r.jit.levelGivenRuns, r.jit.levelTailCalls, r.jit.nestGiven, uint64(halts)}
}
