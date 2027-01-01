//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// The in operator's cache (hasCache) holds four answers to a set, the
// newest first, so that the four keys of one layout prop_in_keyed asks in
// turn keep their entries wherever their addresses put them: with two to a
// set, three of them had shared one in a run -- by the strings' and the
// layout's addresses -- and every visit of them called Go, 72 calls of 96
// turns, and none in the run beside it while the collector marked
// (TestJITSameWorkWhileMarking). Its four answers each have an entry its
// code finds: no call of Go, and the same exits, while the collector marks
// or not.
func TestJITInKeyedSameWorkWhileMarking(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `var global_res;
function prop_in_keyed(n)
{
    var obj = { a: 1, b: 2, c: 3 }, keys = ["a", "z", "c", "y"], j, s = 0;
    for (j = 0; j < n; j++) {
        if (keys[j & 3] in obj) s++;
    }
    global_res = s;
    return n;
}`
	var work [2]jitMarkingWork
	for i, marking := range []bool{false, true} {
		func() {
			defer jitMarkingHeldForTest()()
			if marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			fn, err := r.GetProp(Obj(r.Global()), r.Intern("prop_in_keyed"))
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
			for range 2 {
				if res := r.RegNativeCall(fn, []Value{Float(32)}, false); res.Err != nil {
					t.Fatal(res.Err)
				}
			}
			calls = 0
			st0 := r.RegNativeStats()
			if res := r.RegNativeCall(fn, []Value{Float(96)}, false); res.Err != nil {
				t.Fatal(res.Err)
			}
			st := r.RegNativeStats()
			got, err := r.GetProp(Obj(r.Global()), r.Intern("global_res"))
			if err != nil || got.Number() != 48 {
				t.Fatalf("marking %v: global_res %v, %v; want 48", marking, got, err)
			}
			if st.Entries == st0.Entries {
				countFatalf(t, "marking %v: prop_in_keyed did not run natively", marking)
			}
			work[i] = jitMarkingWork{calls: uint64(calls), hosts: st.Hosts - st0.Hosts, interpreted: st.Interpreted - st0.Interpreted}
			if calls != 0 {
				countErrorf(t, "marking %v: %d calls of Go in 96 turns, want none", marking, calls)
			}
		}()
	}
	if work[0] != work[1] {
		countErrorf(t, "%+v, and while marking %+v", work[0], work[1])
	}
}

// Keys made by concatenation -- of 64 bytes or more (ropeThreshold) -- are
// ropes until something reads their text. A key's first in reaches Go
// (hasQuick), which atomizes it -- toPropertyName flattens it in place --
// before the answer is noted, and the next in of the same string finds it
// there, by its pointer, in native code and in the interpreter's handler
// alike.
// (A key made anew at each in is a new string, which no entry, noted by
// the string's pointer, ever answers.) Twenty such keys of one layout:
// none called Go once each had been asked, but for the keys of a set of
// hasCache that more of them than it has ways fall in, by their addresses
// (hasSetOf): those evict each other in turn, each of their asks a call of
// Go. Five of the twenty in one set of four had failed the test in about
// one run in 3,000, with 50 calls -- five keys asked ten times each.
func TestJITInRopeKeys(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, ropeKeysSrc(20)+`
function inRopes(n) { var s = 0; for (var j = 0; j < n; j++) if (keys[j % 20] in obj) s++; global_res = s; return n }`)); err != nil {
		t.Fatal(err)
	}
	keys := ropeKeys(t, r)
	crowded := ropeKeysCrowded(r, keys)
	calls := ropeKeysAsked(t, r, 130)
	if want := 10 * crowded; calls > want || crowded == 0 && calls != 0 {
		countErrorf(t, "%d calls of Go in 200 turns over %d keys made as ropes, %d of them in sets they overfill; want %d at most", calls, len(keys), crowded, want)
	}
}

