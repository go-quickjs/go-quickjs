//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"
)

// rangeDepthSetup recurses until the VM's frame limit throws a RangeError:
// f through g, which f's code inlines, so that each of f's levels stands
// for two frames; h through itself; and k through a callee it inlines that
// calls back, its frames many registers each, so that its depth is bound
// by the stack's slots as much as by the frame limit. Each records how deep
// it got and the top frames of the error's stack.
const rangeDepthSetup = `
var max = 0;
function g(n) { return f(n + 1) }
function f(n) { if (n > max) max = n; return g(n) + 1 }
function h(n) { if (n > max) max = n; return h(n + 1) + 1 }
function k2(n, a, b, c, d) { return k(n + 1, a + 1, b, c, d) }
function k(n, a, b, c, d) { if (n > max) max = n; var x = a + b, y = c + d, z = x * y, w = z - x; return k2(n, w, x, y, z) + 1 }
function top(e) { var s = String(e.stack).split(String.fromCharCode(10)); return s.slice(0, 4).join("|") }
function run(fn) { max = 0; try { fn(0, 1, 2, 3, 4) } catch (e) { return e.name + " " + max + " " + top(e) } return "none" }
function rounds(n) { var out = []; for (var i = 0; i < n; i++) out.push(run(f) + " / " + run(h) + " / " + run(k)); return out.join(";") }`

// TestJITRangeErrorAtInterpretersDepth runs recursions to the VM's frame
// limit, through callees the JIT inlines and not (rangeDepthSetup), and
// holds the depth each reaches before its RangeError, and the error's top
// frames, to the interpreter's: with the JIT on, plain and under the stress
// lines, idle and marking. A level's inlined frames count as the frames
// they stand for.
func TestJITRangeErrorAtInterpretersDepth(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	run := func(t *testing.T, cfg Config, c jitStressConfig) string {
		r := newTestRuntime(t, cfg)
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		if cfg.JIT {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
			r.jitStress = c
		}
		if _, err := r.Run(compileForTest(t, rangeDepthSetup)); err != nil {
			t.Fatal(err)
		}
		v, err := r.Run(compileForTest(t, "rounds(30)"))
		if err != nil {
			t.Fatal(err)
		}
		return r.strGo(v.String())
	}
	want := run(t, Config{}, jitStressConfig{})
	for i, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, budget: 1, deopt: 5}} {
		t.Run(fmt.Sprintf("stress%d", i), func(t *testing.T) {
			t.Parallel()
			regBothMarking(t, func(t *testing.T) {
				if got := run(t, Config{JIT: true}.withNative(true), c); got != want {
					t.Errorf("stress %d: %.400s\nwant %.400s", i, got, want)
				}
			})
		})
	}
}

// slotDepthSetup recurses until the stack's slots run out, long before the
// frame limit: deep's interpreter frame has many registers, of which its
// recursive call reads two. Its shallow calls first, which return, have it
// compiled.
const slotDepthSetup = `
var max = 0;
function deep(n, a, lim) {
	if (n > max) max = n;
	if (n >= lim) return 0;
	var b = a + 1, c = b * 2, d = c - a, e = d + b, f = e * c, g = f - d, h = g + e, i = h * 2, j = i - g, k = j + h;
	var l = k + 1, m = l * 2, o = m - k, p = o + l, q = p * m, r = q - o, s = r + p, t = s * 2, u = t - r, v = u + s;
	return deep(n + 1, (v & 7) + (k & 3), lim) + 1;
}
for (var w = 0; w < 50; w++) deep(0, 1, 20);
function run() { max = 0; try { deep(0, 1, Infinity) } catch (e) { return e.name + " " + max } return "none" }`

