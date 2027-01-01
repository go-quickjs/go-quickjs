//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitRunUnderWay is the context of the innermost run whose call of Go is
// under way: nil where there is none, or its call is one the handlers run
// (jitIn).
func jitRunUnderWay(r *Runtime) *abi.Context {
	s := r.jit
	if s == nil {
		return nil
	}
	for i := min(s.ctxTop, len(s.ssaCtxs), len(s.regRuns)) - 1; i >= 0; i-- {
		c := s.ssaCtxs[i]
		if s.regRuns[i].f == nil || c.ViewOf != 0 {
			continue
		}
		for at := s.jitInL; at != 0; {
			in := (*abi.InWords)(nativePtr(&at))
			if at = in.InPrevL; c.In != 0 && in == c.Ins() {
				return nil
			}
		}
		return c
	}
	return nil
}

// TestJITAnswerUnderAView holds a call of Go a native callee's level makes
// to writing its answer to the callee's keep cell whatever was made of the
// levels while the call ran: with a view of the level made during it, which
// gives the run's context its own level's window and operands' first back
// (jitTopViews, jitLevelViewsWalk), the answer went to a slot of the
// caller's frame (jitGoKept) -- the count of the caller's loop, or a value
// it keeps -- and the callee read what its cell held before. The view is
// left standing, made twice, ended before the answer is written, or not
// made; the call answers, throws to the callee's handler, reads an operand
// after script has run, or makes Go run script by every kind of call; the
// callee is the run's own level, where no view is made and nothing moves,
// one of several levels or of ten thousand (TestJITAnswerUnderADeepView), a
// generator's among them, or the callee of a level the handlers' bridge
// entered. Every answer is the interpreter's, in as many calls, and the cell
// is one place throughout.
func TestJITAnswerUnderAView(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitAnswersUnderViews(t, func(call, level string) bool { return level != tenThousandLevels })
}

// TestJITAnswerUnderADeepView is TestJITAnswerUnderAView's callee of ten
// thousand levels, whose call answers or throws. With a collection forced at
// every call these few are nearly all the two tests take, so that they are a
// test of their own, by which CI shares out its jobs.
func TestJITAnswerUnderADeepView(t *testing.T) {
	t.Parallel()
	collectSeldom(t, 1000)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitAnswersUnderViews(t, func(call, level string) bool {
		return level == tenThousandLevels && (call == "value" || call == "throw")
	})
}

const tenThousandLevels = "ten thousand's"

