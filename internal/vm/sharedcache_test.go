package vm

import (
	"testing"
	"unsafe"
)

// A read whose own cache has given up is answered by the realm's shared
// cache (sharedProp), of entries in pairs: reads of own properties and of
// prototypes' at one and two levels, across forty layouts, stay right as
// a prototype's method is replaced, a property is added to a prototype in
// front of the one that had it, and one is deleted.
func TestSharedCacheMegamorphic(t *testing.T) {
	t.Parallel()
	src := `
		function Base() {} Base.prototype.kind = function () { return "base"; };
		var classes = [];
		for (var c = 0; c < 40; c++) {
			(function (c) {
				function K() { this.id = c; for (var k = 0; k < c % 7; k++) this["f" + k] = k; }
				K.prototype = Object.create(Base.prototype);
				if (c % 5 == 0) K.prototype.kind = function () { return "k" + c; };
				classes.push(K);
			})(c);
		}
		var objs = [];
		for (var i = 0; i < 120; i++) objs.push(new classes[i % 40]());
		function sum() { var s = ""; for (var i = 0; i < objs.length; i++) { var o = objs[i]; s += o.id + o.kind() + (o.f2 === undefined ? "-" : o.f2) + ";"; } return s; }
		var out = [];
		for (var r = 0; r < 30; r++) sum();
		out.push(sum());
		Base.prototype.kind = function () { return "B"; };
		out.push(sum());
		classes[3].prototype.kind = function () { return "three"; };
		out.push(sum());
		delete classes[5].prototype.kind;
		out.push(sum());
		var h = 0;
		for (var j = 0; j < out.length; j++) for (var k = 0; k < out[j].length; k++) h = (h * 31 + out[j].charCodeAt(k)) | 0;
		[out[0].slice(0, 40), out[1].slice(0, 40), out[2].slice(0, 60), out[3].slice(0, 80), h].join("|")`
	var answers []string
	for range 1 {
		r := newTestRuntime(t, Config{})
		v, err := r.Run(compileForTest(t, src))
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		answers = append(answers, v.String().Go())
	}
	// Node's answer, and the interpreter's before the cache was of pairs.
	const want = "0k0-;1base-;2base-;3base2;4base2;5k52;6b|0k0-;1B-;2B-;3B2;4B2;5k52;6B2;7B-;8B-;9B|0k0-;1B-;2B-;3three2;4B2;5k52;6B2;7B-;8B-;9B-;10k102;11B2;12|0k0-;1B-;2B-;3three2;4B2;5B2;6B2;7B-;8B-;9B-;10k102;11B2;12B2;13B2;14B-;15k15-;1|-1921851682"
	for i, got := range answers {
		if len(got) < len(want) || got[:len(want)] != want {
			t.Errorf("run %d: got %s", i, got)
		}
	}
}

// Two reads whose entries share a pair of the shared cache each keep one
// there, whatever is filled between them: a fill puts its entry first in
// its pair and moves the one there second (sharedProp). Read in the order
// a, c, b, d -- a and b of one pair, c and d of another, as the four
// objects of TestRegNativeMegaProps' warm rounds had been at one run's
// addresses -- the entries had been placed by one turn for the whole
// cache, which every fill flips: a and b, two fills apart, took the same
// entry of their pair each time, and so did c and d, and each read
// replaced the other's, none of them answered after the first round.
func TestSharedCachePairKeepsBoth(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	x := r.atoms.intern("x")
	// Objects of prototypes of their own, each with x, grouped by the pair
	// their layouts' entries for x go to, as sharedProp finds it.
	pairOf := func(s *shape) uintptr {
		mix := (uint64(uintptr(unsafe.Pointer(s)))>>4 ^ uint64(x)<<24) * 0x9e3779b97f4a7c15
		return uintptr(mix>>(64-sharedCacheBits)) &^ 1
	}
	byPair := map[uintptr][]*Object{}
	var two [][]*Object
	for i := 0; len(two) < 2 && i < 20000; i++ {
		p := newObject(r.proto.object, ClassObject)
		p.setOwnRaw(x, Int(7), propDefault)
		r.ensureProtoShape(p)
		// The first object made on p keeps p in its table, a layout no
		// entry is made for: the second has p in its layout.
		newObject(p, ClassObject)
		o := newObject(p, ClassObject)
		s := r.ensureShape(o)
		if s == nil || s.unique || o.flags&objPolyProto != 0 || r.dictObject(o) {
			t.Fatalf("object %d: no shared layout", i)
		}
		k := pairOf(s)
		byPair[k] = append(byPair[k], o)
		if len(byPair[k]) == 2 {
			two = append(two, byPair[k])
		}
	}
	if len(two) < 2 {
		t.Fatal("no two pairs of two layouts")
	}
	a, b, c, d := two[0][0], two[0][1], two[1][0], two[1][1]
	held := func(o *Object) bool {
		i := pairOf(o.shape)
		return r.shared != nil && (r.shared[i].shape == o.shape && r.shared[i].key == x || r.shared[i+1].shape == o.shape && r.shared[i+1].key == x)
	}
	misses := 0
	for round := 0; round < 8; round++ {
		for _, o := range []*Object{a, c, b, d} {
			if round > 0 && !held(o) {
				misses++
			}
			if v, ok := r.sharedProp(o, x); !ok || v != Int(7) {
				t.Fatalf("round %d: %v, %v; want 7, answered", round, v, ok)
			}
		}
	}
	if misses != 0 {
		t.Errorf("%d of the 28 reads after the first round found no entry", misses)
	}
}
