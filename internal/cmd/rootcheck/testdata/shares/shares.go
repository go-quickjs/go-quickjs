// Package shares has data that several functions share, and what writes it and
// compares its address, each that is wrong marked, and beside it what is in
// order.
package shares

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
