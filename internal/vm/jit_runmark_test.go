//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"errors"
	"testing"
)

// TestJITRunMarkPutBack checks that a stretch of native code puts back the
// run calls of Go are of and its clock (jitRunMark) however it ends: by a
// return, a throw, a generator's yield and its resumption's, a call in tail
// position past the frame it gave, and a stop of the runtime. Go calls each
// case's function from a call of Go of entry's native code, and entry from
// no native code.
func TestJITRunMarkPutBack(t *testing.T) {
	t.Parallel()
	const src = `
function Many() { this.a = 1 }
var o = new Many();
function work(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i) | 0; return s + Object.keys(o).length }
function returns(n) { return work(n) + 1 }
function throwsBelow(n) { var s = work(n); if (s > 0) throw s; return s }
function throws(n) { return throwsBelow(n) + 1 }
function caught(n) { try { return throwsBelow(n) } catch (e) { return e } }
function* gen(n) { for (var k = 0; ; k++) yield work(n) + k }
var g = gen(20);
function yields(n) { return g.next().value }
function tEven(d, n) { "use strict"; var s = 0; for (var i = 0; i < n; i++) s = (s + i) | 0; return d === 0 ? s + Object.keys(o).length : tOdd(d - 1, n) }
function tOdd(d, n) { "use strict"; var s = 0; for (var i = 0; i < n; i++) s = (s - i) | 0; return d === 0 ? s : tEven(d - 1, n) }
function tails(n) { return tEven(90, n) }
function halts(n) { var s = work(n); halt(); for (var i = 0; i < 1e9; i++) s = (s + i) | 0; return s }
function entry(f, c, n) { var s = 0; for (var j = 0; j < c; j++) s += marked(f, n) | 0; return s }`
	stop := errors.New("stopped")
	for _, name := range []string{"returns", "throws", "caught", "yields", "tails", "halts"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			regBothMarkingParallel(t, func(t *testing.T) {
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				defer r.Close()
				jitDefaultsForTest(r)
				r.SetJITWarmUp(1, 1)
				mark := func() jitRunMark { return jitRunMark{at: r.jitState().regRunAt, on: r.edgeOn} }
				var halting bool
				within, nested := 0, uint64(0)
				host := func(name string, fn func(args []Value) (Value, error)) {
					r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 2, func(_ *Runtime, _ Value, args []Value) (Value, error) {
						return fn(args)
					})), propWritable|propConfigurable)
				}
				host("halt", func([]Value) (Value, error) {
					if halting {
						r.Halt(stop)
					}
					return Undefined, nil
				})
				host("marked", func(args []Value) (Value, error) {
					before, stretches := mark(), r.jit.entries
					if before.at != 0 {
						within++
					}
					v, err := r.Call(args[0], Undefined, args[1:])
					if got := mark(); got != before {
						t.Errorf("the run and clock are %+v after the call, want %+v as before it", got, before)
					}
					nested += r.jit.entries - stretches
					if name == "throws" {
						return Undefined, nil
					}
					return v, err
				})
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(err)
				}
				entry, _ := r.GetProp(Obj(r.Global()), r.Intern("entry"))
				fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
				if name == "halts" {
					// Warmed up on work alone: halts would run for good.
					fn, _ = r.GetProp(Obj(r.Global()), r.Intern("returns"))
				}
				call := func(c int) error {
					before := mark()
					_, err := r.Call(entry, Undefined, []Value{fn, Float(float64(c)), Float(20)})
					if got := mark(); got != before || got.at != 0 {
						t.Errorf("the run and clock are %+v after entry, want %+v as before it, no run", got, before)
					}
					return err
				}
				for range 6 {
					if err := call(40); err != nil {
						t.Fatal(err)
					}
				}
				if within < 100 || nested < 100 {
					t.Errorf("%d calls of Go made in native code, %d stretches begun in them, want most of 240", within, nested)
				}
				if name == "halts" {
					fn, _ = r.GetProp(Obj(r.Global()), r.Intern(name))
					halting = true
					if err := call(1); !errors.Is(err, stop) {
						t.Fatalf("entry ended with %v, want the runtime stopped", err)
					}
				}
			})
		})
	}
}
