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

// A list each function it is given to holds first of all, and one that is held
// only after a collection, or on one way.
func aSliceTheCalleeHolds(r *Runtime) {
	vs := r.all()
	r.reads(vs)
	use(vs...)
}

func aSliceTheCalleeHoldsLate(r *Runtime) {
	vs := r.all() // want
	r.readsLate(vs)
	use(vs...)
}

func aSliceTheCalleeMayHold(r *Runtime) {
	vs := r.all() // want
	r.readsPerhaps(vs)
	use(vs...)
}

func aSliceHeldAndUsedOn(r *Runtime) {
	vs := r.all() // want
	r.reads(vs)
	r.collect()
	use(vs...)
}

//go:noinline
func (r *Runtime) reads(vs []Value) {
	r.hold(&list{vs})
	r.collect()
}

//go:noinline
func (r *Runtime) readsLate(vs []Value) {
	r.collect()
	r.hold(&list{vs})
}

//go:noinline
func (r *Runtime) readsPerhaps(vs []Value) {
	if len(vs) > 1 {
		r.hold(&list{vs})
	}
	r.collect()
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

// A slice of a size known only as it runs lies in Go's heap though the compiler
// says that it does not escape, and so does what a map has past its first
// entries.
func aSizedSlice(r *Runtime, n int) {
	vs := make([]Value, n) // want
	for i := range vs {
		vs[i] = r.make()
	}
	r.collect()
	use(vs[0])
}

func aSmallSlice(r *Runtime) {
	vs := make([]Value, 2) // want strict
	vs[0], vs[1] = r.make(), r.make()
	r.collect()
	use(vs[0], vs[1])
}

func aLocalMap(r *Runtime, n int) {
	m := map[int]Value{} // want
	for i := range n {
		m[i] = r.make()
	}
	r.collect()
	use(m[0])
}

func aSliceOfSlices(r *Runtime) {
	vs := make([][]Value, 2) // want
	vs[0] = r.all()
	r.collect()
	use(vs[0]...)
}

func anArrayOfSlices(r *Runtime) {
	var vs [2][]Value // want
	vs[0] = r.all()
	r.collect()
	use(vs[0]...)
}

func anAppended(r *Runtime) {
	vs := []Value{} // want
	vs = append(vs, r.make())
	r.collect()
	use(vs...)
}

func aNilAppended(r *Runtime, n int) {
	var vs []Value // want
	for range n {
		vs = append(vs, r.make())
	}
	r.collect()
	use(vs...)
}

func aStructWithASlice(r *Runtime) {
	var l list // want
	l.vals = append(l.vals, r.make())
	r.collect()
	use(l.vals...)
}

func anInterface(r *Runtime) {
	var x any = r.make() // want
	sink = &x
	r.collect()
	use(x.(Value))
}

func aListOfInterfaces(r *Runtime) {
	xs := []any{1, r.make()} // want
	sink = xs
	r.collect()
	use(xs[1].(Value))
}

func interfacesOfNothing(r *Runtime) {
	xs := []any{1, "text"}
	sink = xs
	r.collect()
	sink = xs[0]
}

func aChannel(r *Runtime) {
	c := make(chan Value, 1) // want
	c <- r.make()
	r.collect()
	use(<-c)
}

func (v Value) print() {}

func aMethodValue(r *Runtime) {
	v := r.make()
	f := v.print // want
	sink = f
	r.collect()
	f()
}

func ofAType[T any](r *Runtime, get func() T) T {
	xs := []T{get()} // want
	sink = xs
	r.collect()
	return xs[0]
}

func ofANumber[T any](r *Runtime, get func() T) T {
	xs := []T{get()}
	sink = xs
	r.collect()
	return xs[0]
}

var _ = []any{ofAType[Value], ofANumber[int]}

// Both elements are assigned anew before each use.
func anArrayRefilled(r *Runtime) {
	var vs [2]Value
	sink = &vs
	for range 3 {
		r.collect()
		vs[0], vs[1] = r.make(), 1
		use(vs[:]...)
	}
}

func anArrayHalfRefilled(r *Runtime) {
	var vs [2]Value // want
	sink = &vs
	vs[1] = r.make()
	for range 3 {
		r.collect()
		vs[0] = r.make()
		use(vs[:]...)
	}
}

func anArrayRefilledInALiteral(r *Runtime) {
	var vs [2]Value
	sink = &vs
	r.each(func(v Value) {
		vs[0], vs[1] = v, 1
		use(vs[:]...)
	})
}

func anArrayRefilledTooSoon(r *Runtime) {
	var vs [2]Value // want
	sink = &vs
	r.each(func(v Value) {
		vs[0], vs[1] = v, 1
		r.collect()
		use(vs[:]...)
	})
}

func aSliceReplaced(r *Runtime) {
	vs := r.all()
	use(vs...)
	r.collect()
	vs = r.all()
	use(vs...)
}

func aSliceReplacedByMore(r *Runtime) {
	vs := r.all() // want
	r.collect()
	vs = append(vs, 1)
	use(vs...)
}

func aSliceReplacedInABranch(r *Runtime, x bool) {
	vs := r.all() // want
	r.collect()
	if x {
		vs = r.all()
	}
	use(vs...)
}

// What the package in testdata/outside calls.

func (r *Runtime) Collect()    { r.collect() }
func (r *Runtime) Make() Value { return r.make() }
func (r *Runtime) All() []Value {
	return r.all()
}

func (r *Runtime) EnterNoGC() {}
func (r *Runtime) LeaveNoGC() {}

func Use(vs ...Value) {}

// Bare gives a reference that nothing keeps.
var Bare func(x any) Value

type builder struct {
	r    *Runtime
	made []Value
}

func (b *builder) fill(i int) {
	if i > 0 {
		b.fill(i - 1)
	}
	b.made[i] = b.r.make()
	b.r.collect()
}

func filledByAnother(r *Runtime, n int) {
	b := &builder{r: r, made: make([]Value, n)} // want
	b.fill(n - 1)
	use(b.made...)
}

func filledByAnotherAndHeld(r *Runtime, n int) {
	b := &builder{r: r, made: make([]Value, n)}
	r.hold(&list{b.made})
	b.fill(n - 1)
	use(b.made...)
}

//go:noinline
func (r *Runtime) builder() *builder { return &builder{r: r, made: r.all()} }

//go:noinline
func (r *Runtime) allAfter() []Value { r.collect(); return r.all() }

func givenAnewByTheCall(r *Runtime, b bool) {
	l := r.all()
	if b {
		l = r.allAfter()
	}
	use(l...)
}

func givenMoreByTheCall(r *Runtime, b bool) {
	l := r.all() // want
	if b {
		l = append(l, r.allAfter()...)
	}
	use(l...)
}

type pair struct{ one, other *list }

//go:noinline
func (r *Runtime) pair() *pair { return &pair{one: listOf(r), other: listOf(r)} }

func aPartHeld(r *Runtime) {
	p := r.pair() // want
	r.hold(p.one)
	r.collect()
	use(p.other.vals...)
}

func aFieldOfNoReferenceHeld(r *Runtime) {
	b := r.builder() // want
	r.hold(listOf(b.r))
	r.collect()
	use(b.made...)
}

//go:noinline
func (r *Runtime) holdOne(v Value) { r.hold(&list{[]Value{v}}) }

func oneOfAListHeld(r *Runtime) {
	vs := r.all() // want
	r.holdOne(vs[0])
	r.collect()
	use(vs...)
}

func oneOfAListHeldByItsVariable(r *Runtime) {
	vs := r.all() // want
	v := vs[1]
	r.holdOne(v)
	r.collect()
	use(vs...)
}

func theLastOfAListHeld(r *Runtime) {
	vs := r.all() // want
	var last Value
	for _, v := range vs {
		last = v
	}
	r.holdOne(last)
	r.collect()
	use(vs...)
}

func someOfAListHeld(r *Runtime) {
	vs := r.all() // want
	r.hold(&list{vs[:1]})
	r.collect()
	use(vs...)
}

func eachOfAListHeld(r *Runtime) {
	vs := r.all()
	for _, v := range vs {
		r.holdOne(v)
	}
	r.collect()
	use(vs...)
}

func eachOfAListHeldByItsNumber(r *Runtime) {
	vs := r.all()
	for i := range vs {
		r.holdOne(vs[i])
	}
	r.collect()
	use(vs...)
}

//go:noinline
func listOf(r *Runtime) *list { return &list{r.all()} }

// Thrown is the engine's own error, which names a value.
type Thrown struct{ V Value }

func (t *Thrown) Error() string { return "thrown" }

// Fails gives one.
func (r *Runtime) Fails() error { return &Thrown{} }