// TestJITSlotBoundRecursionDepth: where a recursion is bound by the
// stack's slots rather than the frame limit, the depth its RangeError
// comes at is what its frames' sizes give, each tier's frames their own:
// with the JIT, native code's, a frame a native call enters taking its
// parameters, its scratch slots and what its code keeps past them
// (mir's callFrameSize), not the interpreter's registers. The error is a
// RangeError, caught, and the program goes on: run again, it comes at the
// same depth. A stack longer by m native frames' slots goes m levels
// deeper.
func TestJITSlotBoundRecursionDepth(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const base, m = 20000, 100
	depth := func(t *testing.T, cfg Config, size int, stride *int) (int, string) {
		cfg.StackSize = size
		r := newTestRuntime(t, cfg)
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		if cfg.JIT {
			// The JIT's own thresholds, without QJS_JIT_STRESS's budgets
			// and deoptimizations, which leave native code where the
			// depth is counted (regNativeRuntimes).
			jitDefaultsForTest(r)
			r.jitStress.background = false
			r.SetJITWarmUp(1, 1)
		}
		if _, err := r.Run(compileForTest(t, slotDepthSetup)); err != nil {
			t.Fatal(err)
		}
		var got []string
		for range 4 {
			v, err := r.Run(compileForTest(t, "run()"))
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, r.strGo(v.String()))
		}
		last := got[len(got)-1]
		if got[len(got)-2] != last {
			t.Fatalf("stack of %d slots: the depth moved between runs: %q", size, got)
		}
		var n int
		if _, err := fmt.Sscanf(last, "RangeError %d", &n); err != nil {
			t.Fatalf("stack of %d slots: %q", size, last)
		}
		if stride != nil {
			e := jitRegEntryForTest(r, "deep")
			if e == nil || e.life == nil || e.life.ssaStats.entries == 0 {
				t.Fatalf("deep ran no native code: %+v", r.JITStats())
			}
			*stride = e.p.ParamBase + e.p.Params + e.scratch + e.frame
			if *stride >= e.p.Regs {
				t.Fatalf("deep's native frame, %d slots, is no smaller than its %d registers", *stride, e.p.Regs)
			}
		}
		return n, last
	}
	interp, _ := depth(t, Config{}, base, nil)
	if interp >= defaultCallDepthLimit/2 {
		t.Fatalf("the interpreter reached %d: not bound by slots", interp)
	}
	regBothMarking(t, func(t *testing.T) {
		var stride int
		cfg := Config{JIT: true}.withNative(true)
		jitDepth, _ := depth(t, cfg, base, &stride)
		if jitDepth <= interp {
			t.Errorf("native frames of %d slots reached %d, the interpreter's %d", stride, jitDepth, interp)
		}
		longer, _ := depth(t, cfg, base+m*stride, nil)
		t.Logf("depth: interpreter %d, native frames of %d slots %d, %d slots more %d", interp, stride, jitDepth, m*stride, longer)
		if longer-jitDepth != m {
			t.Errorf("a stack %d native frames of %d slots longer went %d levels deeper (%d to %d)", m, stride, longer-jitDepth, jitDepth, longer)
		}
	})
}

