//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

func TestJITInterpreterStringAdds(t *testing.T) {
	for _, native := range []bool{false, true} {
		for _, marking := range []bool{false, true} {
			for _, tc := range []struct {
				expr, first, next string
				op                bytecode.ROp
			}{
				{"a+b", `"2","3"`, `2,3`, bytecode.RAdd},
				{"a+1", `"2",0`, `2,0`, bytecode.RAddI},
				{"(a+b)|0", `"2","3"`, `2,3`, bytecode.RAddI32},
				{"(a+1)|0", `"2",0`, `2,0`, bytecode.RAddII32},
			} {
				t.Run(fmt.Sprintf("native=%v/marking=%v/%s", native, marking, tc.expr), func(t *testing.T) {
					nativeForTest(t, native)
					if marking {
						jitMarkingForTest(t)
					}
					r, run := jitTierRuntimeForTest(t, 8, `
function f(a,b,n){let s;for(let i=0;i<n;i++)s=`+tc.expr+`;return s}`)
					run(`f(` + tc.first + `,2)`)
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
					cl := r.objFn(fn.Object()).closure
					if jitHasCodeOfForTest(r, cl) {
						t.Fatal("compiled before interpreter feedback was inspected")
					}
					marks := cl.reg.stringAdds.Load()
					found := false
					for pc, w := range cl.reg.rc.Code {
						if w.Op() == tc.op {
							found = true
							if marks == nil || (*marks)[pc>>5].Load()&(uint32(1)<<(pc&31)) == 0 {
								t.Fatalf("%s at %d has no string feedback", w.Op(), pc)
							}
						}
					}
					if !found {
						t.Fatalf("no %s in f", tc.op)
					}
					for range 20 {
						run(`f(` + tc.first + `,2)`)
					}
					e := jitNativeForTest(t, r, "f")
					wantDeopts := uint16(0)
					if (tc.op == bytecode.RAddI32 || tc.op == bytecode.RAddII32) && !r.runNative {
						// The fused form learns its string's ToInt32
						// conversion separately from the addition where no
						// operand lattice says the instruction met a string
						// (the Go table's): with one, the conversion is
						// generic from the first compile.
						wantDeopts = 1
					}
					if e.deopts != wantDeopts || len(e.failedEntries) != 0 {
						t.Fatalf("%d deoptimizations, want %d; entry failures %v", e.deopts, wantDeopts, e.failedEntries)
					}
					// A mark chooses general addition; it proves no operand's type.
					run(`f(` + tc.next + `,2)`)
					run(`f({valueOf(){return "4"}},5,2)`)
					run(`(()=>{try{return f(Symbol(),1,2)}catch(e){return e.name}})()`)
				})
			}
		}
	}
}

