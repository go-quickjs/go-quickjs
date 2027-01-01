//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strconv"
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

// TestJITKeyedReadLeavesMegaAlone checks that a read by a computed key,
// which native code never looks up in the megamorphic cache, puts nothing
// there: words a table does not have, looked up as a tokenizer looks up
// keywords, had each pushed an entry of a site's out. A site that names
// its key and has given up its own cache fills it as before.
func TestJITKeyedReadLeavesMegaAlone(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	t.Parallel()
	r := jitRuntimeForTest(t, Config{JIT: true})
	run := func(src string, want float64) {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil || v.Number() != want {
			t.Fatalf("%s: got %v, %v, want %v", src, v, err, want)
		}
	}
	run(`
		var keywords = {if: 1, for: 2, while: 3}, words = ["if", "for", "while"], objects = [], held = [];
		for (var i = 0; i < 40; i++) {
			words.push("word" + i);
			var w = {}; w["word" + i] = 1; held.push(w);   // a name an atom has, while its object lives
			var o = {}; o["p" + i] = i; objects.push(o);
		}
		function lookup() {
			var s = 0;
			for (var i = 0; i < words.length; i++) s += keywords[words[i]] === undefined ? 10 : keywords[words[i]];
			return s;
		}
		function named() {
			var s = 0;
			for (var i = 0; i < objects.length; i++) s += objects[i].missing === undefined ? 1 : 0;
			return s;
		}
		var s = 0;
		for (var i = 0; i < 200; i++) s += lookup() + named();
		s`, 200*(406+40))
	if r.jit == nil {
		return // The Go table's: no native code.
	}
	if n := r.jit.regHostOps[bytecode.RGetIndex]; n > 100 {
		countErrorf(t, "%d element reads left native code at an exit", n)
	}
	table := globalObject(r, "keywords")
	filled := func() (words, missing int) {
		r.turnCachesBack()
		for i := range 40 {
			if key, ok := r.atoms.lookup("word" + strconv.Itoa(i)); !ok {
				countSkipf(t, "no atom word%d", i)
			} else if r.jit.megaAnswers(table, key) {
				words++
			}
		}
		key, _ := r.atoms.lookup("missing")
		for _, v := range r.objElems(globalObject(r, "objects")) {
			if r.jit.megaAnswers(v.Object(), key) {
				missing++
			}
		}
		return words, missing
	}
	// A collection's cycle ending in the turn, or a flush, may have emptied
	// the cache since the last read: the turns are run again until one shows
	// the named site's.
	for try := 0; ; try++ {
		words, missing := filled()
		if words != 0 {
			countFatalf(t, "%d of 40 computed keys are in the megamorphic cache", words)
		}
		if missing != 0 {
			break
		}
		if try == 20 {
			countSkipf(t, "a named key's read is not in the megamorphic cache")
		}
		run("lookup() + named()", 446)
	}
}
