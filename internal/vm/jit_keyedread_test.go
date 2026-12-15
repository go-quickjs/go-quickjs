//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestJITKeyedReadTablesAndPrimitives checks Go's keyed read for native
// code (jitKeyedRead) answers a dictionary's own property and a
// primitive's property by a name: each loop gives the interpreter's
// answer, and once a first run has learned its reads, makes them with none
// left at an exit.
// Refused, a null-prototype object used as a map, and a name read on a
// string -- Web Tooling's chai, lebab and source-map -- had left native
// code at every read.
func TestJITKeyedReadTablesAndPrimitives(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	t.Parallel()
	for _, c := range []struct {
		name, src string
		want      float64
	}{
		{"dictionary", `
			function flag(obj, key, value) {
				var flags = obj.__flags || (obj.__flags = Object.create(null));
				if (arguments.length === 3) flags[key] = value; else return flags[key];
			}
			function run() {
				var s = 0;
				for (var i = 0; i < 20000; i++) {
					var o = {};
					flag(o, "ssfi", i); flag(o, "lockSsfi", 1);
					s += flag(o, "lockSsfi") + (flag(o, "negate") === undefined ? 2 : 0);
				}
				return s;
			}`, 60000},
		{"primitives", `
			var K = "$$$tag$$$", L = "length", M = "zz";
			String.prototype.zz = 7; Number.prototype.zz = 3;
			function f(a, k) { return a[k] }
			function run() {
				var s = 0;
				for (var i = 0; i < 100000; i++) {
					var r = i & 3;
					var v = r == 0 ? f("abc", K) : r == 1 ? f("abcd", L) : r == 2 ? f("x", M) : f(i, M);
					s += v === undefined ? 1 : v;
				}
				return s;
			}`, 25000 * (1 + 4 + 7 + 3)},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			want := c.want
			r := newTestRuntime(t, Config{JIT: true})
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			jitDefaultsForTest(r)
			if _, err := r.Run(compileForTest(t, c.src)); err != nil {
				t.Fatal(err)
			}
			// A first run learns what the reads meet; the second is made
			// natively. Without the native handlers (QJS_NONATIVE) the
			// runtime has no JIT: the answers alone.
			exits := func() uint64 {
				if r.jit == nil {
					return 0
				}
				return r.jit.regHostOps[bytecode.RGetIndex]
			}
			for run := 0; run < 2; run++ {
				before := exits()
				v, err := r.Run(compileForTest(t, "run()"))
				if err != nil {
					t.Fatal(err)
				}
				if got := v.Number(); got != want {
					t.Fatalf("run %d: got %v, want %v", run, got, want)
				}
				if n := exits() - before; run == 1 && n != 0 {
					t.Errorf("%d element reads left native code at an exit", n)
				}
			}
			if r.jit != nil && len(r.jit.regCache) == 0 {
				t.Fatal("nothing compiled")
			}
		})
	}
}
