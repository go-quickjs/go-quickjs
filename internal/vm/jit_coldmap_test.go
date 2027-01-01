//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// The calls of Go that code out of line makes in a closure (mir's addColdFunc)
// have the map of their own place, where more or less lives than at the
// function's end: a BigInt past what a Value holds, boxed, which a block of the
// heap with no room left has Go make, and an array too long for a pool. The
// compile's check of the slots that a map names finds a map of another place
// (checkWays), and what is read after the calls is as it was.
func TestJITColdCallMap(t *testing.T) {
	t.Parallel()
	const src = `
		function make(i) { return { at: i, name: 'n' + i, list: [i, i + 1] } }
		function big(o, p, s, a) {
			let t = '', sum = 0n
			for (let i = 0; i < a.length; i++) { t = o.name + p.name; sum += a[i]; o.last = a[i] }
			for (let i = 0; i < 6; i++) {
				const u = s + i, w = o.name + i, x = p.name + u
				sum += BigInt(u.length + w.length)
				if (i == 5) return t + u + w + x + sum + o.last + o.list[1]
			}
		}
		function long(o, p, s, n) {
			const a = new Array(n)
			return s + o.name + p.name + (o.list[1] + p.list[0]) + a.length + (0 in a)
		}
		const words = BigInt64Array.from([0x7e3779b97f4a7c15n, 5n, -0x7e3779b97f4a7c15n, 1n << 60n])
		const out = []
		for (let i = 0; i < 300; i++) {
			out.push(big(make(i), make(i + 1), 'x' + i, words))
			out.push(long(make(i), make(i + 1), 'x' + i, i % 4 == 3 ? 70000 + i : 5))
		}
		out.join()`
	want := stressRun(t, newTestRuntime(t, Config{}), src)
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.heap.SetChecks(heap.Checks{Stress: heap.StressMajor, VerifyHeap: true})
	if got := stressRun(t, r, src); got != want {
		t.Errorf("got\n%.2000s\nwant\n%.2000s", got, want)
	}
}
