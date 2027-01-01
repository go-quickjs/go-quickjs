//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// A native call's context that names no code of its -- Code 0, or an id
// that names no entry -- is a breach of the rule that every one does
// (jitRegCodeNamed), which this test builds by hand in a runtime whose
// selfStrict is off, so that the breach is counted, not a panic. Go knows
// neither that level's function nor its code, and answers with care: the
// walk of the levels (jitRegLevelTops) finds every function called while
// it stands (regCalled, regCalledFns), the cache holds every code
// (regInUseOf), an install waits (regUnnamedLevel), each read is counted
// (regUnnamed, JITUnnamedLevels), and with selfStrict on, as in every
// other test, the read panics. The same context marked no native call's
// holds nothing, but asked of as a level (jitRegLevelAt) is a breach too,
// counted and with selfStrict on a panic. Once the breach is gone the flush
// lets unused code go again.
func TestJITUnnamedLevelHoldsEveryFunction(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, `
function sum(n) { var s = 0; for (var i = 0; i < n; i++) s += i; return s }
function twice(n) { return 2 * sum(n) }`)); err != nil {
		t.Fatal(err)
	}
	jitCallForTest(t, r, `twice(10)`, 90)
	jitCallForTest(t, r, `twice(100)`, 9900)
	// A compile in the background keeps its function's code (regRunning),
	// which the last look would find kept for that.
	jitWaitDrainForTest(r)
	s := r.jit
	var entries []*jitRegEntry
	for _, e := range s.regCache {
		if e.code != nil && e.key.Value() != nil {
			entries = append(entries, e)
		}
	}
	if len(entries) == 0 {
		t.Fatal("no code compiled")
	}
	if len(s.ssaCtxs) == 0 {
		s.ssaCtxs = append(s.ssaCtxs, new(abi.Context))
	}
	ctx := s.ssaCtxs[0]
	lv := jitLevelOf(ctx)
	top, live, code, locals, stack := s.ctxTop, lv.Live(), lv.Code(), lv.Locals(), lv.Stack()
	restore := func() {
		s.ctxTop = top
		lv.SetLive(live)
		lv.SetCode(code)
		lv.SetLocals(locals)
		lv.SetStack(stack)
	}
	defer restore()
	strict := r.jitTest.selfStrict
	defer func() { r.jitTest.selfStrict = strict }()
	for _, c := range []struct {
		name string
		id   func() uint64
	}{
		{"code 0", func() uint64 { return 0 }},
		{"an id past the table", func() uint64 { return uint64(len(s.regSelves)) }},
	} {
		// A run under way, its context a native call's naming no code.
		s.ctxTop = 1
		lv.SetLive(abi.LiveCall)
		lv.SetCode(c.id())
		lv.SetLocals(nil)
		lv.SetStack(nil)
		r.jitTest.selfStrict = false
		before := r.JITUnnamedLevels()
		called := s.regCalledFns()
		if !called.all {
			t.Errorf("%s: regCalledFns finds %d functions, not every one", c.name, len(called.fns))
		}
		for _, e := range entries {
			if !s.regCalled(e) {
				t.Errorf("%s: %s not called", c.name, e.key.Value().Name)
			}
			if !s.regInUseOf(e, called) {
				t.Errorf("%s: %s's code not in use", c.name, e.key.Value().Name)
			}
		}
		if !s.regUnnamedLevel() {
			t.Errorf("%s: no install waits", c.name)
		}
		if r.JITUnnamedLevels() == before {
			t.Errorf("%s: the breach read and not counted", c.name)
		}
		r.jitTest.selfStrict = true
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: read with selfStrict on and no panic", c.name)
				}
			}()
			s.regCalledFns()
		}()
		r.jitTest.selfStrict = false
		// The control: the context no native call's.
		lv.SetLive(0)
		before = r.JITUnnamedLevels()
		if called := s.regCalledFns(); called.all {
			t.Errorf("%s, no native call's: regCalledFns says every function", c.name)
		}
		for _, e := range entries {
			if s.regCalled(e) {
				t.Errorf("%s, no native call's: %s called", c.name, e.key.Value().Name)
			}
		}
		if s.regUnnamedLevel() || r.JITUnnamedLevels() != before {
			t.Errorf("%s, no native call's: an install waits or a breach is counted", c.name)
		}
		// Asked of as a level, which no unmarked context holds.
		var l jitRegLevel
		if r.jitRegLevelAt(0, &l) || r.JITUnnamedLevels() != before+1 {
			t.Errorf("%s, no native call's: a level is found, or none and no breach is counted", c.name)
		}
		r.jitTest.selfStrict = true
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s, no native call's: read as a level with selfStrict on and no panic", c.name)
				}
			}()
			r.jitRegLevelAt(0, &l)
		}()
		r.jitTest.selfStrict = false
		restore()
	}
	// A breach that ends lets code go again: looks of the flush while it
	// stands keep every code, unused or not; the look after it lets the
	// unused go.
	now := s.epoch() + jitCodeAge + 1
	for _, e := range entries {
		now = max(now, e.used+jitCodeAge+1)
	}
	s.ctxTop = 1
	lv.SetLive(abi.LiveCall)
	lv.SetCode(0)
	lv.SetLocals(nil)
	lv.SetStack(nil)
	r.jitTest.selfStrict = false
	s.regFlush(1, now)
	s.regFlush(2, now)
	for _, e := range entries {
		if s.regCache[e.key] != e || e.code == nil {
			t.Errorf("%s's code let go while the breach stands", e.key.Value().Name)
		}
	}
	restore()
	r.jitTest.selfStrict = true
	s.regFlush(3, now)
	for _, e := range entries {
		if s.regCache[e.key] == e && e.code != nil {
			t.Errorf("%s's code, unused, kept once the breach is gone", e.key.Value().Name)
		}
	}
	jitCallForTest(t, r, `twice(1000)`, 999000)
}

