package vm

import (
	"os"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// midwayConfigs are the runtimes of the tests below: each interpreter as it is, and with a
// collection at every safepoint, a look for stores it was not told of before each, and
// what is dead written over. Where the process's own settings collect, each is with those
// alone.
func midwayConfigs() map[string]Config {
	cfgs := map[string]Config{}
	for _, native := range nativeModes {
		name := "Go's handlers"
		if native {
			name = "native handlers"
		}
		cfgs[name] = Config{test: &testConfig{}}.withNative(native)
		if !countsJudged() {
			continue
		}
		cfgs[name+", collecting"] = Config{test: &testConfig{heapChecks: &heap.Checks{
			Stress: heap.StressMinor, Remembered: 1, Poison: true, VerifyMinor: true}}}.withNative(native)
	}
	return cfgs
}

// TestArrayChangedMidway: a method that writes into an array, and a store, find the array
// as it is then, whatever a getter, a comparison or an argument's valueOf did to it in the
// middle of the call: emptied it, had its elements move or be shared, or made an element
// other than a plain one. The results are Node's, its own messages apart.
func TestArrayChangedMidway(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("testdata/array_midway.js")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/array_midway.want")
	if err != nil {
		t.Fatal(err)
	}
	wants := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(want), "\r\n", "\n")), "\n")
	for name, cfg := range midwayConfigs() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, cfg)
			defer r.Close()
			gots := strings.Split(stressRun(t, r, string(src)), "\n")
			if len(gots) != len(wants) {
				t.Fatalf("%d lines, want %d", len(gots), len(wants))
			}
			for i, got := range gots {
				if got != wants[i] {
					t.Errorf("got  %s\nwant %s", got, wants[i])
				}
			}
		})
	}
}

// TestArrayElementOverwritten: an element an array has is overwritten in the array alone
// that the store names, whichever realm's it is, its length is what it was, and the
// collector is told of what an old array is given.
func TestArrayElementOverwritten(t *testing.T) {
	t.Parallel()
	const src = `
	var out = [], say = (...x) => out.push(x.join(" "));
	// The receiver is another object: the element lands there. The arrays are no
	// literals, whose elements are shared until they are written to.
	var a = Array.of(1, 2, 3), b = Array.of(4, 5, 6);
	say(Reflect.set(a, 1, 9, b), a, b);
	var c = {};
	say(Reflect.set(a, 1, 9, c), a, c[1], Reflect.set(a, 1, 9, 5), a);
	// A method's super[i] goes to the array and lands in the method's object.
	var under = {__proto__: a, set1() { super[1] = 8 }};
	under.set1(); say(a, Object.keys(under), under[1]);
	// Arrays one literal makes share their elements until one is written to.
	var lit = () => [1, 2, 3], l1 = lit(), l2 = lit();
	l1.reverse(); Reflect.set(l2, 0, 7); say(l1, l2, lit());
	// Another realm's array by this realm's methods, and the other way.
	theirs.fill(7, 1); say(theirs, theirs instanceof Array);
	say(String(theirs.copyWithin.call(a, 0, 1)), theirs.reverse.call(a));
	// Lengths: of a dense array, of one with a far element, of one with nothing but a length.
	var far = [1, 2]; far[5000000] = 3;
	say([1, 2, 3].indexOf(3), [].lastIndexOf(1), far.indexOf(3, 4999999), far.at(-1), Array(7).includes(undefined));
	// Arguments share their values with the parameters.
	say((function (x, y) { [].reverse.call(arguments); return x + "" + y })(1, 2));
	// What only an old array holds.
	var few = [0, 0, 0, 0], many = Array(1100).fill(0);
	for (let k = 0; k < 40; k++) {
		for (const old of [few, many]) for (const i of [0, 3, 700])
			if (i in old) Reflect.set(old, i, k % 3 ? {at: i + k} : "s" + (i + k));
		[].reverse.call(few);
		[].copyWithin.call(many, 1, 0, 2);
	}
	say(JSON.stringify(few), JSON.stringify([many[0], many[1], many[2], many[3], many[700]]));
	out.join("\n")`
	const want = `true 1,2,3 4,9,6
true 1,2,3 9 false 1,2,3
1,2,3 1,set1 8
3,2,1 7,2,3 1,2,3
1,7,7 false
2,3,3 3,3,2
2 -1 5000000 3 true
21
["s42",0,0,"s39"] ["s39","s39",{"at":38},"s42","s739"]`
	for name, cfg := range midwayConfigs() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, cfg)
			defer r.Close()
			theirs := r.NewRealm()
			prev := r.pushRealm(theirs)
			v, err := r.Run(compileForTest(t, `[1, 2, 3]`))
			r.popRealm(prev)
			if err != nil {
				t.Fatal(err)
			}
			r.objSetOwnRaw(r.global, r.atoms.intern("theirs"), v, propDefault)
			if got := stressRun(t, r, src); got != want {
				t.Errorf("got\n%s\nwant\n%s", got, want)
			}
		})
	}
}
