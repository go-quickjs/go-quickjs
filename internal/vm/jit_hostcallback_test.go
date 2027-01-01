//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// hostCallbackSrc copies a binding, calls a built-in that may reach a
// function of the host's -- Date.now a clock, Math.random a random source,
// new Date(), Date() and Temporal.Now.instant() the clock too -- and reads
// the binding again: a captured local a closure assigns (f), a global (fg),
// a local in a loop (loop), a callee inlined in its caller (outer). The
// host's function runs callback() now and then, which writes them all: what
// a clock or a random source must never do, and is not trusted not to.
const hostCallbackSrc = `
var writer, G = 1.5, hits = 0;
function callback() { hits++; if (writer) writer(); G = G + 1 }
function f(i) { var c = 1.5; writer = function () { c = c + 1 }; var y = c; LEAF; return y * 1000 + c }
function fg(i) { var y = G; LEAF; return y * 1000 + G }
function loop(n) { var c = 0; writer = function () { c = c + 100 }; var s = 0; for (var k = 0; k < n; k++) { var y = c; LEAF; s += y + c * 0.001; c = c + 1 } return s }
function inner(c) { LEAF; return c }
function outer(i) { var c = 2.5; writer = function () { c = c + 1 }; var y = inner(c); return y * 1000 + c }
function turn(n) { var s = 0; for (var i = 0; i < n; i++) { s += f(i) + fg(i) + loop(3) + outer(i); G = 1.5 } return s }
function installed(n) { var s = 0; for (var i = 0; i < n; i++) { if (i == n >> 1) install(); s += f(i) + loop(3) } return s }
''`

// TestJITHostCallbackLeaves runs hostCallbackSrc's reads with each built-in,
// a clock or random source of the host's installed after the code is
// compiled, taken away again, and installed from under running compiled
// code by a function of the host's the loop calls; in every tier, each
// answer the table interpreter's. Without the host's functions the
// built-ins are leaves, which the code takes to run no script; with them,
// calls, whose script, run against the rule (SetClock, SetRandomSource), may
// have written what the code reads after. No promise to hosts: a guard.
func TestJITHostCallbackLeaves(t *testing.T) {
	t.Parallel()
	leaves := []struct{ name, leaf string }{
		{"Date.now", "Date.now()"},
		{"Math.random", "Math.random()"},
		{"new Date", "new Date().getTime()"},
		{"Date()", "Date().length"},
		{"Temporal.Now", "Temporal.Now.instant().epochMilliseconds"},
	}
	modes := []struct {
		name string
		cfg  Config
		set  func(r *Runtime)
	}{
		{"table", Config{}.withNative(false), nil},
		{"native", Config{}.withNative(true), nil},
		{"optimizing", Config{JIT: true, JITNoBaseline: true}.withNative(true), nil},
		{"tiers", Config{JIT: true}.withNative(true), nil},
		{"background", Config{JIT: true}.withNative(true), func(r *Runtime) { r.SetJITBackground(true) }},
		{"baseline first", Config{JIT: true}.withNative(true), func(r *Runtime) { r.SetJITBaselineFirst(true) }},
		{"go table", Config{JIT: true}.withNative(false), nil},
	}
	for _, l := range leaves {
		t.Run(l.name, func(t *testing.T) {
			t.Parallel()
			var want []string
			for _, m := range modes {
				got := hostCallbackRun(t, l.leaf, m.cfg, m.set)
				if want == nil {
					want = got
					continue
				}
				for i := range want {
					if i >= len(got) || got[i] != want[i] {
						g := "none"
						if i < len(got) {
							g = got[i]
						}
						t.Errorf("%s: answer %d %s, the interpreter's %s", m.name, i, g, want[i])
						break
					}
				}
			}
		})
	}
}

// hostRandomSource is a random source of the host's that runs hook at each
// number, script among it, as a host's source must never.
type hostRandomSource struct {
	n    uint64
	hook func()
}

func (s *hostRandomSource) Uint64() uint64 {
	s.n++
	if s.hook != nil {
		s.hook()
	}
	return s.n * 0x9E3779B97F4A7C15
}