// jitAnswersUnderViews runs jitAnswerUnderAView for each call and callee that
// has says, with views of every kind.
func jitAnswersUnderViews(t *testing.T, has func(call, level string) bool) {
	calls := []struct {
		name, call string
		// untaken is set for a call that reads its operands alone, which
		// leaves the levels the handlers' bridge entered to it (jitGoTakes).
		untaken bool
	}{
		{"value", "probe(n)", false},
		{"method", "host.probe(n)", false},
		{"throw", "(() => { try { return probe(-1) } catch (e) { return e.message.length } })()", false},
		{"throw in the level", "THROWS", false},
		{"tail", "TAIL", false},
		{"construct", "new Made(n).x", false},
		{"compare", "(left < right ? 3 : 5)", false},
		{"compare strings", "(leftS < rightS ? 3 : 5)", false},
		{"equal", "(left == n ? 3 : 5)", false},
		{"operate", "(left * right)", false},
		{"add strings", "(leftS + rightS).length", false},
		{"getter", "accessor.v", false},
		{"setter", "((accessor.v = n), n + 2)", false},
		{"computed key", "table[key]", true},
		{"in", "('a' in proxy ? 3 : 5)", true},
		{"delete", "(delete proxy.a ? 3 : 5)", true},
		{"instanceof", "(accessor instanceof Kind ? 3 : 5)", false},
		{"iterate", "[...items][1]", false},
		{"callback", "[n, 2].map(back)[1]", false},
		{"apply", "Reflect.apply(back, null, [n])", false},
		{"arguments", "(probe(n) + arguments[0] * 100 + arguments.length)", false},
		{"template", "`${leftS}-${rightS}`.length", true},
	}
	levels := []struct{ name, decl string }{
		{"a callee's", "function outer(n) { let t = 7, u = 0.5, s = 'k'; for (let k = 0; k < 3; k++) { t += level(n, k); u += k; s += k } return t + u + s.length }"},
		{"a deep one's", `function deep(n, d) { let a = d * 3; if (d > 0) return deep(n, d - 1) + a; return level(n, d) + a }
			function outer(n) { let t = 7, u = 0.5; for (let k = 0; k < 3; k++) { t += deep(n, 4 + k); u += k } return t + u }`},
		{tenThousandLevels, `function deep(n, d) { let a = d * 3; if (d > 0) return deep(n, d - 1) + a; return level(n, d) + a }
			function outer(n) { return deep(n, warm++ < 100 ? 3 : 10000) }
			let warm = 0`},
		{"a generator's callee's", `function* gen(n) { let a = 5; for (let i = 0; i < 3; i++) { a += level(n, i); yield a } }
			function outer(n) { let t = 7; for (const x of gen(n)) t = t * 2 + x; return t }`},
		{"a bridged level's callee's", `function mid(n, k) { let a = k * 2; for (let i = 0; i < 2; i++) a += level(n, i); return a }
			function outer(n) { let t = 7, u = 0.5; for (let k = 0; k < 3; k++) { t += mid(n, k); u += k } return t + u }`},
		{"the only callee's", `function outer(n) { return level(n, 1) }`},
		{"the run's own", `function outer(n) { let t = 7; for (let k = 0; k < 3; k++) t += level(n, k); return t }`},
	}
	const setup = `
		const left = { valueOf() { return probe(3) } }, right = { valueOf() { return probe(4) } };
		const leftS = { toString() { return 'x' + probe(3) } }, rightS = { toString() { return 'y' + probe(4) } };
		const accessor = { get v() { return probe(5) }, set v(x) { probe(x) } };
		const table = { k5: 9 }, key = { toString() { return 'k' + probe(5) } };
		const proxy = new Proxy({}, { has() { return probe(1) }, deleteProperty() { return probe(1) } });
		const Kind = { [Symbol.hasInstance]() { return probe(1) } };
		const items = { [Symbol.iterator]() { let i = 0; return { next() { return { value: probe(i), done: i++ > 2 } } } } };
		function back(x) { return probe(x) + 1 }
		function Made(n) { this.x = probe(n) }
		const host = { probe };
		DECL
		function top(n) { let s = 0; for (let i = 0; i < 4; i++) s = (s * 7 + outer(n) * 4) % 1000003; return s }`
	for _, call := range calls {
		if !slices.ContainsFunc(levels, func(l struct{ name, decl string }) bool { return has(call.name, l.name) }) {
			continue
		}
		t.Run(call.name, func(t *testing.T) {
			t.Parallel()
			body := "let a = n * 2, b = a + k; const c = " + call.call + "; return a + b * 3 + c * 1000"
			switch call.call {
			case "THROWS":
				body = "let a = n * 2, b = a + k, c = 0; try { c = probe(-1) } catch (e) { c = e.message.length } return a + b * 3 + c * 1000"
			case "TAIL":
				body = "return probe(n + k)"
			}
			for _, level := range levels {
				if !has(call.name, level.name) {
					continue
				}
				src := strings.Replace(setup, "DECL", "function level(n, k) { "+body+" }\n"+level.decl, 1)
				for _, how := range []string{"none", "left", "twice", "ended"} {
					for _, stress := range underCheckptr([]bool{false, true}, 1) {
						t.Run(fmt.Sprintf("%s/%s/stress=%v", level.name, how, stress), func(t *testing.T) {
							// Serial: a runtime or two at a time, each
							// closed before the next (the calls run in
							// parallel).
							jitAnswerUnderAView(t, src, how, stress, level.name, call.untaken && level.name == "a bridged level's callee's")
						})
					}
				}
			}
		})
	}
}

