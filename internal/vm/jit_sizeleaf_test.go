//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strconv"
	"strings"
	"testing"
)

// TestJITSizeLeaf checks that native code reads the size of a Map and of a Set
// with no call of Go that makes a frame, of a subclass's too, as the entries
// come and go, and that where a site's receiver is no such object, or has a
// size of its own, or the getter is another, the read answers what it is.
func TestJITSizeLeaf(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	r.jitStress = jitStressConfig{}
	r.SetJITWarmUp(20, 20)
	stressRun(t, r, `
		class M extends Map {}
		var m = new Map([[1, 1]]), st = new Set([1, 2]), sub = new M([[1, 1], [2, 2], [3, 3]]);
		function sizes(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.size; return s }
		function grown(o, n) { var s = 0; for (var i = 0; i < n; i++) { o.add(i); s += o.size; if (i % 3 == 0) o.delete(i) } return s }
		function size(o) { return o.size }
		var sizeOf = Object.getOwnPropertyDescriptor(Map.prototype, 'size').get;
		function called(o) { try { return sizeOf.call(o) } catch (e) { return e.constructor.name } }
		function thrown(o) { try { return size(o) } catch (e) { return e.constructor.name } }
		for (var i = 0; i < 300; i++) { sizes(m, 20); sizes(st, 20); sizes(sub, 20); grown(new Set(), 20); size(m); called(m) }`)
	before, entries := r.jit.goCalls, r.JITStats().SSAEntries
	const src = "[sizes(m, 1000), sizes(st, 1000), sizes(sub, 1000), grown(new Set(), 1000)].join()"
	if got, want := stressRun(t, r, src), "1000,2000,3000,333667"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if n := r.jit.goCalls - before; n > 20 {
		countErrorf(t, "%d calls of Go with a frame at 4,000 reads", n)
	}
	if r.JITStats().SSAEntries == entries {
		countErrorf(t, "nothing was run as native code")
	}
	for _, c := range [][2]string{
		{"thrown(Map.prototype)", "TypeError"},
		{"thrown(Object.create(m))", "TypeError"},
		{"thrown(Object.setPrototypeOf(new Set([1]), Map.prototype))", "TypeError"},
		{"[called(sub), called(st), called({}), called(1), called(Map.prototype)].join()", "3,TypeError,TypeError,TypeError,TypeError"},
		{"size({size: 'own'})", "own"},
		{"size(Object.defineProperty(new Map(), 'size', {value: 'own'}))", "own"},
		{"[size(m), size(st), size(sub)].join()", "1,2,3"},
		{"Object.defineProperty(Map.prototype, 'size', {get() { return 'other' }}); [size(m), size(sub), size(st)].join()", "other,other,2"},
	} {
		if got := stressRun(t, r, c[0]); got != c[1] {
			t.Errorf("%s is %s, want %s", c[0], got, c[1])
		}
	}
}

