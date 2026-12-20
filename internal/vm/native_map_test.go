//go:build amd64 || arm64

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// Only the first step, the end and a due interrupt need Go on a walk
// over live keys or values.
func TestRegNativeMapStep(t *testing.T) {
	// Serial: nativeCounting holds the collector.
	if verifyShapes {
		t.Skip("the shape checks are the Go handlers' alone")
	}
	nativeCheck(t, `
		let m = new Map(), s = new Set(), out = [];
		for (let i = 0; i < 100; i++) {
			let k = {i}, v = {i: i * 2};
			m.set(k, v);
			s.add(v);
		}
		for (let k of m.keys()) out.push(k.i);
		for (let v of m.values()) out.push(v.i);
		for (let k of s) out.push(k.i);
		out.join()`, `
		let m = new Map(), s = new Set(), sum = 0;
		for (let i = 0; i < 1000; i++) { m.set(i, 2*i); s.add(i) }
		for (let k of m.keys()) sum += k;
		for (let v of m.values()) sum += v;
		for (let k of s) sum += k;
		String(sum)`, bytecode.RIterNext)
}

// An iterator can be stepped to exhaustion by the loop body. A clear
// changes its generation, and a replacement next affects only a new loop.
func TestRegNativeMapStepChanges(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, nativeConfig(true))
	v, err := r.Run(compileForTest(t, `
		let m = new Map([[1,"a"], [2,"b"], [3,"c"], [4,"d"]]);
		let it = m.values(), out = "", next = it.next;
		for (let x of it) {
			out += x;
			if (x === "a") it.next = () => ({done:true});
			if (x === "b") { m.delete(3); m.set(5,"e") }
			if (x === "d") { m.clear(); m.set(6,"f"); m.set(7,"g") }
			if (x === "g") { next.call(it); m.set(8,"h") }
		}
		let s = new Set([1,2,3,4]), keys = s.keys();
		for (let k of keys) {
			out += k;
			if (k === 2) keys.next();
		}
		out + ":" + next.call(it).done`))
	if err != nil || v.String().Go() != "abdfg124:true" {
		t.Fatalf("got %v, %v, want abdfg124:true", v, err)
	}
}
