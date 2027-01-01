// Package elems has one function for each way a slice or a pointer into an object's
// storage is used after a call that may give the object another, and beside each what is
// like it and in order. A line's want says what the check reports there.
package elems

import (
	"slices"
	"unsafe"
)

type Value uint64

type Object uint32

type Runtime struct {
	store  map[Object][]Value
	fields map[Object][]Value
	last   []Value
}

// The storage, what gives it another, and what runs a script.

//go:noinline
func (r *Runtime) elems(o Object) []Value { return r.store[o] }

// SliceWords is the words of a slice, to be read as one.
type SliceWords struct {
	At       unsafe.Pointer
	Len, Cap int
}

//go:noinline
func (r *Runtime) words(o Object) SliceWords {
	e := r.store[o]
	return SliceWords{unsafe.Pointer(unsafe.SliceData(e)), len(e), cap(e)} // want
}

//go:noinline
func (r *Runtime) slot(o Object, i int) *Value { return &r.fields[o][i] }

//go:noinline
func (r *Runtime) grow(o Object) { r.store[o] = append(r.store[o], 0) }

//go:noinline
func (r *Runtime) growFields(o Object) { r.fields[o] = append(r.fields[o], 0) }

//go:noinline
func (r *Runtime) run() Value { return Value(len(r.store)) }

//go:noinline
func (r *Runtime) collect() {}

// makes gives an object, new.
func (r *Runtime) makes() Object { return Object(alloc()) }

//go:noinline
func alloc() uint32 { return 7 }

func (r *Runtime) number(v Value) Value {
	if v == 0 {
		return r.run()
	}
	return v
}

func (r *Runtime) push(o Object, v Value) {
	if len(r.elems(o)) == cap(r.elems(o)) {
		r.grow(o)
	}
}

// Elements is for the packages around, which then hold storage.
func (r *Runtime) Elements(o Object) []Value { return r.elems(o) } // want

// Number is for them too, and Count, which gives none.
func (r *Runtime) Number(v Value) Value { return r.number(v) }

func (r *Runtime) Count(o Object) int { return len(r.elems(o)) }

// Each calls what another package gives it, for each element.
func (r *Runtime) Each(o Object, f func(Value)) {
	for _, v := range r.elems(o) { // want
		f(v)
	}
}

func use(...Value) {}

// What a conversion runs may take the storage from under the loop.
func ranged(r *Runtime, o Object) {
	for _, v := range r.elems(o) { // want
		r.number(v)
	}
	e := r.elems(o)
	for i, v := range e { // want
		use(Value(i), r.number(v))
	}
	for i := range r.elems(o) {
		use(Value(i), r.number(0))
	}
	for _, v := range r.elems(o) {
		if v == 0 {
			r.run()
			return
		}
		r.collect()
	}
}

func usedAfter(r *Runtime, o Object) {
	e := r.elems(o)
	use(e[0])
	r.run()
	use(e[1]) // want
	e = r.elems(o)
	use(e[2])
	n := len(e)
	r.run()
	use(Value(n), Value(len(e)))
}

// readAsSlice gives the elements as the words it was given of them.
func (r *Runtime) readAsSlice(o Object) []Value {
	w := r.words(o)
	return *(*[]Value)(unsafe.Pointer(&w))
}

func wordsAfter(r *Runtime, o Object) {
	e := r.readAsSlice(o)
	use(e[0])
	r.run()
	use(e[1]) // want
	w := r.words(o)
	use(*(*Value)(w.At))
	r.run()
	e = *(*[]Value)(unsafe.Pointer(&w)) // want
	w = r.words(o)
	r.collect()
	use((*(*[]Value)(unsafe.Pointer(&w)))[1])
}

func collected(r *Runtime, o Object) {
	e := r.elems(o)
	r.collect()
	use(e[1])
}

func grown(r *Runtime, o Object) {
	e := r.elems(o)
	r.push(o, 1)
	use(e[1]) // want
	p := r.slot(o, 1)
	r.push(o, 1)
	*p = 2
	r.growFields(o)
	*p = 2 // want
}

// What has been made here is not what e is of, but it is what e2 is of.
func grownOther(r *Runtime, o Object) {
	e := r.elems(o)
	out := r.makes()
	for _, v := range e {
		r.push(out, v)
	}
	e2 := r.elems(out)
	r.push(out, 1)
	use(e2[1]) // want
}

func renewed(r *Runtime, o Object, n int) {
	e := r.elems(o)
	if n > cap(e) {
		r.grow(o)
		e = r.elems(o)
	}
	use(e[1])
	for i := range n {
		if i == 7 {
			r.run()
			if n == 9 {
				continue
			}
			e = r.elems(o)
		}
		use(e[i]) // want
	}
}

func emptied(r *Runtime, o Object, n int) {
	e := r.elems(o)
	for i := range n {
		v := Value(0)
		if i < len(e) {
			v = e[i]
		}
		if v == 0 {
			e = nil
			r.run()
		}
	}
}

func written(r *Runtime, o Object) {
	r.elems(o)[1] = r.run() // want
	e := r.elems(o)
	e[2] = r.number(3)      // want
	r.elems(o)[r.run()] = 1 // want
	v := r.run()
	r.elems(o)[1] = v
}

func again(r *Runtime, o Object) {
	e := r.elems(o)
	for range 3 {
		r.number(e[0]) // want
	}
}

func arguments(r *Runtime, o Object) {
	two(r, r.elems(o), r.run()) // want
	two(r, r.elems(o), 1)
	held(r, r.elems(o))     // want
	held(r, r.elems(o)[1:]) // want
	e := part(r, o)
	pushes(r, o, e) // want
	pushes(r, r.makes(), e)
}

func two(r *Runtime, vs []Value, v Value) { use(vs[0], v) }

func held(r *Runtime, vs []Value) { forwarded(r, vs) }

func forwarded(r *Runtime, vs []Value) {
	r.run()
	use(vs...)
}

func pushes(r *Runtime, o Object, vs []Value) {
	for _, v := range vs {
		r.push(o, v)
	}
}

// A part of it, by way of a result.
func part(r *Runtime, o Object) (e []Value) {
	e = r.elems(o)
	return e[1:]
}

func calledBack(r *Runtime, o Object) {
	e := r.elems(o)
	slices.SortFunc(e, func(a, b Value) int { return int(r.number(a) - b) }) // want
	slices.SortFunc(e, func(a, b Value) int { return int(a - b) })
	each(3, func(i int) {
		use(e[i]) // want
		r.run()
	})
	each(3, func(i int) {
		r.run()
		use(e[i]) // want
	})
}

func each(n int, f func(int)) {
	for i := range n {
		f(i)
	}
}

func kept(r *Runtime, o Object) {
	r.last = r.elems(o) // want
	r.last = slices.Clone(r.elems(o))
	_ = struct{ vs []Value }{r.elems(o)} // want
}

type sorter struct {
	r  *Runtime
	vs []Value
}

// What goes to a field in the callee is used from there.
func sorted(r *Runtime, o Object) {
	sorts(r, r.elems(o)) // want
}

func sorts(r *Runtime, vs []Value) {
	s := sorter{r: r, vs: vs}
	s.sort()
}

func (s *sorter) sort() {
	s.vs[0] = s.r.number(s.vs[1])
}

func noted(r *Runtime, o Object) {
	e := r.elems(o)
	r.run() // elems: nobody else has o
	use(e[1])
	r.run() // elems: a note that nothing needs
}
