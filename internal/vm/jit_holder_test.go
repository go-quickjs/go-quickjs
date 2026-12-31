//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
)

// holderSetup reads values from the cells of objects that nothing holds
// but a keep cell or another object's cell, and uses them after calls of
// Go and stores that could lose those objects: an exec's array read for
// its [0] or its groups, then more calls whose results could take the
// array's keep cell; o.p[0] and o.p.q read, then o.p written. Each string
// is made at the call, so that a collection frees it with its holder.
const holderSetup = `
function execs(n) {
  var out = [];
  for (var i = 0; i < n; i++) {
    var s = "x" + i + "y".repeat(i);
    out.push(/x(\d+)/.exec(s)[0], /(?<y>y+)$/.exec(s + "y")?.groups.y,
      "a,b".split(/,/).length, /(\d)/.exec(s)[1], s.split(/y/).length);
  }
  return out.join();
}
function elem(o) {
  var x = o.p[0];
  o.p = null;
  return x + "a,b".split(/,/).length + "c,d,e".split(/,/).length;
}
function prop(o) {
  var x = o.p.q;
  o.p = 1;
  return x + "a,b".split(/,/).length + "c,d,e".split(/,/).length;
}
function stores(n) {
  var out = [];
  for (var i = 0; i < n; i++) {
    out.push(elem({p: ["s" + i + "t".repeat(i)]}), prop({p: {q: "u" + i + "v".repeat(i)}}));
  }
  return out.join();
}
`

// A value read from an object's cell is read there again by an exit, so the
// object must stay reachable while the value is used (ssa's Holder): the
// keep cell an exec's array is in stays the array's while its [0] is live,
// and a store over the cell an object was read from keeps the values read
// from that object. With a collection at every call of Go, the code read
// those values' words from freed memory: wrong strings, or a fault at
// 0xdeadbeef under GODEBUG=clobberfree=1.
func TestJITHolderKept(t *testing.T) {
	// Serial: forces collections (runtime.GC at every call of Go), each of
	// every running test's heap.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	calls := 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.goCallWork = func() {
			calls++
			runtime.GC()
		}
	})
	stack := Config{StackSize: collectingStack}
	for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}} {
		jitAgreesForTestIn(t, stack, c, holderSetup, `execs(4)`, `execs(4)`, `execs(4)`, `stores(4)`, `stores(4)`, `stores(4)`)
	}
	if calls == 0 {
		t.Error("no call of Go")
	}
}

// A chain's validity cell guards the slot, whose contents can change
// without breaking the cell. Both an inherited method and a value read
// for a return must see a replacement at the same nonzero offset.
func TestJITHolderLoad(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		name := "idle"
		if marking {
			name = "marking"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			both := jitBothForTest(t, `
				class Parent { first() { return -1 } method() { return 2 } }
				class Child extends Parent {}
				Parent.prototype.value = "old"
				const obj = new Child()
				function read(o) { return o.value }
				function call(o) { return o.method() }
				function run(n) {
					let s = 0
					for (let i = 0; i < n; i++) s += call(obj)
					return read(obj) + s
				}`)
			both.agree(t, "run(2000)", "run(2000)")
			both.script(t, `
				Parent.prototype.method = function () { return 7 }
				Parent.prototype.value = "new"`)
			both.agree(t, "run(2000)", "run(2000)")
			both.script(t, `Object.defineProperty(Parent.prototype, "value", {get() { return "getter" }})`)
			both.agree(t, "run(2000)")
			jitNativeForTest(t, both.jit, "run")
		})
	}
}
