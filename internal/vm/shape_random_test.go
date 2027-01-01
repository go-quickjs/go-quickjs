package vm

import (
	"fmt"
	"strings"
	"testing"
)

// randomKeysScript has step(n) make n changes, chosen by a generator of its
// own, to 24 objects and to a list of what each is to have: keys added, taken
// away, added again and made non-enumerable, prototypes changed, objects copied
// and let go of. Then it reads every key of every object, at a site for each key
// and by a computed one, and returns what differs.
const randomKeysScript = `
	var seed = %d
	function rnd(n) { seed = (seed * 1103515245 + 12345) %% 2147483648; return Math.floor(seed / 65536) %% n }
	var names = Array.from({length: 26}, (_, i) => i %% 9 == 8 ? String(i) : 'k' + i)
	var gets = [%s], sets = [%s]
	// Objects of many layouts that nothing keeps, each grown from one of few.
	function burst(n) {
		while (n--) {
			var o = {}
			for (var j = rnd(4), at = rnd(3); j > 0; j--) sets[at + j](o, 0)
			o['own' + ++v] = 0
		}
	}
	var protos = [Object.prototype, {inherited: 1}, null]
	var objs = [], has = [], v = 0
	function fresh(i) {
		var o = {}, m = new Map(), n = rnd(3) ? rnd(16) : 0, at = rnd(3)
		for (var j = 0; j < n; j++) { sets[at + j](o, ++v); m.set(names[at + j], v) }
		objs[i] = o; has[i] = m
	}
	for (var i = 0; i < 24; i++) fresh(i)
	function step(n) {
		while (n--) {
			var i = rnd(24), o = objs[i], m = has[i], k = rnd(26), name = names[k]
			switch (rnd(12)) {
			case 0: fresh(i); break
			case 1: case 2: case 3: delete o[name]; m.delete(name); break
			case 4: if (m.has(name)) Object.defineProperty(o, name, {enumerable: rnd(2) == 0}); break
			case 5: Object.setPrototypeOf(o, protos[rnd(3)]); break
			case 6: var c = {}; for (var key of m.keys()) c[key] = o[key]; objs[i] = c; break
			case 7: o['own' + ++v] = v; m.set('own' + v, v); break
			default: sets[k](o, ++v); m.set(name, v)
			}
		}
		var bad = []
		for (var i = 0; i < 24; i++) {
			var o = objs[i], m = has[i]
			for (var k = 0; k < 26; k++) {
				var want = m.get(names[k])
				if (gets[k](o) !== want || o[names[k]] !== want || Object.hasOwn(o, names[k]) !== m.has(names[k])) bad.push(i + '.' + names[k])
			}
			// Index keys come first, in their order, the others as they were added.
			var index = [...m.keys()].filter(k => k >= '0' && k <= '9').sort((a, b) => a - b)
			var keys = index.concat([...m.keys()].filter(k => !(k >= '0' && k <= '9')))
			if (Reflect.ownKeys(o).join() !== keys.join()) bad.push(i + ' has ' + Reflect.ownKeys(o) + ', want ' + keys)
			for (var k of keys) if (o[k] !== m.get(k)) bad.push(i + ':' + k)
		}
		return bad.join('; ')
	}
	0`

// Objects whose keys come and go, of layouts that share keys and indexes with
// layouts that major collections find dead between, have what they were given and
// nothing else, and the tree's count and what each layout counts of those grown
// from it are what there is.
func TestShapeRandomKeysAmongTheDead(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		for _, native := range []bool{false, true} {
			for seed := range 6 {
				t.Run(fmt.Sprintf("jit=%v/native=%v/%d", jit, native, seed), func(t *testing.T) {
					t.Parallel()
					testShapeRandomKeys(t, Config{JIT: jit}.withNative(native), seed+1)
				})
			}
		}
	}
}

func testShapeRandomKeys(t *testing.T, cfg Config, seed int) {
	r := newTestRuntime(t, cfg)
	var gets, sets strings.Builder
	for i := range 26 {
		at := fmt.Sprintf("o.k%d", i)
		if i%9 == 8 {
			at = fmt.Sprintf("o[%d]", i)
		}
		fmt.Fprintf(&gets, "o => %s, ", at)
		fmt.Fprintf(&sets, "(o, v) => { %s = v }, ", at)
	}
	if _, err := r.Run(compileForTest(t, fmt.Sprintf(randomKeysScript, seed, &gets, &sets))); err != nil {
		t.Fatal(err)
	}
	step, burst := compileForTest(t, `step(40)`), compileForTest(t, fmt.Sprintf(`burst(%d)`, letGoAtOnce+letGoAtOnce/4))
	for i := range 60 {
		v, err := r.Run(step)
		if err != nil {
			t.Fatal(err)
		}
		if bad := r.strGo(v.String()); bad != "" {
			t.Fatalf("after %d steps: %s", i+1, bad)
		}
		// Enough die at once for all to be taken out by what lives (keepLiving): not
		// under stress, which lets go of them as they are made.
		many := i%20 == 10 && seed%3 == 0 && countsJudged()
		if many {
			if _, err := r.Run(burst); err != nil {
				t.Fatal(err)
			}
		}
		if i%3 == 0 || many {
			r.turnCachesAway()
		}
		had := r.shapes.count
		r.heap.CollectMajor()
		if died := had - r.shapes.count; many && died <= letGoAtOnce {
			t.Fatalf("%d layouts die at once, want more than %d", died, letGoAtOnce)
		}
		if bad := layoutTreeFaults(r); bad != "" {
			t.Fatalf("after %d steps: %s", i+1, bad)
		}
	}
}
