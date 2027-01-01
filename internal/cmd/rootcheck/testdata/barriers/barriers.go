// Package barriers has a payload and what writes into it, each write a
// barrier is owed and not told of marked, and beside it what is in order.
package barriers

type Value uint64
type Object uint32
type Visitor struct{}

func (*Visitor) VisitValue(Value)        {}
func (*Visitor) VisitRecord(int, uint32) {}
func (*Visitor) PassesSeen() bool        { return false }

type Runtime struct {
	*Realm
	last Value
}

// Realm is a record.
type Realm struct {
	proto    Value
	recordID uint32
	count    Value // which no tracer reads
	// These a minor collection passes over, but for what is new.
	names    map[string]*Realm
	kept     map[Object]bool
	found    []Value
	keptNew  newRoots
	everSeen Value
}

type newRoots []Object

func (n *newRoots) add(o Object) { *n = append(*n, o) }

func (re *Realm) TraceRecord(v *Visitor) {
	v.VisitValue(re.proto)
	if v.PassesSeen() {
		v.VisitValue(re.everSeen)
	} else {
		for _, r := range re.names {
			v.VisitRecord(0, r.recordID)
		}
		for o := range re.kept {
			v.VisitValue(Value(o))
		}
		re.finds(func(x Value) { v.VisitValue(x) })
	}
	v.VisitValue(re.everSeen)
}

func (re *Realm) finds(f func(Value)) {
	for _, x := range re.found {
		f(x)
	}
}

type member struct {
	fn   Value
	name string
}

// site is a cache, whose realm a collection clears where it is dead.
type site struct {
	realm *Realm
	made  Value
}

type payload struct {
	of    *Realm
	sites []site
	list  []member
	one   Value
	more  map[string]Value
	keys  map[Object]bool
	count int
	next  Value // which no tracer reads
	owner Object
	array [2]member
	kept  uint32 // a record's number
}

func (p *payload) TracePayload(v *Visitor) {
	for _, m := range p.list {
		v.VisitValue(m.fn)
	}
	v.VisitValue(p.of.proto)
	v.VisitRecord(0, p.of.recordID)
	v.VisitRecord(0, p.kept)
	for _, s := range p.sites {
		v.VisitValue(s.made)
		v.VisitValue(s.realm.proto)
	}
	visitRest(v, p)
}

func visitRest(v *Visitor, p *payload) {
	v.VisitValue(p.one)
	for _, x := range p.more {
		v.VisitValue(x)
	}
	for o := range p.keys {
		v.VisitValue(Value(o))
	}
}

const None Value = 0

func (r *Runtime) collect()                 {}
func (r *Runtime) barrier(Object)           {}
func (r *Runtime) touch(*Realm)             {}
func (r *Runtime) attach(Object, any)       {}
func (r *Runtime) data(Object) *payload     { return nil }
func (r *Runtime) script(f func(*Runtime))  { f(r); r.collect() }
func (r *Runtime) made() (Object, *payload) { return 0, nil }
func give(p *payload, v Value)              { p.one = v }
func (p *payload) setOne(v Value)           { p.one = v }
func (r *Runtime) known(o Object, v Value)  { r.data(o).one = v }

func (r *Runtime) plain(o Object, v Value) {
	p := r.data(o)
	p.list = append(p.list, member{fn: v}) // want
	p.one = v                              // want
	p.more["x"] = v                        // want
	p.keys[o] = true                       // want
	p.list[0].fn = v                       // want
	p.count, p.next = 1, v
	p.list[0].name = "x"
	p.one = None
	p.list = p.list[:0]
	p.list = append(p.list, member{name: "y"})
}

func (r *Runtime) told(o Object, v Value) {
	p := r.data(o)
	p.one = v
	r.barrier(o)
	r.barrier(o)
	p.more["x"] = v
}

func (r *Runtime) late(o Object, v Value) {
	r.data(o).one = v // want
	r.collect()
	r.barrier(o)
}

func (r *Runtime) asking(o Object, re *Realm, v Value) {
	p := r.data(o)
	p.one = v // want
	if p.count > 0 {
		r.barrier(o)
	}
	r.collect()
	p.one = v // want
	if p.count > 0 {
		return
	}
	r.barrier(o)
	r.collect()
	if p.count > 0 {
		p.one = v
		if re.recordID != 0 && p.owner != 0 {
			r.barrier(o)
		}
	}
	p.list = p.array[:0]
	r.collect()
	p.next = v
	p.more["x"] = v // want
}

func (r *Runtime) aliased(o Object, v Value) {
	l := r.data(o).list
	l[0].fn = v                // want
	copy(l, []member{{fn: v}}) // want
	m := &r.data(o).list[1]
	m.fn = v // want
	n := *m
	n.fn = v
}

func (r *Runtime) fresh(o Object, v Value) {
	p := &payload{}
	p.one = v
	r.collect()
	p.list = []member{{fn: v}}
	r.attach(o, p)
	p.one = v
	r.collect()
	p.one = v // want
	_, q := r.made()
	q.one = v
}

func (r *Runtime) asked(o Object, v Value) {
	give(r.data(o), v)  // want
	r.data(o).setOne(v) // want
	r.collect()
	give(&payload{}, v)
	r.data(o).setOne(v)
	r.barrier(o)
}

