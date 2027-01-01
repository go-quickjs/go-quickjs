// Package host uses package elems as the public package uses the engine's.
package host

import "github.com/go-quickjs/go-quickjs/internal/cmd/rootcheck/testdata/elems"

// decode is a conversion of a list by its elements, the first of which may run a script
// that empties the list.
func decode(r *elems.Runtime, o elems.Object) []elems.Value {
	list := r.Elements(o)
	out := make([]elems.Value, len(list))
	for i, v := range list { // want
		out[i] = convert(r, v)
	}
	return out
}

func convert(r *elems.Runtime, v elems.Value) elems.Value { return r.Number(v) }

func copied(r *elems.Runtime, o elems.Object) []elems.Value {
	out := make([]elems.Value, r.Count(o))
	for i, v := range r.Elements(o) {
		out[i] = v
	}
	return out
}

// Host is what a host implements.
type Host interface{ Name() string }

func named(r *elems.Runtime, o elems.Object, h Host) elems.Value {
	list := r.Elements(o)
	_ = h.Name()
	return list[0] // want
}
