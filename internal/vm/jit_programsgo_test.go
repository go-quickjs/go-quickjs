//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// Programs run one after another in a realm that lives on leave nothing of
// what the JIT learned of their functions, once the flush has found them
// unused, though the learning of a call names the code of what it calls: two
// functions that call each other, one that calls itself, such made anew in a
// loop, and ones with no cycle, called and inlined, with a collection in the
// middle of each program and with none. A major collection lets go of code
// with an object it was compiled for; the learning, left with no code, then
// had the flush pass over it, and functions in a cycle held each other for
// good, 17 KB a program.
func TestJITProgramsLeaveNoLearning(t *testing.T) {
	// Serial: collects, and reads the process's memory.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	collectAll := func(r *Runtime) {
		r.heap.CollectMajor()
		runtime.GC()
		runtime.GC()
	}
	for _, p := range []struct{ name, src string }{
		{"mutual", `(function () {
			function even(n) { try { return n === 0 ? 1 : odd(n - 1) } catch (e) { return -1 } }
			function odd(n) { try { return n === 0 ? 0 : even(n - 1) } catch (e) { return -1 } }
			var s = 0;
			for (var i = 0; i < 40; i++) { collect(i); s += even(i % 7) + odd(i % 5) }
			return s;
		})()`},
		{"self", `(function () {
			function fib(n) { try { return n < 2 ? n : fib(n - 1) + fib(n - 2) } catch (e) { return -1 } }
			var s = 0;
			for (var i = 0; i < 40; i++) { collect(i); s += fib(i % 7) }
			return s;
		})()`},
		{"made anew", `(function () {
			function mk(k) {
				function even(n) { try { return n === 0 ? k : odd(n - 1) } catch (e) { return -1 } }
				function odd(n) { try { return n === 0 ? 0 : even(n - 1) } catch (e) { return -1 } }
				return even;
			}
			var s = 0;
			for (var i = 0; i < 80; i++) { collect(i); s += mk(i)(i % 7) }
			return s;
		})()`},
		{"no cycle", `(function () {
			function leaf(n) { try { return n + 1 } catch (e) { return -1 } }
			function top(n) { try { return leaf(n) + leaf(n + 1) } catch (e) { return -1 } }
			var s = 0;
			for (var i = 0; i < 40; i++) { collect(i); s += top(i % 7) }
			return s;
		})()`},
	} {
		for _, inlined := range []bool{false, true} {
			for _, amid := range []bool{false, true} {
				name := p.name + ", called"
				if inlined {
					name = p.name + ", inlined"
				}
				if amid {
					name += ", a collection amid"
				}
				t.Run(name, func(t *testing.T) {
					// Serial: collects, and reads the process's memory.
					setEpoch := jitFlushForTest(t)
					jitTestSwitch(t, func(jc *jitTestConfig) {
						if !inlined {
							jc.noInline = func(*bytecode.Function) bool { return true }
						}
					})
					r := jitRuntimeForTest(t, Config{JIT: true})
					r.SetJITBackground(false)
					collect := r.NewFunction("collect", 1, func(r *Runtime, _ Value, a []Value) (Value, error) {
						if amid && int(a[0].Number()) == 10 {
							collectAll(r)
						}
						return Undefined, nil
					})
					if err := r.SetProp(Obj(r.global), r.atoms.intern("collect"), collect); err != nil {
						t.Fatal(err)
					}
					var held [4]int64
					ran, entries, learned := 0, r.JITStats().SSAEntries, 0
					for k, programs := range []int{20, 120, 220, 320} {
						for ; ran < programs; ran++ {
							if _, err := r.RunIn(r.Realm, compileForTest(t, p.src)); err != nil {
								t.Fatal(err)
							}
							learned = max(learned, len(r.jit.regLearned))
						}
						for range 3 {
							jitRealmFlushed(t, r, setEpoch, nil)
							collectAll(r)
						}
						if n, m := len(r.jit.regLearned), len(r.jit.regLowered); n != 0 || m != 0 {
							t.Fatalf("after %d programs the JIT keeps what %d functions learned and %d programs of theirs, want none", programs, n, m)
						}
						collectAll(r)
						var ms runtime.MemStats
						runtime.ReadMemStats(&ms)
						held[k] = int64(ms.HeapAlloc) + int64(r.heap.MemoryStats().LastMajorLiveBytes)
					}
					if learned == 0 || r.JITStats().SSAEntries == entries {
						t.Fatal("no function ran natively, or learned")
					}
					// A table that grows does once, a leak each time.
					if n, m := (held[2]-held[1])/100, (held[3]-held[2])/100; min(n, m) > 4096 {
						t.Errorf("each program of the second hundred left %d bytes and of the third %d", n, m)
					}
				})
			}
		}
	}
}