// A level the handlers' bridge entered whose context names no code of its
// is the same breach, met where Go takes the level over: the engine stops
// there, with selfStrict on or off -- an ErrInternal to a host, its runtime
// closed -- and never goes on with its function's code now. The test takes
// the code's name away as Go is about to take a level at a loop's poll.
func TestJITBridgeTakeOfAnUnnamedLevel(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		strict bool
		breach func(jitLevel)
		want   string
	}{
		{"code 0", false, func(l jitLevel) { l.SetCode(0) }, "a level the bridge entered names no code"},
		{"code 0, strict", true, func(l jitLevel) { l.SetCode(0) }, "a native call's context names code 0"},
		{"not marked", false, func(l jitLevel) { l.SetCode(0); l.SetLive(0) }, "a level the bridge entered names no code"},
		{"not marked, strict", true, func(l jitLevel) { l.SetCode(0); l.SetLive(0) }, "a level's context is marked 0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			r.SetJITWarmUp(1, 1)
			if _, err := r.Run(compileForTest(t, `
function f(x) { var s = 0; for (var i = 0; i < 2000; i++) s += i & x; return s }
function caller(n) { var s = 0; for (var i = 0; i < n; i++) s += f(i); return s }`)); err != nil {
				t.Fatal(err)
			}
			jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
			if _, err := r.Run(compileForTest(t, `caller(50)`)); err != nil {
				t.Fatal(err)
			}
			took := 0
			r.jitTest.selfStrict = c.strict
			r.jitTest.takeOp = func(uint64) {
				s := r.jit
				took++
				c.breach(jitLevelOf(s.ssaCtxs[s.bridges[len(s.bridges)-1].slot]))
			}
			var said any
			func() {
				defer func() { said = recover() }()
				r.Run(compileForTest(t, `caller(50)`))
			}()
			// The check of the heap as the test ends walks the levels, the
			// breach's among them, and so does the release that follows it.
			r.jitTest.selfStrict = false
			r.test.leaveFailed = func(any, []byte) {}
			if took != 1 {
				countSkipf(t, "Go took %d levels, want the first to stop the engine: the test tests nothing", took)
			}
			if !strings.Contains(fmt.Sprint(said), c.want) {
				t.Errorf("the take says %v, want %q", said, c.want)
			}
		})
	}
}