// TestJITGetterLeafRefuses checks getters that are other built-ins with a leaf,
// which a script may give any property: native code's read is what the leaf
// answers, of the receiver and no argument, and where the leaf refuses the
// receiver, code goes on after the read as the built-in itself answers or
// throws, on the first refusal and on those after it. A built-in with a check
// that a memory meter refuses is not taken for one.
func TestJITGetterLeafRefuses(t *testing.T) {
	t.Parallel()
	const spaced = "function(){ return ' a ' }"
	for _, c := range []struct {
		name, get, on, want, leaf string
	}{
		{"has", "Map.prototype.has", "new Map([[undefined, 1]])", "true", "answers"},
		{"getUndefined", "Map.prototype.get", "new Map([[undefined, 'u']])", "u", "answers"},
		{"isArray", "Array.isArray", "{}", "false", "is not taken"},
		{"String", "String", "{}", "", "answers"},
		{"trim", "String.prototype.trim", "Object.create({toString: " + spaced + "})", "a", "is not taken"},
		{"hasOfASet", "Map.prototype.has", "new Set()", "TypeError: Map.prototype.has called on an incompatible receiver", "refuses"},
		{"sizeOfAnObject", "Object.getOwnPropertyDescriptor(Map.prototype, 'size').get", "{}", "TypeError: Map.prototype.size called on an incompatible receiver", "refuses"},
		{"toFixed", "Number.prototype.toFixed", "{}", "TypeError: this is not a number", "refuses"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(30, 30)
			stressRun(t, r, `var made = 0, P = Object.getPrototypeOf(`+c.on+`), get = `+c.get+`;
				P = Object.create(P, {x: {get: get}});
				function make() { return Object.setPrototypeOf(`+c.on+`, P) }
				var o = make(), other = make();
				function read(o, n) { var v, i = 0; for (; i < n; i++) { made++; v = o.x } return v }
				function reads(o, n) { made = 0; try { return String(read(o, n)) } catch (e) { return String(e) } }`)
			for i, turns := range []int{1, 3000, 3000, 3000} {
				src := "reads(" + []string{"o", "other"}[i&1] + ", " + strconv.Itoa(turns) + ") + '|' + made"
				made := turns
				if strings.HasPrefix(c.want, "TypeError") {
					made = 1
				}
				for range 100 {
					if got, want := stressRun(t, r, src), c.want+"|"+strconv.Itoa(made); got != want {
						t.Fatalf("%d turns: got %s, want %s", turns, got, want)
					}
				}
			}
			// The last reads alone, as the rest of the script calls leaves too:
			// nearly all of a run's, but where the code was judged slow, as
			// collections forced within it have it, and the interpreter makes
			// some.
			fast, least := uint64(0), uint64(2900)
			for i := 0; i < 100 && c.leaf != "refuses" && fast < least; i++ {
				at := r.jit.leafFast
				stressRun(t, r, "read(o, 3000)")
				fast = max(fast, r.jit.leafFast-at)
				if r.jit.slowJudged != ([2]uint64{}) {
					least = 1
				}
			}
			if c.leaf != "answers" {
				least = 0
			}
			if fast < least || least == 0 && fast != 0 || r.jit.leafRefused != 0 != (c.leaf == "refuses") {
				t.Errorf("the leaf %s: it answered %d reads in native code, and leaves refused %d times", c.leaf, fast, r.jit.leafRefused)
			}
		})
	}
}

// TestJITSizeOfOthers reads the size of Maps no leaf answers for: another
// realm's, whose getter runs in its own realm; one behind a proxy, with a
// handler and with none; and subclasses' objects, one with a getter of its own
// and one whose getter asks super's, whose read of the Map's own native code
// may take from the leaf: that is not asked there.
func TestJITSizeOfOthers(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ on, want string }{
		{"realm.theirs", "2"},
		// A TypeError of the getter's realm, not of the reader's.
		{"Object.create({}, {size: {get: realm.get}})", "falseTypeError"},
		{"new Proxy(m, {})", "trueTypeError"},
		{"new Proxy(m, {get(o, k) { return k + o.size }})", "size1"},
		{"new Own()", "own"},
		{"new More(m)", "11"},
	} {
		t.Run(c.on, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			r.jitStress = jitStressConfig{}
			r.SetJITWarmUp(30, 30)
			stressRun(t, r, `
				class Own extends Map { get size() { return 'own' } }
				class More extends Map { get size() { return super.size + 10 } }
				var realm = {}, m = new Map([[1, 1]]);
				function size(o, n) { var v, i = 0; for (; i < n; i++) v = o.size; return v }
				function sizes(o, n) { try { return size(o, n) } catch (e) { return (e instanceof TypeError) + e.name } }`)
			re := r.NewRealm()
			for name, src := range map[string]string{"theirs": "new Map([[1, 1], [2, 2]])", "get": "Object.getOwnPropertyDescriptor(Map.prototype, 'size').get"} {
				v, err := r.RunIn(re, compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				realm, err := r.GetProp(Obj(r.Global()), r.Intern("realm"))
				if err != nil {
					t.Fatal(err)
				}
				if err := r.SetProp(realm, r.Intern(name), v); err != nil {
					t.Fatal(err)
				}
			}
			stressRun(t, r, "var o = "+c.on)
			for range 100 {
				if got := stressRun(t, r, "'' + sizes(o, 1) + sizes(o, 200)"); got != c.want+c.want {
					t.Fatalf("got %s, want %s twice", got, c.want)
				}
			}
			if n := r.jit.leafFast; n != 0 && c.on != "new More(m)" {
				t.Errorf("native code took a leaf's answer %d times", n)
			}
		})
	}
}
