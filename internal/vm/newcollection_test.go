package vm

import (
	"testing"
)

// collectionSrc makes Maps, Sets, WeakMaps and WeakSets of each kind of
// argument, by functions run often enough for native code, and reads the size
// of those that have one: of receivers of the wrong kind too, of subclasses,
// and of an object with a size of its own.
const collectionSrc = `
	var k0 = {}, k1 = {};
	function empty() { return [new Map(), new Set(), new WeakMap(), new WeakSet()] }
	function given(x) { return [new Map(x), new Set(x), new WeakMap(x), new WeakSet(x)] }
	function named(x) { var m = new Map(); m.a = x; return m }
	function size(o) { return o.size }
	function thrown(f, x) { try { f(x); return "no" } catch (e) { return e.constructor.name + (e.stack.includes("Map") ? "@Map" : "") } }
	function works(c) {
		c[0].set(k0, 1); c[1].add(k0); c[2].set(k0, 2); c[3].add(k0);
		return [c[0].get(k0), c[1].has(k0), c[2].get(k0), c[3].has(k0), c[0].size, c[1].size, c.map(x => Object.prototype.toString.call(x)).join("")].join();
	}
	class M extends Map { get b() { return this.size + 1 } }
	class O extends Map { get size() { return "own" } }
	function F() {}
	var out;
	function turn(i) {
		var r = [], e = empty(), again = empty();
		r.push(works(e), works(given(undefined)), works(given(null)), size(again[0]) + size(again[1]));
		r.push(e.map((x, i) => Object.getPrototypeOf(x) === [Map, Set, WeakMap, WeakSet][i].prototype).join());
		r.push(size(named(i)), named(i).a === i, size(new Map([[1, 2], [3, 4]])), size(new Set([1, 1, 2])));
		r.push(thrown(given, 1), thrown(given, {}), thrown(() => Map()), thrown(() => WeakSet()));
		r.push(new M([[1, 1]]).b, size(new M()), new M() instanceof M, size(new O()));
		r.push(Object.getPrototypeOf(Reflect.construct(Map, [], F)) === F.prototype, size(Reflect.construct(Set, [], F)) === undefined);
		r.push(thrown(size, Map.prototype), thrown(size, Object.create(new Set())), size({size: 4}), size([]));
		return r.join("|");
	}
	function run(n) { var s = {}; for (var i = 0; i < n; i++) s[turn(i)] = 1; return Object.keys(s).join(" // ") }`

const collectionWant = "1,true,2,true,1,1,[object Map][object Set][object WeakMap][object WeakSet]|" +
	"1,true,2,true,1,1,[object Map][object Set][object WeakMap][object WeakSet]|" +
	"1,true,2,true,1,1,[object Map][object Set][object WeakMap][object WeakSet]|0|true,true,true,true|" +
	"0|true|2|2|TypeError@Map|TypeError@Map|TypeError@Map|TypeError|2|0|true|own|true|true|TypeError@Map|TypeError|4|"

// TestNewCollection checks what `new Map()` and the like make, with a frame and
// without (newCollection), and what a read of size answers.
func TestNewCollection(t *testing.T) {
	t.Parallel()
	for _, cfg := range []Config{{}, Config{}.withNative(false), Config{JIT: true}.withNative(true), {MemoryLimit: 1 << 30}} {
		r := newTestRuntime(t, cfg)
		stressRun(t, r, collectionSrc+"; 1")
		if got := stressRun(t, r, "run(300)"); got != collectionWant {
			t.Errorf("JIT %v:\ngot  %s\nwant %s", cfg.JIT, got, collectionWant)
		}
		// The realm's own, whatever the global's name is.
		if got := stressRun(t, r, `var was = Map; Map = function () { this.size = "mine" }; var a = size(new Map()) + size(new was());
			delete was.prototype.constructor; Map = was; a + size(new Map())`); got != "mine00" {
			t.Errorf("JIT %v: got %s, want mine00", cfg.JIT, got)
		}
	}
}