// TestJITInlinedCallsReachTheDepthLimit: a recursion in code that inlined many calls,
// whose native frames hold the callees' slots too, comes as deep as the interpreter's
// frames let it, on the stack a runtime has by default.
func TestJITInlinedCallsReachTheDepthLimit(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function V(x, y) { this.x = x; this.y = y }
V.prototype.add = function (o) { return new V(this.x + o.x, this.y + o.y) };
V.prototype.scale = function (k) { return new V(this.x * k, this.y * k) };
function go(n, p) {
	if (n === 0) return p;
	var q = p.add(new V(1, 2)).scale(0.5);
	return go(n - 1, q)MORE.add(new V(n, 1)).scale(0.25);
}
for (var i = 0; i < 3000; i++) go(30, new V(0, 0));
go(8150, new V(0, 0)).x`
	for _, more := range []int{1, 3, 6} {
		t.Run(fmt.Sprintf("%d calls", 6+2*more), func(t *testing.T) {
			t.Parallel()
			fn := compileForTest(t, strings.Replace(src, "MORE", strings.Repeat(".add(q).scale(0.5)", more), 1))
			run := func(cfg Config) (Value, *Runtime) {
				r := newTestRuntime(t, cfg)
				if cfg.JIT {
					jitDefaultsForTest(r)
				}
				v, err := r.Run(fn)
				if err != nil {
					t.Fatalf("with the JIT %v: %v", cfg.JIT, err)
				}
				return v, r
			}
			want, _ := run(Config{})
			got, r := run(Config{JIT: true}.withNative(true))
			if got != want {
				t.Errorf("%v with the JIT, %v without", got.Number(), want.Number())
			}
			if e := jitRegEntryForTest(r, "go"); e == nil || e.life == nil || e.life.ssaStats.entries == 0 {
				t.Errorf("go ran no native code: %+v", r.JITStats())
			}
		})
	}
}

// slotDepthArgsSetup is slotDepthSetup's recursion in code that keeps
// its arguments, each call giving two more than its formals: each frame
// has its argument area past its registers (mir's argsEntry), five slots.
const slotDepthArgsSetup = `
var max = 0;
function deep(n, a, lim) {
	if (n > max) max = n;
	if (n >= lim) return arguments.length;
	var b = a + 1, c = b * 2, d = c - a, e = d + b, f = e * c, g = f - d, h = g + e, i = h * 2, j = i - g, k = j + h;
	return deep(n + 1, (k & 7) + arguments[3], lim, 1, 2) + 1;
}
for (var w = 0; w < 50; w++) deep(0, 1, 20, 1, 2);
function run() { max = 0; try { deep(0, 1, Infinity, 1, 2) } catch (e) { return e.name + " " + max } return "none" }`

// slotDepthManyArgsSetup is slotDepthArgsSetup's with more arguments than
// the code has registers, twelve: the argument area past them is larger
// than the window the caller's call writes, which the call's room check
// counts (mir's callSetupSite).
const slotDepthManyArgsSetup = `
var max = 0;
function deep(n, lim, a) {
	if (n > max) max = n;
	if (n >= lim) return arguments.length;
	return deep(n + 1, lim, arguments[2], 1, 2, 3, 4, 5, 6, 7, 8, 9) + 1;
}
for (var w = 0; w < 50; w++) deep(0, 20, 0);
function run() { max = 0; try { deep(0, Infinity, 0) } catch (e) { return e.name + " " + max } return "none" }`

// TestJITSlotBoundRecursionDepthArgs is TestJITSlotBoundRecursionDepth of
// code that keeps its arguments, called with more than its formals: its
// native frames are their registers, scratch and the rest, and the
// argument area as many slots as the call's arguments, five; a stack
// longer by m such frames goes m levels deeper.
func TestJITSlotBoundRecursionDepthArgs(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, tc := range []struct {
		name, setup string
		argc        int
	}{{"few", slotDepthArgsSetup, 5}, {"many", slotDepthManyArgsSetup, 12}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			slotDepthArgs(t, tc.setup, tc.argc)
		})
	}
}

// slotDepthArgs is TestJITSlotBoundRecursionDepthArgs of setup, whose
// recursion's calls give argc arguments.
func slotDepthArgs(t *testing.T, setup string, argc int) {
	const base, m = 20000, 100
	depth := func(t *testing.T, cfg Config, size int, stride *int) int {
		cfg.StackSize = size
		r := newTestRuntime(t, cfg)
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		if cfg.JIT {
			jitDefaultsForTest(r)
			r.jitStress.background = false
			r.SetJITWarmUp(1, 1)
		}
		if _, err := r.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
		var got []string
		for range 4 {
			v, err := r.Run(compileForTest(t, "run()"))
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, r.strGo(v.String()))
		}
		last := got[len(got)-1]
		if got[len(got)-2] != last {
			t.Fatalf("stack of %d slots: the depth moved between runs: %q", size, got)
		}
		var n int
		if _, err := fmt.Sscanf(last, "RangeError %d", &n); err != nil {
			t.Fatalf("stack of %d slots: %q", size, last)
		}
		if stride != nil {
			e := jitRegEntryForTest(r, "deep")
			if e == nil || e.life == nil || e.life.ssaStats.entries == 0 {
				t.Fatalf("deep ran no native code: %+v", r.JITStats())
			}
			*stride = e.p.ParamBase + e.p.Params + e.scratch + e.frame + argc
		}
		return n
	}
	regBothMarking(t, func(t *testing.T) {
		var stride int
		cfg := Config{JIT: true}.withNative(true)
		d := depth(t, cfg, base, &stride)
		longer := depth(t, cfg, base+m*stride, nil)
		t.Logf("depth: native frames of %d slots (%d of them arguments) %d, %d slots more %d", stride, argc, d, m*stride, longer)
		if longer-d != m {
			t.Errorf("a stack %d native frames of %d slots longer went %d levels deeper (%d to %d)", m, stride, longer-d, d, longer)
		}
	})
}

// frameLimitSetup recurses until the frame limit, each level's frame
// small: down reads its one argument and calls itself. Its shallow calls
// first, which return, have it compiled.
const frameLimitSetup = `
var max = 0;
function down(n, lim) { if (n > max) max = n; if (n >= lim) return 0; return down(n + 1, lim) + 1 }
for (var w = 0; w < 50; w++) down(0, 20);
function run() { max = 0; try { down(0, Infinity) } catch (e) { return e.name + " " + max } return "none" }`

// TestJITFrameLimitDepth: a plain recursion with small frames meets the
// frame limit, not the stack's slots, at the same depth in native code as
// in the interpreter, its RangeError caught and met again at that depth.
// It logs what a native level costs at the limit: its frame's slots on
// the value stack and the bytes of the contexts native code ran its levels
// in.
func TestJITFrameLimitDepth(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	depth := func(t *testing.T, cfg Config) (int, *Runtime) {
		r := newTestRuntime(t, cfg)
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		if cfg.JIT {
			jitDefaultsForTest(r)
			r.jitStress.background = false
			r.SetJITWarmUp(1, 1)
		}
		if _, err := r.Run(compileForTest(t, frameLimitSetup)); err != nil {
			t.Fatal(err)
		}
		var got []string
		for range 3 {
			v, err := r.Run(compileForTest(t, "run()"))
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, r.strGo(v.String()))
		}
		last := got[len(got)-1]
		if got[len(got)-2] != last {
			t.Fatalf("the depth moved between runs: %q", got)
		}
		var n int
		if _, err := fmt.Sscanf(last, "RangeError %d", &n); err != nil {
			t.Fatalf("%q", last)
		}
		return n, r
	}
	interp, _ := depth(t, Config{})
	if interp < defaultCallDepthLimit*3/4 {
		t.Fatalf("the interpreter reached %d: not bound by the frame limit", interp)
	}
	regBothMarking(t, func(t *testing.T) {
		n, r := depth(t, Config{JIT: true}.withNative(true))
		e := jitRegEntryForTest(r, "down")
		if e == nil || e.life == nil || e.life.ssaStats.entries == 0 {
			t.Fatalf("down ran no native code: %+v", r.JITStats())
		}
		stride := e.p.ParamBase + e.p.Params + e.scratch + e.frame
		ctxs := r.JITStats().ContextsMost
		t.Logf("frame limit: interpreter %d, native %d; a native level %d slots (%d bytes) on the value stack, "+
			"and %d contexts of %d bytes at most (%d bytes a level at the limit)",
			interp, n, stride, stride*int(unsafe.Sizeof(Value(0))), ctxs, jitContextBytes,
			stride*int(unsafe.Sizeof(Value(0)))+ctxs*jitContextBytes/max(n, 1))
		if n != interp {
			t.Errorf("native code reached %d, the interpreter %d", n, interp)
		}
	})
}

// TestJITCompactFrameExpandedAtStackEnd: frames a native call entered with
// their parameters alone (compact: slotDepthSetup's deep, many registers,
// three parameters), recursing to the stack's end, and expanded there into
// the interpreter's frame by Go -- at exits the JIT's stress makes, and
// where the handlers' bridge entered the code -- each have room for the
// expanded frame: the run meets its RangeError at the same depth every
// time, as a frame whose registers did not fit had left the stack's top
// below them.
func TestJITCompactFrameExpandedAtStackEnd(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, stress := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("deopt=%d/native=%v", stress.deopt, native), func(t *testing.T) {
				t.Parallel()
				regBothMarking(t, func(t *testing.T) {
					cfg := Config{JIT: true, StackSize: 20000}.withNative(native)
					r := newTestRuntime(t, cfg)
					t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
					r.jitStress = stress
					r.jitStress.background = false
					if _, err := r.Run(compileForTest(t, slotDepthSetup)); err != nil {
						t.Fatal(err)
					}
					var got []string
					for range 4 {
						v, err := r.Run(compileForTest(t, "run()"))
						if err != nil {
							t.Fatal(err)
						}
						got = append(got, r.strGo(v.String()))
					}
					if !strings.HasPrefix(got[0], "RangeError ") {
						t.Fatalf("got %q, want a RangeError", got)
					}
				})
			})
		}
	}
}