// An addition is marked a string's for a string it met, not for one an
// object's conversion gave it: in the interpreter and where Go makes it for
// native code, before and after the object's method has answered. The mark
// is the code's, for every runtime that runs it, and makes the addition Go's
// for its numbers too.
func TestJITStringAddsOfObjects(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		for _, tc := range []struct {
			name, body string
			op         bytecode.ROp
			append     bool
		}{
			{"add", "s=a+b", bytecode.RAdd, false},
			{"add, the object second", "s=b+a", bytecode.RAdd, false},
			{"add, two objects", "s=a+a", bytecode.RAdd, false},
			{"add constant", "s=a+1", bytecode.RAddI, false},
			{"add int32", "s=(a+b)|0", bytecode.RAddI32, false},
			{"add constant int32", "s=(a+1)|0", bytecode.RAddII32, false},
			{"append", "u=b;u+=a;s=u", bytecode.RAdd, true},
		} {
			for _, met := range []struct{ name, value string }{
				{"date", "new Date(3)"}, {"toString", "{toString(){return '4'}}"}, {"valueOf", "{valueOf(){return '4'}}"},
				{"toPrimitive", "{[Symbol.toPrimitive](){return '4'}}"}, {"string", "'4'"},
				// A method that ends in Go, which goes on with the addition.
				{"tail call", "{toString(){'use strict';return four()}}"},
			} {
				for _, inlined := range []bool{false, true} {
					t.Run(fmt.Sprintf("native=%v/%s/%s/inlined=%v", native, tc.name, met.name, inlined), func(t *testing.T) {
						t.Parallel()
						nativeForTest(t, native)
						add := `const f=(()=>{let u=0;return function(a,b,n){let s=0;for(let i=0;i<n;i++){` + tc.body + `}return s}})(),add=f`
						if inlined {
							add = `const add=(()=>{let u=0;return function(a,b){let s;` + tc.body + `;return s}})();
function f(a,b,n){let s=0;for(let i=0;i<n;i++)s=add(a,b);return s}`
						}
						r, run := jitTierRuntimeForTest(t, 100, "function four(){return '4'}\nconst met="+met.value+";\n"+add)
						fn, err := r.Run(compileForTest(t, "add"))
						if err != nil {
							t.Fatal(err)
						}
						cl := r.objFn(fn.Object()).closure
						marked := func() bool {
							t.Helper()
							found, got := false, false
							marks := cl.reg.stringAdds.Load()
							for pc, w := range cl.reg.rc.Code {
								if w.Op() == tc.op && (w.Op() == bytecode.RAdd && w.X()&bytecode.RAddAppend != 0) == tc.append {
									found = true
									got = got || marks != nil && (*marks)[pc>>5].Load()&(uint32(1)<<(pc&31)) != 0
								}
							}
							if !found {
								t.Fatalf("no %s in the function", tc.op)
							}
							return got
						}
						for range 3 {
							run("f(met,5,20)")
						}
						if met.name == "string" {
							if !marked() {
								t.Error("the interpreter did not mark a string's addition")
							}
							return
						}
						if marked() {
							t.Error("the interpreter marked an object's addition a string's")
						}
						for range 2 {
							run("f(7,3,4000)")
						}
						for range 3 {
							run("f(met,5,200)")
						}
						if marked() {
							t.Error("native code's calls marked an object's addition a string's")
						}
					})
				}
			}
		}
	}
}

// The marks are the register code's, shared by the runtimes that run it: an
// object one runtime's addition met does not make Go add another's numbers,
// which never met it.
func TestJITStringAddsOfObjectsSharedCode(t *testing.T) {
	t.Parallel()
	const n = 4000
	for _, native := range []bool{false, true} {
		for _, met := range []string{"5", "new Date(3)"} {
			t.Run(fmt.Sprintf("native=%v/%s", native, met), func(t *testing.T) {
				t.Parallel()
				nativeForTest(t, native)
				calls := 0
				jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
				prog := compileForTest(t, `function f(a,b,n){let s=0;for(let i=0;i<n;i++)s=a+b;return s} f`)
				call := func(r *Runtime, fn, a Value, n int32) string {
					v, err := r.Call(fn, Undefined, []Value{a, Int32(3), Int32(n)})
					return regNativeShow(r, v, err)
				}
				load := func() (*Runtime, Value) {
					r := jitRuntimeForTest(t, Config{JIT: true})
					r.jitCallThreshold, r.jitICThreshold = 100, 100
					fn, err := r.Run(prog)
					if err != nil {
						t.Fatal(err)
					}
					return r, fn
				}
				first, fn1 := load()
				v, err := first.Run(compileForTest(t, met))
				if err != nil {
					t.Fatal(err)
				}
				call(first, fn1, v, 20)
				r, fn := load()
				if r == first || r.objFn(fn.Object()).closure.reg != first.objFn(fn1.Object()).closure.reg {
					t.Fatal("the runtimes do not share the register code")
				}
				call(r, fn, Int32(7), n)
				calls = 0
				made, _, left := r.JITCompareCounts()
				if got := call(r, fn, Int32(7), n); got != "10" {
					t.Fatalf("got %s, want 10", got)
				}
				if calls == 0 {
					countErrorf(t, "the interpreter ran the numbers")
				}
				madeNow, _, leftNow := r.JITCompareCounts()
				if calls += int(madeNow - made + leftNow - left); calls > n/20 {
					countErrorf(t, "%d calls in %d turns of two numbers", calls, n)
				}
			})
		}
	}
}

