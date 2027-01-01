// Package shares has data that several functions share, and what writes it and
// compares its address, each that is wrong marked, and beside it what is in
// order.
package shares

import "slices"

type Object uint32

type name struct {
	text string
	made bool
}

type closure struct{ code int }

type extra struct{ rare *int }

type data struct {
	name    name
	closure *closure
	extra   *extra
	home    Object
	planned bool
	counts  [2]int
}

func (d *data) setHome(o Object) { d.home = o }

type Runtime struct{ last *data }

func (r *Runtime) of(Object) *data  { return r.last }
func (r *Runtime) own(Object) *data { return &data{} }

func (r *Runtime) writes(o Object) {
	d := r.of(o)
	d.home = 1             // want
	d.name.made = true     // want
	d.extra.rare = nil     // want
	d.counts[1]++          // want
	*d = data{}            // want
	d.setHome(1)           // want
	r.of(o).planned = true // want
	d.closure.code = 1
	r.last = d
	e := d.extra
	e.rare = nil // want
}

func (r *Runtime) owns(o Object) {
	d := r.own(o)
	d.home = 1
	d.name.made = true
	d.extra.rare = nil
	d.setHome(1)
	r.own(o).setHome(1)
	r.own(o).planned = true
	n := &data{}
	n.home = 1
	var v data
	v.home = 1
	x := &v
	x.home = 1
}

// Its variable is the shared data's at first.
func (r *Runtime) both(o Object) {
	d := r.of(o)
	if d.planned {
		return
	}
	d = r.own(o)
	d.home = 1 // want
}

func plan(d *data) { d.planned = true }

func same(a, b *data, c, e *closure, o, p Object) bool {
	if a == nil || c != nil || o == p || a.closure.code == e.code {
		return true
	}
	return a == b || // want
		c != e || // want
		a.closure == c // want
}

// A key has the address in it, by itself, in a structure or in an array.
type key struct {
	from *closure
	argc int
}

type tables struct {
	byClosure map[*closure]int // want
	byKey     map[key]int      // want
	byPair    map[[2]*data]int // want
	// Its remark stands above it.
	// sharecheck: a sample's, in
	// two lines
	known    map[key]int
	unknown  map[key]int // want
	byObject map[Object]*closure
	byCode   map[int][]*closure
}

var all map[*data]bool // want

func maps(c *closure, seen map[*closure]bool) int { // want
	m := map[key]int{} // want
	m[key{from: c}]++
	n := map[Object]*closure{1: c}
	return len(m) + len(n) + len(seen)
}

func searches(cs []*closure, ks []key, os []Object, c *closure, k key) bool {
	if slices.Contains(os, 1) || slices.ContainsFunc(cs, func(x *closure) bool { return x.code == 1 }) {
		return true
	}
	cs = slices.Clone(cs)
	return slices.Contains(cs, c) || // want
		slices.Index(ks, k) >= 0 || // want
		slices.Equal(cs, cs[1:]) // want
}

func structures(a, b key, c, e *closure) bool {
	switch c {
	case nil:
		return false
	case e: // want
		return true
	}
	return a.argc == b.argc && a == b // want
}

func known(a, b key) bool { return a == b }

// A remark is for one comparison, and not for one of something else.
func remarked(a, b, c key, d, e *data, o, p Object) bool {
	if a == b { // sharecheck: a sample's
		return false
	}
	// sharecheck: a sample's, of the first alone
	if b == c || d == e { // want
		return false
	}
	// sharecheck: a sample's, with nothing to be for // want
	if o == p {
		return false
	}
	if a == c { // sharecheck: // want
		return false
	}
	return a == (key{}) || (key{}) == b
}
