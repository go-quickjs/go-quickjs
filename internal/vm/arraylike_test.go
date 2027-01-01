package vm

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// onPrimitives runs f in a runtime of each interpreter and tier and each of cursorHeaps.
// Code compiled costs the most where much is collected: each of the two ways to come to
// optimized code has some of the heaps, and none the one that writes over what is dead
// and does nothing else, as the others do so too. Where the process's own settings
// collect, every way has those alone. The scripts have collect, a collection, held, what
// the runtime holds, and made, a script's value; and goCalls, by which the host calls a
// function. plain says that the heap is as a host's, in which a script has the most turns.
func onPrimitives(t *testing.T, f func(t *testing.T, r *Runtime, plain bool)) {
	heaps, elsewhere := cursorHeaps, map[string]string{"optimizing": "poison, minors, steps", "tiers": "poison, majors", "baseline": "poison"}
	if !countsJudged() {
		heaps = map[string]testConfig{"the process's settings": {}}
	}
	for _, m := range arrayWalkModes {
		if notBuilt(m.cfg) {
			continue
		}
		for heapName, checks := range heaps {
			if strings.Contains(elsewhere[m.name], heapName) {
				continue
			}
			t.Run(m.name+"/"+heapName, func(t *testing.T) {
				t.Parallel()
				cfg, test := m.cfg, testConfig{}
				if cfg.test != nil {
					test = *cfg.test
				}
				test.heapChecks, test.heapSteps = checks.heapChecks, checks.heapSteps
				cfg.test = &test
				r := newTestRuntime(t, cfg)
				if m.set != nil {
					m.set(r)
				}
				turn := 0
				for name, fn := range map[string]NativeFunc{
					"collect": func(r *Runtime, _ Value, _ []Value) (Value, error) {
						if turn++; turn%16 == 0 {
							collectBelow(r, r.heap.CollectMajor)
						} else {
							collectBelow(r, r.heap.CollectMinor)
						}
						return Undefined, nil
					},
					"held": func(r *Runtime, _ Value, _ []Value) (Value, error) {
						vals, atoms := r.heap.HandleMarks()
						return Int(vals<<20 + atoms<<10 + len(r.held)), nil
					},
					"made": func(r *Runtime, _ Value, args []Value) (Value, error) {
						return r.Run(compileForTest(t, r.strGo(args[0].String())))
					},
					"goCalls": func(r *Runtime, _ Value, args []Value) (Value, error) {
						return r.Call(args[0], args[1], args[2:])
					},
				} {
					if err := r.SetProp(Obj(r.Global()), r.Intern(name), r.NewFunction(name, 0, fn)); err != nil {
						t.Fatal(err)
					}
				}
				f(t, r, heapName == "plain")
			})
		}
	}
}

func testdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

// TestArrayMethodsOnPrimitives: a method of Array.prototype called on a primitive works on
// one object made of it: its callback is given that one in every turn, collected around or
// not, and what it reads and converts, and in which order, is what it reads of any object.
func TestArrayMethodsOnPrimitives(t *testing.T) {
	t.Parallel()
	src := testdata(t, "array_primitives.js")
	wants := strings.Split(strings.TrimSpace(testdata(t, "array_primitives.want")), "\n")
	onPrimitives(t, func(t *testing.T, r *Runtime, _ bool) {
		gots := strings.Split(stressRun(t, r, src), "\n")
		if len(gots) != len(wants) {
			t.Errorf("%d lines, want %d", len(gots), len(wants))
		}
		for i, got := range gots[:min(len(gots), len(wants))] {
			if got != wants[i] {
				t.Fatalf("got  %s\nwant %s", got, wants[i])
			}
		}
	})
}

// TestArrayMethodsOnPrimitivesEveryWay: so it does whoever calls it: another built-in, a
// bound function, an accessor, a job, a proxy, the host, and a loop's hot call.
func TestArrayMethodsOnPrimitivesEveryWay(t *testing.T) {
	t.Parallel()
	src := testdata(t, "array_primitives_ways.js")
	const want = `a callback of map, as its this: 165 calls
a callback of Array.from: 165 calls
a callback of a Map's forEach: 165 calls
bound: 165 calls
bound, a callback: 165 calls
bound, of a replace: 165 calls
Reflect.apply: 165 calls
call, by call: 165 calls
a getter: 165 calls
a setter: 165 calls
a proxy's target: 165 calls
Go: 165 calls
call in a loop: 165 calls
its own method in a loop, arrays between: 165 calls
a then: 165 calls`
	onPrimitives(t, func(t *testing.T, r *Runtime, plain bool) {
		turns, of, want := 8, 5, want
		if !plain {
			turns, of, want = 3, 2, strings.ReplaceAll(want, "165", "66")
		}
		got := stressRun(t, r, fmt.Sprintf("var turns = %d, of = %d;\n", turns, of)+src)
		if err := r.DrainJobs(); err != nil {
			t.Fatal(err)
		}
		got += "\n" + stressRun(t, r, `"a then: " + jobs.calls + " calls" + (jobs.wrong.length ? ", wrong: " + jobs.wrong[0] : "")`)
		if got != want {
			t.Errorf("got\n%s\nwant\n%s", got, want)
		}
		// From Go with no script under way.
		at, err := r.Run(compileForTest(t, `Array.prototype.at`))
		if err != nil {
			t.Fatal(err)
		}
		if v, err := r.Call(at, Str(r.newString("cab")), []Value{Int(1)}); err != nil || !v.IsString() || r.strGo(v.String()) != "a" {
			t.Errorf("at of a string, called by the host: %v, %v", v, err)
		}
	})
}

// TestArrayMethodsOnPrimitivesThrow: where something throws half way nothing is left held.
func TestArrayMethodsOnPrimitivesThrow(t *testing.T) {
	t.Parallel()
	src := testdata(t, "array_primitives_thrown.js")
	const want = `half way: at copyWithin every fill filter find findIndex findLast findLastIndex flat flatMap forEach includes indexOf join lastIndexOf map reduce reduceRight slice some sort splice toSorted toSpliced with shift toLocaleString toReversed unshift 138
TypeError: pop push reverse shift unshift 13
-: toLocaleString toReversed fill reverse with 14`
	onPrimitives(t, func(t *testing.T, r *Runtime, _ bool) {
		if got := stressRun(t, r, src); got != want {
			t.Errorf("got\n%s\nwant\n%s", got, want)
		}
	})
}

// TestPrimitiveComesToAnothersFrame: a method applied without a frame on a primitive, which
// no leaf's check lets through, is told of in a heap that is checked.
func TestPrimitiveComesToAnothersFrame(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true}}})
	at, err := r.Run(compileForTest(t, `Array.prototype.at`))
	if err != nil {
		t.Fatal(err)
	}
	said := ""
	fn := r.NewFunction("host", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		defer func() { said = fmt.Sprint(recover()) }()
		return r.callNative(r.objFn(at.Object()), Str(r.newString("cab")), []Value{Int(1)})
	})
	if _, err := r.Call(fn, Undefined, nil); err != nil {
		t.Error(err)
	}
	if !strings.Contains(said, "initArrayExtras") || !strings.Contains(said, " came to a primitive receiver, and the frame is ") || !strings.Contains(said, "hostFunc") {
		t.Errorf("the call ended with %q", said)
	}
}