// hostCallbackRun is TestJITHostCallbackLeaves's run of leaf in a runtime
// of cfg, its answers in order.
func hostCallbackRun(t *testing.T, leaf string, cfg Config, set func(*Runtime)) []string {
	r := newTestRuntime(t, cfg)
	defer r.Close()
	if cfg.JIT {
		jitDefaultsForTest(r)
	}
	if set != nil {
		set(r)
	}
	var got []string
	run := func(code string) {
		t.Helper()
		v, err := r.Run(compileForTest(t, code))
		if err != nil {
			t.Fatalf("%s: %v", code, err)
		}
		got = append(got, r.strGo(v.String()))
	}
	callback := compileForTest(t, "callback()")
	calls := 0
	hook := func() {
		if calls++; calls%3 == 0 {
			if _, err := r.Run(callback); err != nil {
				t.Errorf("callback: %v", err)
			}
		}
	}
	clock := func() time.Time { hook(); return time.Unix(1700000000, 0) }
	install := func(on bool) {
		if on {
			r.SetClock(clock)
			r.SetRandomSource(&hostRandomSource{hook: hook})
		} else {
			r.SetClock(nil)
			r.SetRandomSource(nil)
		}
	}
	r.defMethod(r.global, "install", 0, func(*Runtime, Value, []Value) (Value, error) {
		install(true)
		return Undefined, nil
	})
	run(strings.ReplaceAll(hostCallbackSrc, "LEAF", leaf))
	for range 30 {
		run("'' + turn(20)")
	}
	// The host's functions installed after the code was compiled, then
	// taken away, then installed from under the loop's compiled code.
	install(true)
	for range 30 {
		run("'' + turn(20) + ' ' + hits")
	}
	install(false)
	for range 30 {
		run("'' + turn(20) + ' ' + hits")
	}
	for range 10 {
		run("'' + installed(40) + ' ' + hits")
		install(false)
	}
	return got
}

// TestJITHostCallbackEnds has a host's clock, from under Date.now in
// compiled code, panic, end its goroutine, and close the runtime, the last
// against the rule (SetClock): what each does is the table interpreter's in
// every tier.
func TestJITHostCallbackEnds(t *testing.T) {
	t.Parallel()
	modes := []Config{Config{}.withNative(false), Config{}.withNative(true), {JIT: true, JITNoBaseline: true}, {JIT: true}}
	for _, how := range []string{"panic", "goexit", "close"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			want := ""
			for i, cfg := range modes {
				got := hostCallbackEnd(t, how, cfg.withNative(i != 0))
				if i == 0 {
					want = got
				} else if got != want {
					t.Errorf("%+v: %s, the interpreter's %s", cfg, got, want)
				}
			}
		})
	}
}

// hostCallbackEnd is TestJITHostCallbackEnds's run, on a goroutine of its
// own, of a loop of Date.now whose clock ends as how says at its 3000th
// call: what came of it.
func hostCallbackEnd(t *testing.T, how string, cfg Config) string {
	r := newTestRuntime(t, cfg)
	defer r.Close()
	if cfg.JIT {
		jitDefaultsForTest(r)
	}
	fn := compileForTest(t, `var c = 0, w = function () { c++ }; function f(n) { var s = 0; for (var i = 0; i < n; i++) { var y = c; Date.now(); s += y } return s } var t = 0; for (var j = 0; j < 200; j++) t += f(20); '' + t`)
	calls := 0
	r.SetClock(func() time.Time {
		switch calls++; {
		case calls != 3000:
		case how == "panic":
			panic("the host's clock")
		case how == "goexit":
			runtime.Goexit()
		case how == "close":
			r.Close()
		}
		return time.Unix(1700000000, 0)
	})
	done := make(chan string, 1)
	go func() {
		ended := true
		defer func() {
			if p := recover(); p != nil {
				done <- fmt.Sprint("panic: ", p)
			} else if ended {
				done <- "goexit"
			}
		}()
		v, err := r.Run(fn)
		ended = false
		if err != nil {
			done <- "error: " + err.Error()
		} else {
			done <- "done: " + r.strGo(v.String())
		}
	}()
	return <-done + fmt.Sprintf(", %d calls", calls)
}