func (r *Runtime) literal(o Object, v Value) {
	r.script(func(r *Runtime) {
		r.data(o).one = v // want
	})
	r.barrier(o)
}

func (r *Runtime) records(o Object, re *Realm, v Value) {
	p := r.data(o)
	p.of = re // want
	p.sites[0].realm = re
	p.sites[0].made = v // want
	s := &p.sites[1]
	s.realm = re
	s.made = v // want
	p.of.count = v
	p.of.proto = v // want
}

func (r *Runtime) realms(re *Realm, v Value) {
	r.proto = v
	re.proto = v // want
	r.collect()
	r.Realm = re // want
	r.collect()
	r.Realm = re
	r.touch(re)
}

// What some collections pass over is told of in the current realm too, where the list
// of what is new does as well, and in another its barrier alone.
func (r *Runtime) passed(o Object, re *Realm, v Value) {
	r.names["x"] = re   // want
	r.kept[o] = true    // want
	r.found = []Value{} // no reference
	l := r.found
	l[0] = v // want
	r.everSeen, r.proto = v, v
	delete(r.kept, o)
	r.names = map[string]*Realm{}
	r.collect()
	r.names["x"] = re
	r.touch(r.Realm)
	r.collect()
	r.kept[o] = true
	r.keptNew.add(o)
	r.collect()
	re.kept[o] = true // want
	re.keptNew.add(o)
	r.collect()
	re.kept[o] = true
	r.touch(re)
}

func (r *Runtime) numbers(o Object, re *Realm) {
	p := r.data(o)
	p.kept = re.recordID // want
	p.kept = 0
	p.of.recordID = 3
	p.count = 4
	r.collect()
	p.kept = re.recordID
	r.barrier(o)
}

type header struct{ Flags uint32 }

const FlagLogged = 1

func (r *Runtime) Header(Object) *header { return nil }
func (r *Runtime) RememberOwner(Object)  {}

// The barrier's test in place.
func (r *Runtime) inPlace(o, other Object, v Value) {
	p := r.data(o)
	p.one = v
	if r.Header(o).Flags&FlagLogged == 0 {
		r.RememberOwner(o)
	}
	r.collect()
	p.one = v
	if h := o; p.owner != 0 && r.Header(h).Flags&FlagLogged == 0 {
		p.count++
		r.RememberOwner(h)
	}
	r.collect()
	p.one = v // want
	if r.Header(other).Flags&FlagLogged == 0 {
		r.RememberOwner(o)
	}
	r.collect()
	p.one = v // want
	if r.Header(o).Flags&FlagLogged != 0 {
		r.RememberOwner(o)
	}
	r.collect()
	p.one = v // want
	r.RememberOwner(o)
	r.collect()
	p.one = v // want
	if p.count > 0 && r.Header(o).Flags&FlagLogged == 0 {
		r.RememberOwner(o)
	}
	r.collect()
	p.one = v // want
	if r.Header(o).Flags&FlagLogged == 0 {
		o = other
		r.RememberOwner(o)
	}
	r.collect()
	p.one = v // want
	if r.Header(o).Flags&FlagLogged == 0 {
		p.count++
	}
}

// layout has the keys of the one before it, and its index.
type layout struct {
	keys  []member
	index *index
	side  *payload
	lent  bool
}

type index struct {
	recent []Value
	sub    index2
}

type index2 struct{ last Value }

func (l *layout) TracePayload(v *Visitor) {
	for _, m := range l.keys {
		v.VisitValue(m.fn)
	}
	for _, x := range l.index.recent {
		v.VisitValue(x)
	}
	v.VisitValue(l.index.sub.last)
	v.VisitValue(l.side.one)
}

func handed(keys []member, x *index) *layout { return nil }
func copied(keys []member, x *index) *layout { return nil }

func (r *Runtime) own(s *layout, v Value) {
	n := handed(s.keys, s.index)
	n.lent, n.side = true, &payload{one: v}
	n.keys = []member{{fn: v}}
	n.index = &index{recent: []Value{v}}
	n.side = s.side
}

func (r *Runtime) through(s *layout, v Value) {
	n := handed(s.keys, s.index)
	n.keys[0] = member{fn: v}              // want
	n.keys[1].fn = v                       // want
	copy(n.keys, []member{{fn: v}})        // want
	copy(n.keys[1:], []member{{fn: v}})    // want
	n.keys = append(n.keys, member{fn: v}) // want
	n.index.recent[0] = v                  // want
	n.index.recent = []Value{v}            // want
	n.index.sub.last = v                   // want
	k := n.keys
	k[0] = member{fn: v}              // want
	copy(k, []member{{fn: v}})        // want
	n.keys = append(k, member{fn: v}) // want
	m := &n.keys[0]
	m.fn = v // want
	x := n.index
	x.recent[0] = v // want
}

func (r *Runtime) either(s *layout, v Value, seen bool) {
	var n *layout
	if seen {
		n = handed(s.keys, s.index)
	} else {
		n = copied(s.keys, s.index)
	}
	n.lent = true
	n.keys[0].fn = v // want
}

func (r *Runtime) copies(s *layout, v Value) {
	n := copied(s.keys, s.index)
	n.keys[0].fn = v
	k := n.keys
	k[1].fn = v
	n.keys = append(n.keys, member{fn: v})
	n.index.recent[0] = v // want
}