// TestJITInRopeKeysCrowded is TestJITInRopeKeys with five keys chosen of
// two hundred so that their addresses put them in one set of hasCache, and
// fifteen others in sets of their own: the five call Go at their asks, as
// the cache keeps four, and the fifteen never.
func TestJITInRopeKeysCrowded(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, ropeKeysSrc(200))); err != nil {
		t.Fatal(err)
	}
	all := ropeKeys(t, r)
	o := globalObject(r, "obj")
	bySet := map[uint64][]int{}
	for i, k := range all {
		s := hasSetOf(k.String(), r.objShape(o))
		bySet[s] = append(bySet[s], i)
	}
	var chosen []int
	for _, ks := range bySet {
		if len(ks) > hasCacheWays {
			chosen = append(chosen, ks[:hasCacheWays+1]...)
			break
		}
	}
	if chosen == nil {
		t.Skip("no set of hasCache holds five of the two hundred keys")
	}
	for _, ks := range bySet {
		if len(chosen) < 20 && len(ks) <= hasCacheWays && hasSetOf(all[ks[0]].String(), r.objShape(o)) != hasSetOf(all[chosen[0]].String(), r.objShape(o)) {
			chosen = append(chosen, ks[0])
		}
	}
	if len(chosen) != 20 {
		t.Skipf("%d keys chosen, want 20", len(chosen))
	}
	src := "var all = keys; keys = ["
	for _, i := range chosen {
		src += fmt.Sprintf("all[%d],", i)
	}
	src += "]; function inRopes(n) { var s = 0; for (var j = 0; j < n; j++) if (keys[j % 20] in obj) s++; global_res = s; return n }"
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	crowded := ropeKeysCrowded(r, ropeKeys(t, r))
	if crowded != hasCacheWays+1 {
		countFatalf(t, "%d keys in sets they overfill, want %d", crowded, hasCacheWays+1)
	}
	want := 0
	for _, i := range chosen {
		if i%3 != 0 {
			want += 10
		}
	}
	calls := ropeKeysAsked(t, r, want)
	if calls == 0 || calls > 10*crowded {
		countErrorf(t, "%d calls of Go in 200 turns, five keys in one set of four ways; want some, %d at most", calls, 10*crowded)
	}
}

// ropeKeysSrc makes n keys of a rope's length, keys, and gives obj two of
// each three of them.
func ropeKeysSrc(n int) string {
	return fmt.Sprintf(`var global_res, keys = [], obj = {}
var prefix = "a_property_name_prefix_long_enough_that_its_concatenations_are_ropes_"
for (var i = 0; i < %d; i++) { keys.push(prefix + i); if (i %% 3) obj[prefix + i] = i }`, n)
}

// ropeKeys is the script's keys, some of them ropes.
func ropeKeys(t *testing.T, r *Runtime) []Value {
	t.Helper()
	ka, err := r.GetProp(Obj(r.Global()), r.Intern("keys"))
	if err != nil {
		t.Fatal(err)
	}
	keys := r.objElems(ka.Object())
	ropes := 0
	for _, k := range keys {
		if r.heap.StringKind(heap.Ref(k.String())) == heap.KindConsString {
			ropes++
		}
	}
	if ropes == 0 {
		t.Fatal("no key is a rope: the test asks nothing of ropes")
	}
	return keys
}

// ropeKeysCrowded is how many of keys are in sets of hasCache, for obj's
// layout, that more than hasCacheWays of them are in.
func ropeKeysCrowded(r *Runtime, keys []Value) int {
	o := globalObject(r, "obj")
	n := map[uint64]int{}
	for _, k := range keys {
		n[hasSetOf(k.String(), r.objShape(o))]++
	}
	crowded := 0
	for _, c := range n {
		if c > hasCacheWays {
			crowded += c
		}
	}
	return crowded
}

