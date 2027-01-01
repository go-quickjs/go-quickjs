//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

func init() {
	testRuntimeMade = append(testRuntimeMade, jitHoldsFail)
}

// jitHoldsFail has tb fail where r, with no frame of its running, still
// holds code for one (jitHoldsLeft): as r releases its JIT, which lets go
// of the tables that say so, or as tb ends, where r is not released. Code
// held by a run or a call that is over is never closed, which no answer
// shows. r is held weakly, as checkApartHeap holds it. It takes its place
// before the test's hook of the release, if there is one, which it calls.
func jitHoldsFail(tb testing.TB, r *Runtime) {
	ask := func(r *Runtime) {
		if left := jitHoldsLeft(r); len(left) != 0 {
			tb.Errorf("%d holds on code left with no frame running, first %s", len(left), strings.Join(left[:min(len(left), 8)], "; "))
		}
	}
	next := r.test.releasing
	r.test.releasing = func(r *Runtime) {
		ask(r)
		if next != nil {
			next(r)
		}
	}
	w := weak.Make(r)
	tb.Cleanup(func() {
		if r := w.Value(); r != nil {
			ask(r)
		}
	})
}

// jitHoldsLeft is what r's JIT holds for runs, native calls and compiles
// though none is under way, a line each; nothing while a frame, a host's
// callback or native code runs. Of a function's code (jitRegEntry): the
// runs in it, the levels of native calls of it, the compiles that keep it
// (busy) and the runs that have it pinned, and code let go of that nothing
// is to close: neither cached, parked, a loop's of its function's (osr) nor
// retired, or retired and waiting for nothing. Of a function's state and its programs: the compiles that
// keep them. And the lists of what a run or a call under way holds. A
// compile in the background is no fault, nor is what it keeps: it is asked
// for by the function's key alone (regPendingJobs), and counts nothing. A
// suspended generator or async function keeps a register pc and no code
// (regUnpinLeft), so that it counts nothing either. Baseline code has no
// counts: the stack and the native contexts are searched for it
// (blOnStack), and a context whose code did not clear the address of a call
// of Go that is over (nativeCtx's after) keeps it for good.
func jitHoldsLeft(r *Runtime) (left []string) {
	s := r.jit
	if s == nil || r.Running() || s.ctxTop != 0 {
		return nil
	}
	say := func(format string, args ...any) { left = append(left, fmt.Sprintf(format, args...)) }
	name := func(key jitKey) string {
		if fn := key.Value(); fn != nil {
			return fmt.Sprintf("%q", fn.Name)
		}
		return "a function that is gone"
	}
	seen, kept := map[*jitRegEntry]bool{}, map[*jitRegEntry]bool{}
	for _, m := range []map[jitKey]*jitRegEntry{s.regCache, s.regParked} {
		for _, e := range m {
			kept[e] = true
		}
	}
	for _, l := range s.regLearned {
		for _, e := range l.osr {
			kept[e] = true
		}
	}
	for _, e := range slices.Concat(slices.Collect(maps.Keys(kept)), s.regRetired, s.regSelves) {
		if e == nil || seen[e] {
			continue
		}
		seen[e] = true
		if e.runs != 0 || e.levels != 0 || e.busy != 0 || e.pins != 0 {
			say("%s's code: %d runs, %d levels, %d compiles, %d pins", name(e.key), e.runs, e.levels, e.busy, e.pins)
			continue
		}
		switch {
		case e.code == nil:
		case e.retiredAt != 0:
			if e.retiredWait == retiredHeld {
				say("%s's code: retired, waiting for nothing", name(e.key))
			}
		case !kept[e]:
			say("%s's code: neither kept nor retired", name(e.key))
		}
	}
	for key, l := range s.regLearned {
		if l.busy != 0 {
			say("%s's state: %d compiles", name(key), l.busy)
		}
	}
	for key, l := range s.regLowered {
		if l.busy != 0 {
			say("%s's programs: %d compiles", name(key), l.busy)
		}
	}
	for _, c := range r.nativeCtxs {
		if fn := blWaitsIn(s, c.after); fn != "" {
			say("%s's baseline code: kept for a call of Go that is over", fn)
		}
	}
	for _, l := range []struct {
		name string
		n    int
	}{
		{"codes pinned", len(s.goPinned)},
		{"codes of frames given away", len(s.regGiveHeld)},
		{"calls that put levels off", len(s.lazy)},
		{"levels put off", len(s.regLazyLevels)},
		{"levels a call of Go runs past", len(s.regNestLevels)},
		{"compiles' feedback", len(s.regBuilds)},
	} {
		if l.n != 0 {
			say("%d %s", l.n, l.name)
		}
	}
	return left
}

// blWaitsIn names the function whose baseline code the address at is in, ""
// for none.
func blWaitsIn(s *jitState, at uintptr) string {
	for k, u := range s.blCodes {
		if u.b == nil || u.b.code == nil || at-u.b.code.Base() >= uintptr(u.b.bytes) {
			continue
		}
		if c := k.Value(); c != nil {
			return fmt.Sprintf("%q", c.fn.Name)
		}
		return "a function that is gone"
	}
	return ""
}

