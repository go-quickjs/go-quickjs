package vm

import "testing"

// A cache gives a layout it can remember only to a prototype that has
// properties and a loose shape. A receiver like that -- a dictionary with a
// null prototype -- keeps its loose one, or every key added to it would make
// a new layout.
func TestProtoShapeOnlyForPrototypes(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	key := r.atoms.intern("k")
	dict := r.newObj(0, ClassObject)
	r.objSetOwnRaw(dict, key, Int(1), propDefault)
	c := propCache{shape: noShape}
	for i := 0; i < 3; i++ {
		r.cachedProp(&c, dict, key)
	}
	if r.objShape(dict) == nil || !r.objShape(dict).loose {
		t.Errorf("a dictionary read through a cache was given a shape a cache remembers")
	}

	proto := r.newObj(0, ClassObject)
	r.objSetOwnRaw(proto, key, Int(2), propDefault)
	child := r.newObj(proto, ClassObject)
	c = propCache{shape: noShape}
	r.cachedProp(&c, child, key)
	if v, ok := r.cachedProp(&c, child, key); !ok || v.Number() != 2 {
		t.Errorf("read through the prototype = %v %v, want a cache hit of 2", v, ok)
	}
}
