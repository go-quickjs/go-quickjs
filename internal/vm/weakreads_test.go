//go:build quickjs_verify

package vm

import (
	"fmt"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/weakref"
)

// weakReadsKnown are the functions that read weak pointers in the turns of
// TestVerifyWeakReadsOfTurns, and how often each may in 3,000 of one program's: those that
// few of the turns come to, and the verifier's own checks. The list only shrinks.
var weakReadsKnown = map[string]int{
	// A turn after one that asked for the caches it let go of.
	"vm.(*Runtime).turnCachesTake": weakReadsFew,
	// Compiles.
	"vm.(*jitState).regCalledFnsWalk.func1": weakReadsFew,
	"vm.jitKey.gone":                        weakReadsFew,
	// Collections of the heap: one waits for one cycle of Go's at the most.
	"vm.goneFn":                                 weakReadsFew,
	"vm.(*jitWeakClosure).sweep":                weakReadsFew,
	"vm.(*jitState).sweepWeakMajor.func1":       weakReadsFew,
	"vm.(*jitState).megaAwayClear":              weakReadsFew,
	"vm.(*jitState).lookAtUnit":                 weakReadsFew,
	"vm.(*jitState).regInUseOf":                 weakReadsFew,
	"vm.(*Runtime).traceJITKeptTemplates.func4": weakReadsFew,
	// Checks.
	"vm.(*jitState).checkJITSwept.func5": math.MaxInt,
	"vm.(*jitWeakClosure).holds":         math.MaxInt,
	"vm.(*Runtime).jitScanRecordAt":      math.MaxInt,
	"vm.jitWalkCheckRunN.func3":          math.MaxInt,
	"vm.jitGensCheck":                    math.MaxInt,
}

// weakReadsPutOff are the looks after a cycle of Go's, which wait while the next marks, but
// no longer than until that has ended: they read none where one cycle ends, and may where
// two do.
var weakReadsPutOff = map[string]bool{
	"vm.(*Runtime).idleLook < vm.(*Runtime).endTurn": true,
	"vm.jitKey.gone < vm.(*jitState).regDropGone":    true,
}

// weakReadsFew is far less than one in a turn.
const weakReadsFew = 300

// TestVerifyWeakReadsOfTurns: a host's calls, once the code they run is warm, read no weak pointer
// while Go's collector marks, but for the few of weakReadsKnown: such a read waits where the
// marking is about to end.
func TestVerifyWeakReadsOfTurns(t *testing.T) {
	// Serial: counts the process's reads, and holds the collector.
	defer holdCollectorNow(t)()
	for _, c := range []struct{ name, setup string }{
		{"calls", `function f(a){return a+1} function turn(i){let s=0;for(let k=0;k<20;k++)s+=f(k);return s}`},
		{"closures", `function turn(i){let a=[];for(let k=0;k<20;k++)a.push(()=>k+i);return a.map(f=>f()).length}`},
		{"templates", "function tag(s,...v){return s.length+v.length} function turn(i){let n=0;for(let k=0;k<20;k++)n+=tag`a${i}b${k}c`;return n}"},
		{"classes", `class A{#p=1;constructor(x){this.x=x} get v(){return this.#p+this.x}} class B extends A{constructor(x){super(x);this.y=1}} function turn(i){let n=0;for(let k=0;k<20;k++)n+=new B(k).v;return n}`},
		{"classes made", `function turn(i){class A{constructor(){this["k"+(i%50)]=1} m(){return 1}} return new A().m()}`},
		{"objects", `function turn(i){let o={};for(let k=0;k<20;k++)o["p"+k]=k;return Object.keys(JSON.parse(JSON.stringify(o))).length}`},
		{"layouts", `var n=0;function turn(i){let o={};for(let k=0;k<5;k++)o["q"+(n++%5000)]=k;return n}`},
		{"regular expressions", `function turn(i){return "abc-def".replace(/(\w+)-(\w+)/,"$2-$1").match(/d(.)f/)[1]+"x,y".split(",").length}`},
		{"maps", `var m=new Map(),w=new WeakMap(),r;function turn(i){let k={i};m.set(i%100,k);w.set(k,i);r=new WeakRef(k);return w.get(m.get(i%100))+(r.deref()?1:0)}`},
		{"finalization", `var fr=new FinalizationRegistry(()=>{});function turn(i){fr.register({},i);return i}`},
		{"promises", `var c=0;async function g(i){await null;c+=i} function turn(i){g(i);return c}`},
		{"generators", `function*g(n){for(let i=0;i<n;i++)yield i} function turn(i){let s=0;for(const x of g(10))s+=x;return s}`},
		{"typed arrays", `var u=new Uint8Array(1000);function turn(i){for(let k=0;k<100;k++)u[k]=k+i;return new Float64Array(10).length+u[3]}`},
		{"large arrays", `function turn(i){return new Array(20000).fill(i).length+new Uint8Array(200000).length}`},
		{"eval", `function turn(i){return eval("1+"+i%7)+Function("a","return a+"+(i%5))(1)}`},
		{"dates", `function turn(i){return new Date(i*1e6).toISOString().length+[3,1,2].sort((a,b)=>a-b)[0]}`},
		{"errors", `function turn(i){try{null.x}catch(e){return e.message.length}}`},
		{"proxies", `var p=new Proxy({},{get:(t,k)=>1});function turn(i){return p.a+p.b}`},
	} {
		for _, jit := range []bool{false, true} {
			if jit && !jitBuilt {
				continue
			}
			t.Run(fmt.Sprint(c.name, " jit=", jit), func(t *testing.T) {
				// Serial: counts the process's reads.
				turns := weakReadTurns(t, c.setup, jit)
				turns(3000)
				start, missed := gcEpoch.Load(), uint32(0)
				reads := weakref.Count("vm.weakReadTurn", func() {
					turns(1500)
					runtime.GC()
					// One that began before the finalizer of the last had made what
					// counts the next is not counted, and another is run.
					for since := time.Now(); gcEpoch.Load() == start; runtime.Gosched() {
						if time.Since(since) > time.Second {
							runtime.GC()
							missed++
							since = time.Now()
						}
					}
					turns(1500)
				})
				cycles := gcEpoch.Load() - start + missed
				for by, n := range reads {
					reader, _, _ := strings.Cut(by, " < ")
					most := weakReadsKnown[reader]
					if weakReadsPutOff[by] {
						if most = 0; cycles > 1 { // one that the heap asked for
							continue
						}
					}
					if n > most {
						t.Errorf("%s: %d reads in 3,000 turns, want %d at most", by, n, most)
					}
				}
			})
		}
	}
}

// weakReadTurns is turns of a host's that call setup's turn.
func weakReadTurns(t *testing.T, setup string, jit bool) func(n int) {
	r := newTestRuntime(t, Config{JIT: jit})
	if jit {
		jitDefaultsForTest(r)
		idleClocksForTest(t, r) // it lets go of what cycles of Go's found dead
	}
	r.SetEvaluator(captureEvaluator)
	if _, err := entryRun(t, r, setup+"; var turns = 0"); err != nil {
		t.Fatal(err)
	}
	fn := compileForTest(t, "turn(turns++)")
	return func(n int) {
		for range n {
			if err := weakReadTurn(r, fn); err != nil {
				t.Fatal(err)
			}
		}
	}
}

//go:noinline
func weakReadTurn(r *Runtime, fn *bytecode.Function) (err error) {
	g := r.EnterEntry(true, nil)
	defer g.ExitTo(&err)
	_, err = r.Run(fn)
	g.Complete()
	return err
}