// endingForTest is an errorsForTest whose Cleanup is run by end alone.
type endingForTest struct {
	errorsForTest
	end func()
}

func (e *endingForTest) Cleanup(f func()) { e.end = f }

// Each count jitHoldsLeft reads, left as a run, a call or a compile that is
// over would leave it, fails the test whose runtime it is, once as the
// runtime is released and once as the test ends without; and a runtime with
// none, whose generator is suspended in compiled code, does not.
func TestJITHoldsLeftFound(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name, want string
		leave      func(s *jitState, e *jitRegEntry, d int)
	}{
		{"none", "", func(*jitState, *jitRegEntry, int) {}},
		{"run", `"sum"'s code: 1 runs, 0 levels, 0 compiles, 0 pins`, func(_ *jitState, e *jitRegEntry, d int) { e.runs += d }},
		{"level", `"sum"'s code: 0 runs, 1 levels, 0 compiles, 0 pins`, func(_ *jitState, e *jitRegEntry, d int) { e.levels += d }},
		{"compile", `"sum"'s code: 0 runs, 0 levels, 1 compiles, 0 pins`, func(_ *jitState, e *jitRegEntry, d int) { e.busy += d }},
		{"pin", `"sum"'s code: 0 runs, 0 levels, 0 compiles, 1 pins`, func(_ *jitState, e *jitRegEntry, d int) { e.pins += int32(d) }},
		{"uncached", `"sum"'s code: neither kept nor retired`, func(s *jitState, e *jitRegEntry, d int) {
			if d > 0 {
				delete(s.regCache, e.key)
			} else {
				s.regCache[e.key] = e
			}
		}},
		{"retired", `"sum"'s code: retired, waiting for nothing`, func(_ *jitState, e *jitRegEntry, d int) { e.retiredAt += int32(d) }},
		{"state", `"sum"'s state: 1 compiles`, func(_ *jitState, e *jitRegEntry, d int) { e.life.busy += uint8(d) }},
		{"list", `1 codes pinned`, func(s *jitState, e *jitRegEntry, d int) {
			if d > 0 {
				s.goPinned = append(s.goPinned, e)
			} else {
				s.goPinned = s.goPinned[:len(s.goPinned)-1]
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			if _, err := r.Run(compileForTest(t, `
				function sum(n) { let s = 0; for (let i = 0; i < n; i++) s += i; return s }
				function* steps(n) { for (let i = 0; i < n; i++) yield sum(i) }
				const g = steps(1e9);
				for (let i = 0; i < 3000; i++) { sum(10); g.next() }`)); err != nil {
				t.Fatal(err)
			}
			e := jitRegEntryNamedForTest(r, "sum")
			if e == nil || e.code == nil || e.life == nil {
				t.Fatal("sum has no code")
			}
			if c.name == "none" && jitRegEntryNamedForTest(r, "steps") == nil {
				t.Fatal("the suspended generator's function has no code")
			}
			// The runtime's own check, t's, stands aside meanwhile.
			own := r.test.releasing
			defer func() { r.test.releasing = own }()
			r.test.releasing = nil
			errs := &endingForTest{errorsForTest: errorsForTest{TB: t}}
			jitHoldsFail(errs, r)
			c.leave(r.jit, e, 1)
			for _, at := range []struct {
				name string
				ask  func()
			}{
				{"released", func() { r.test.releasing(r) }},
				{"ended", errs.end},
			} {
				errs.errs = nil
				at.ask()
				if want := c.want; want == "" && len(errs.errs) != 0 || want != "" && (len(errs.errs) != 1 || !strings.Contains(errs.errs[0], want)) {
					t.Errorf("%s: %q, want %q", at.name, errs.errs, want)
				}
			}
			c.leave(r.jit, e, -1)
		})
	}
}

// The address a call of Go made in baseline code goes on at, left in its
// context when the call is over, fails the test whose runtime it is.
func TestJITHoldsLeftFoundWaiting(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		function sum(n) { let s = 0; for (let i = 0; i < n; i++) s += i; return s }
		for (let i = 0; i < 200; i++) sum(50)`)); err != nil {
		t.Fatal(err)
	}
	b := jitGlobalClosure(r, "sum").jitBL
	if b == nil {
		t.Fatal("sum has no baseline code")
	}
	if left := jitHoldsLeft(r); len(left) != 0 {
		t.Fatalf("%q before any is left", left)
	}
	ctx := r.nativeCtxs[0]
	after := ctx.after
	ctx.after = b.code.Base() + uintptr(b.bytes) - 1
	left := jitHoldsLeft(r)
	ctx.after = after
	if want := `"sum"'s baseline code: kept for a call of Go that is over`; len(left) != 1 || left[0] != want {
		t.Errorf("%q, want %q", left, want)
	}
}