// ropeKeysAsked runs inRopes twice over 40 turns, then counts the calls of
// Go of a run of 200, whose count of keys found must be want.
func ropeKeysAsked(t *testing.T, r *Runtime, want int) int {
	t.Helper()
	fn, err := r.GetProp(Obj(r.Global()), r.Intern("inRopes"))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
	for range 2 {
		if res := r.RegNativeCall(fn, []Value{Float(40)}, false); res.Err != nil {
			t.Fatal(res.Err)
		}
	}
	calls = 0
	ran := jitRanForTest(t, r)
	if res := r.RegNativeCall(fn, []Value{Float(200)}, false); res.Err != nil {
		t.Fatal(res.Err)
	}
	ran()
	if got, err := r.GetProp(Obj(r.Global()), r.Intern("global_res")); err != nil || got.Number() != float64(want) {
		t.Fatalf("global_res %v, %v; want %d", got, err, want)
	}
	return calls
}

// Four keys of one layout whose addresses put them in one set of hasCache
// each keep their entry: asked in turn, none calls Go once each has been
// asked -- a loop of 400 turns over them calls it as often as one over
// one key. A fifth key
// of the set takes the newest place, and the oldest of the four -- the
// first noted -- leaves.
func TestJITHasCacheFourWays(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, `var global_res, obj = { a: 1, b: 2, c: 3 }, keys = []
for (var i = 0; i < 4000; i++) keys.push("key" + i)
function inSome(ks, n) { var s = 0; for (var j = 0; j < n; j++) if (ks[j % ks.length] in obj) s++; global_res = s; return n }`)); err != nil {
		t.Fatal(err)
	}
	global := func(name string) Value {
		v, err := r.GetProp(Obj(r.Global()), r.Intern(name))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	sh := r.ensureShape(global("obj").Object())
	keys := r.objElems(global("keys").Object())
	sets := map[uint64][]int{}
	var five []int
	for i, k := range keys {
		set := hasSetOf(k.String(), sh)
		if sets[set] = append(sets[set], i); len(sets[set]) == 5 {
			five = sets[set]
			break
		}
	}
	if five == nil {
		t.Fatal("no five keys share a set")
	}
	idx := make([]string, len(five))
	for i, k := range five {
		idx[i] = fmt.Sprintf("keys[%d]", k)
	}
	if _, err := r.Run(compileForTest(t, `var pick1 = [`+idx[0]+`], pick4 = [`+strings.Join(idx[:4], ", ")+`], pick5 = [`+strings.Join(idx, ", ")+`]`)); err != nil {
		t.Fatal(err)
	}
	fn := global("inSome")
	calls := 0
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.goCallWork = func() { calls++ } })
	run := func(pick string, n int) {
		t.Helper()
		if res := r.RegNativeCall(fn, []Value{global(pick), Float(float64(n))}, false); res.Err != nil {
			t.Fatal(res.Err)
		}
	}
	for range 2 {
		run("pick4", 40)
		run("pick1", 40)
	}
	// What a run of the loop makes besides its ins, which one key, whose
	// entry nothing displaces, measures: the four keys' ins make no more.
	// No poll falls in either run (jitPollsHeldForTest).
	calls = 0
	held := jitPollsHeldForTest(t, r)
	run("pick1", 400)
	held()
	base := calls
	calls = 0
	held = jitPollsHeldForTest(t, r)
	ran := jitRanForTest(t, r)
	run("pick4", 400)
	ran()
	held()
	if calls != base {
		countErrorf(t, "four keys of one set: %d calls of Go in 400 turns, one key %d, want as many", calls, base)
	}
	set := hasSetOf(keys[five[0]].String(), sh)
	ways := r.turnCachesBack().has[set*hasCacheWays : (set+1)*hasCacheWays]
	for w, i := range []int{3, 2, 1, 0} {
		if ways[w].key != keys[five[i]].String() {
			countSkipf(t, "way %d holds another key than the %dth noted", w, i+1)
		}
	}
	run("pick5", 5)
	if ways[0].key != keys[five[4]].String() {
		countErrorf(t, "the fifth key is not the newest of its set")
	}
	for w := range ways {
		if ways[w].key == keys[five[0]].String() {
			countErrorf(t, "the oldest key is still in way %d", w)
		}
	}
	for w, i := range []int{3, 2, 1} {
		if ways[w+1].key != keys[five[i]].String() {
			countErrorf(t, "way %d holds another key than the %dth noted", w+1, i+1)
		}
	}
}