// jitAnswerUnderAView runs src, whose probe has views of the calling level
// made as how says, and checks its answers against the interpreter's;
// untaken says that the call of Go is of a run the handlers' bridge began,
// which jitRunUnderWay leaves out.
func jitAnswerUnderAView(t *testing.T, src, how string, stress bool, level string, untaken bool) {
	t.Helper()
	var answers [2]string
	views, far := 0, 0
	for i := range answers {
		jit := i == 1
		r := jitRuntimeForTest(t, Config{JIT: jit, MaxCallDepth: 12000})
		jitTestSwitch(t, func(jc *jitTestConfig) {
			jc.noInline = func(fn *bytecode.Function) bool { return true }
		})
		if how == "left" || how == "twice" {
			jitViewsLeft.Store(r, func(*abi.Context) {})
			defer jitViewsLeft.Delete(r)
		}
		if jit {
			r.jitBackground = jitOnSpot
			if stress {
				r.jitStress.checks = 1
			}
		}
		armed, calls := false, 0
		answer := func(r *Runtime, args []Value) (Value, error) {
			if n := args[0].Number(); n >= 0 {
				return Float(n), nil
			}
			return Undefined, r.throwTypeError("probe")
		}
		probe := r.NewFunction("probe", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
			calls++
			if armed && how != "none" {
				run := jitRunUnderWay(r)
				if run == nil {
					return answer(r, args)
				}
				saved, kept, cell, made := *run, run.Ins().Kept, jitGoKept(run), r.jit.viewsMade
				if v := r.jitTopView(run); v != run {
					if got := jitGoKept(run); got != cell || jitGoKept(v) != cell {
						t.Errorf("with a view made the call's answer goes %d slots off its cell", (int(uintptr(unsafe.Pointer(got)))-int(uintptr(unsafe.Pointer(cell))))/int(unsafe.Sizeof(Value(0))))
					}
					views++
					far = max(far, int(run.GoKeep))
					if how == "twice" {
						if w := r.jitTopView(run); w != v || jitGoKept(run) != cell {
							t.Errorf("a second view of the level is another, or moves its cell again")
						}
					}
					if how == "ended" && r.jit.viewsMade != made {
						// The one made here: not the one the call is made
						// in (jitGoCall), as a generator's level's is.
						jitViewBack(v)
						if jitGoKept(run) != cell || jitLevelOf(run).Stack() != jitLevelOf(v).Stack() {
							t.Errorf("with the view ended the call's answer goes elsewhere")
						}
						// The rest of the context as the level left it, as
						// what ends a view before its call does puts it
						// back (jitInMakeFrames).
						*run, run.Ins().Kept = saved, kept
					}
				}
			}
			return answer(r, args)
		})
		if err := r.SetProp(Obj(r.Global()), r.Intern("probe"), probe); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		if jit && (level == "a bridged level's callee's" || level == "the run's own") {
			// Left to the handlers, which the bridge enters mid's code, or
			// the level's, from.
			jitClosureOfForTest(t, r, "outer").closureCode.jitRegRefused = true
		}
		for round := range 3 {
			runs := 20
			if level == tenThousandLevels && round > 0 {
				// The first five runs of the second round have few levels still.
				// Each after has four calls below ten thousand, three runs with views
				// made and then two without.
				runs = []int{20, 8, 2}[round]
			}
			for range runs {
				v, err := r.Run(compileForTest(t, "top(10)"))
				if err != nil {
					t.Fatal(err)
				}
				answers[i] += fmt.Sprint(v.Number()) + " "
			}
			armed = !armed
		}
		// A call made again, what it threw or answered lost, may answer the
		// same.
		answers[i] += fmt.Sprintf("in %d calls", calls)
	}
	if how != "none" && level != "the run's own" && !untaken && views == 0 {
		t.Error("no view made of the calling level: the test tests nothing")
	}
	if how != "none" && level == tenThousandLevels && far < 50_000 {
		t.Errorf("the calling level's cell %d slots past the run's level's operands: want ten thousand levels between them", far)
	}
	if answers[1] != answers[0] {
		t.Errorf("%s, want %s", answers[1], answers[0])
	}
}
