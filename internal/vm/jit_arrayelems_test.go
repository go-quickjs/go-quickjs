//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

const arrayElemsSetup = `
	const mk = (K, n) => { const a = new K(n); for (let i = 0; i < n; i++) a[i] = i; return a }
	function sum(a, n) { let s = 0; for (let i = 0; i < n; i++) s += a[i] * 2; return s }
	function fill(a, n, k) { for (let i = 0; i < n; i++) a[i] = i * k; return a[n - 1] }
	function put(a, v, n) { for (let i = 0; i < n; i++) a[i] = v; return a[0] }
	function axpy(x, y, k, n) { for (let i = 0; i < n; i++) x[i] += k * y[i]; return x[n - 1] }
	const arr = mk(Array, 64), f64 = mk(Float64Array, 64), i8 = mk(Int8Array, 64), big = new BigInt64Array(64)
`

// An element's read or write whose site has met Arrays alone is guarded as
// an Array's, once for a loop, and tests no class at each access; and a
// site that then meets a typed array, or anything else, reads and writes it
// as the interpreter does, compiled again for both, a fixed few
// deoptimizations however long it goes on.
func TestJITArrayElements(t *testing.T) {
	// Serial: its subtests hold the collector.
	if !regNativeDefault {
		t.Skip("no lattice: the Go table records none")
	}
	for _, c := range []struct {
		name, warm, then string
		arrays           int
		guards           uint64
	}{
		{"read", "sum(arr, 64)", "sum(f64, 64) + sum(i8, 64)", 1, 1},
		{"write", "fill(arr, 64, 3)", "fill(f64, 64, 3) + fill(i8, 64, 1)", 1, 0},
		{"store", "put(arr, 'a', 64) + put(arr, 1, 64)", "put(f64, 2, 64) + put(i8, 300, 64) + String(put([1, 2], {}, 2))", 1, 0},
		{"both", "axpy(arr, arr, 0, 64)", "axpy(f64, arr, 1, 64) + axpy(arr, f64, 0, 64) + axpy(i8, i8, 1, 64)", 2, 2},
		{"others", "sum(arr, 64)", "sum('123', 3) + sum({0: 1, 1: 2}, 2) + sum([1, , 3], 3) + sum([1, 'x', true, null], 4)", 1, 2},
	} {
		for _, marking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/marking=%v", c.name, marking), func(t *testing.T) {
				// Serial: the collector is held.
				jitOSRAtCompileForTest(t)
				holdCollector(t)
				if marking {
					jitMarkingForTest(t)
				}
				known := 0
				jitTestSwitch(t, func(jc *jitTestConfig) {
					jc.ssaOptimized = func(_ *bytecode.Function, f *ssa.Func) { known = max(known, f.FactCounts.Arrays) }
				})
				src := fmt.Sprintf(`%s let out = ''; for (let r = 0; r < 300; r++) %s; out += %[2]s;
					for (let r = 0; r < 300; r++) { const v = %[3]s; if (r %% 100 === 0) out += ' ' + v; %[2]s } out`, arrayElemsSetup, c.warm, c.then)
				interp := newTestRuntime(t, Config{})
				wv, err := interp.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				r := newTestRuntime(t, Config{JIT: true})
				jitDefaultsForTest(r)
				got, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				if got, want := r.strGo(got.String()), interp.strGo(wv.String()); got != want {
					t.Errorf("%s, the interpreter %s", got, want)
				}
				if known < c.arrays {
					t.Errorf("%d accesses of a known Array in any compile, want %d", known, c.arrays)
				}
				if r.jit.guards > c.guards || r.jit.topDeopts != 0 {
					t.Errorf("%d guard failures, want at most %d", r.jit.guards, c.guards)
				}
			})
		}
	}
}

// TestJITArraysShortenedWhileMarking is TestArraysShortened in code compiled as while Go
// collects.
func TestJITArraysShortenedWhileMarking(t *testing.T) {
	t.Parallel()
	jitMarkingForTest(t)
	for _, m := range arrayWalkModes[2:] {
		arraysShortened(t, m.cfg, m.set, "poison")
	}
}

// A write through an alias or a call between the read and store can
// replace the number or shrink the array. A shared array must detach
// even when the read already checked the slot.
func TestJITNumericUpdate(t *testing.T) {
	t.Parallel()
	const setup = `
		function update(a,k,x) { a[k] = (a[k] + x) | 0; return a[k] }
		function change(a,b,k,v) {
			let n=a[k]; b[k]=v; a[k]=n+1; return a[k]
		}
		function shrink(a,k,f) {
			let n=a[k]; f(a); a[k]=n+1; return a.length+":"+a[k]
		}
		function keep(a) {}
		function cut(a) { a.length=0 }
		function warm() {
			const a=[3,5,7],b=[2,4,6]
			for(let i=0;i<1500;i++) {
				update(a,i%3,1)
				change(a,b,i%3,3)
				shrink(a,2,keep)
			}
			return a[0]
		}
		function copy() {
			let a=[1,2,3],b=a.slice()
			update(a,1,7)
			return a[1]+":"+b[1]
		}
		const a=[3,5,7]
	`
	jitAgreesForTest(t, setup, "warm()", "copy()", "change(a,a,1,{})", "shrink(a,2,cut)",
		"update(a,2,0.5)", "update([2,,4],1,7)", "update(new Uint8Array([254]),0,5)")
}
