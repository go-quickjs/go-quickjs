// Package sample has one function for each way Go code holds a reference
// over a collection, and for each way that is in order. A line's want says
// what the check reports there: "want" with the collector reading the
// goroutine's stack and without, "want strict" only without.
package sample

import "errors"

type Value uint64

type Object uint32

type Runtime struct {
	stack []Value
	kept  []any
}

type list struct{ vals []Value }

var sink any

//go:noinline
func (r *Runtime) collect() {}

//go:noinline
func (r *Runtime) hold(refs *list) { r.kept = append(r.kept, refs) }

//go:noinline
func (r *Runtime) make() Value { return Value(len(r.stack)) }

//go:noinline
func (r *Runtime) all() []Value { return append([]Value(nil), r.stack...) }

//go:noinline
func use(vs ...Value) {}

func aWord(r *Runtime) {
	v := r.make() // want strict
	r.collect()
	use(v)
}

func aWordNotUsedAfter(r *Runtime) {
	v := r.make()
	use(v)
	r.collect()
}

func aSlice(r *Runtime) {
	vs := r.all() // want
	r.collect()
	use(vs...)
}

func aSliceInALoop(r *Runtime) {
	vs := r.all() // want
	for range 3 {
		use(vs...)
		r.collect()
	}
}

func aSliceOfOneTurn(r *Runtime) {
	for range 3 {
		vs := r.all()
		use(vs...)
		r.collect()
	}
}

func aSliceLeft(r *Runtime, x bool) {
	vs := r.all()
	if x {
		r.collect()
		return
	}
	use(vs...)
}

func aStruct(r *Runtime) {
	l := &list{} // want
	sink = l
	l.vals = append(l.vals, r.make())
	r.collect()
	use(l.vals...)
}

func aStructHeld(r *Runtime) {
	l := &list{}
	r.hold(l)
	l.vals = append(l.vals, r.make())
	r.collect()
	use(l.vals...)
}

func aMap(r *Runtime) {
	m := map[Object]int{} // want
	m[Object(r.make())] = 1
	r.collect()
	sink = m
}

func aCapture(r *Runtime) func() Value {
	v := r.make()
	f := func() Value { r.collect(); v++; return v } // want
	f()
	return f
}

// A list the callee's calls of the literal fill, with a collection between.
func aSliceALiteralFills(r *Runtime) {
	var vs []Value // want
	r.each(func(v Value) {
		vs = append(vs, v)
	})
	use(vs...)
}

//go:noinline
func (r *Runtime) each(f func(Value)) {
	for range 3 {
		r.collect()
		f(r.make())
	}
}

func aReason(r *Runtime) {
	vs := r.all() // gcroot: the sample says so
	r.collect()
	use(vs...)
}

// The callee uses its parameter after a collection: whoever calls it keeps
// what it is given.
func usesAfter(r *Runtime, vs []Value) {
	r.collect()
	use(vs...)
}

func passesOn(r *Runtime, vs []Value) { usesAfter(r, vs) }

func anOperand(r *Runtime) {
	vs := r.all() // want
	passesOn(r, vs)
}

func aTemporary(r *Runtime) {
	big := []Value{r.make()} // want
	sink = big
	usesAfter(r, big)
	passesOn(r, append([]Value(nil), 1))
}

func aLiteral(r *Runtime) {
	keeps(r, []Value{r.make()}) // want
}

//go:noinline
func keeps(r *Runtime, vs []Value) {
	sink = vs
	r.collect()
	use(vs...)
}

type thrown struct{ v Value }

func (*thrown) Error() string { return "" }

//go:noinline
func (r *Runtime) call() error {
	r.collect()
	if len(r.stack) == 0 {
		return errors.New("sample")
	}
	return &thrown{r.stack[0]}
}

func anError(r *Runtime) error {
	err := r.call() // want
	if err != nil {
		r.collect()
		return err
	}
	return nil
}

func anErrorOnly(r *Runtime) error {
	err := r.call()
	if err != nil {
		return err
	}
	r.collect()
	return err
}

func byAFunction(r *Runtime) {
	vs := r.all() // want
	f := func() { r.collect() }
	f()
	use(vs...)
}

// All of it is reached by a call that is not cut.
func Run(r *Runtime) {
	aWord(r)
	aWordNotUsedAfter(r)
	aSlice(r)
	aSliceInALoop(r)
	aSliceOfOneTurn(r)
	aSliceLeft(r, true)
	aStruct(r)
	aStructHeld(r)
	aMap(r)
	aCapture(r)
	aReason(r)
	anOperand(r)
	aTemporary(r)
	aLiteral(r)
	_ = anError(r)
	_ = anErrorOnly(r)
	byAFunction(r)
}