func TestJITStringAddsSharedCode(t *testing.T) {
	prog := compileForTest(t, `
function f(a,b,n){let s;for(let i=0;i<n;i++)s=a+b;return s}
f`)
	errs := make(chan error, 8)
	for i := range 8 {
		run := func() error {
			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			r.jitCallThreshold, r.jitICThreshold = 8, 8
			fn, err := r.Run(prog)
			if err != nil {
				return err
			}
			args := []Value{Int32(2), Int32(3), Int32(3)}
			want := "5"
			if i%2 == 0 {
				args[0], want = Str(r.newString("2")), "23"
			}
			for range 24 {
				v, err := r.Call(fn, Undefined, args)
				if got := regNativeShow(r, v, err); got != want {
					return fmt.Errorf("runtime %d: got %s, want %s", i, got, want)
				}
			}
			return nil
		}
		// Reported once the runtime is closed: the test's end looks at it
		// (checkApartHeap).
		go func() { errs <- run() }()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

func TestInterpreterStringAddsWithoutJIT(t *testing.T) {
	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	fn, err := r.Run(compileForTest(t, `function f(a,b){return a+b} f("a","b"); f`))
	if err != nil {
		t.Fatal(err)
	}
	if r.objFn(fn.Object()).closure.reg.stringAdds.Load() != nil {
		t.Fatal("runtime without the JIT allocated string-add feedback")
	}
}

// o.name += x of a string x is marked as add's additions are, so that the
// first compile makes it Go's rather than deoptimize at it.
func TestJITInterpreterStringAddProps(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			nativeForTest(t, native)
			r, run := jitTierRuntimeForTest(t, 8, `
function f(o,a,n){for(let i=0;i<n;i++)o.t+=a;return o.t}`)
			run(`f({t:""},"x",2)`)
			fn, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
			cl := r.objFn(fn.Object()).closure
			if jitHasCodeOfForTest(r, cl) {
				t.Fatal("compiled before interpreter feedback was inspected")
			}
			marks := cl.reg.stringAdds.Load()
			found := false
			for pc, w := range cl.reg.rc.Code {
				if w.Op() == bytecode.RAddProp {
					found = true
					if marks == nil || (*marks)[pc>>5].Load()&(uint32(1)<<(pc&31)) == 0 {
						t.Fatalf("add_prop at %d has no string feedback", pc)
					}
				}
			}
			if !found {
				t.Fatal("no add_prop in f")
			}
			for range 20 {
				run(`f({t:""},"x",2)`)
			}
			if e := jitNativeForTest(t, r, "f"); e.deopts != 0 || len(e.failedEntries) != 0 {
				t.Fatalf("%d deoptimizations; entry failures %v", e.deopts, e.failedEntries)
			}
		})
	}
}

func TestJITHintAppendLarge(t *testing.T) {
	t.Parallel()
	steps := 0
	var dst []int32
	var seen []uint64
	want := make([]int32, 0, 70)
	for i := 0; i < 70; i++ {
		pc := int32((i * 3) % 90)
		if !slices.Contains(want, pc) {
			want = append(want, pc)
		}
		jitHintAppend(&dst, &seen, 100, pc, &steps)
	}
	jitHintAppend(&dst, &seen, 100, 125, &steps)
	jitHintAppend(&dst, &seen, 100, 125, &steps)
	want = append(want, 125)
	if !slices.Equal(dst, want) {
		t.Fatalf("dst = %v, want %v", dst, want)
	}
	var sorted []int32
	for _, x := range []int32{50, 10, 30, 10, 40, 20, 30} {
		jitHintInsert(&sorted, x, &steps)
	}
	wantSorted := []int32{10, 20, 30, 40, 50}
	if !slices.Equal(sorted, wantSorted) || !jitHintHas(sorted, 30, &steps) || jitHintHas(sorted, 25, &steps) {
		t.Fatalf("sorted = %v, want %v", sorted, wantSorted)
	}
	snap := slices.Clip(sorted)
	jitHintInsert(&sorted, 5, &steps)
	if !slices.Equal(snap, wantSorted) {
		t.Fatalf("out-of-order jitHintInsert mutated clipped snapshot: got %v, want %v", snap, wantSorted)
	}
	if !slices.Equal(sorted, []int32{5, 10, 20, 30, 40, 50}) {
		t.Fatalf("sorted after insert(5) = %v", sorted)
	}
	sorted = append(sorted, 1)
	snap2 := slices.Clip(sorted)
	jitHintSortIfGrown(&sorted, len(sorted)-1, &steps)
	if !slices.Equal(snap2, []int32{5, 10, 20, 30, 40, 50, 1}) {
		t.Fatalf("jitHintSortIfGrown mutated clipped snapshot: got %v", snap2)
	}
	if !slices.Equal(sorted, []int32{1, 5, 10, 20, 30, 40, 50}) {
		t.Fatalf("sorted after jitHintSortIfGrown = %v", sorted)
	}
}
