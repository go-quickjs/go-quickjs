// Package ways has one function for each way a call can come to what it calls, with a
// reference in a variable over the call: "want" where what is called collects, and the
// same beside it where nothing that could be called does. A call of which nothing says
// what it calls is "want lost", and is taken for one that collects.
package ways

import (
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"sync"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

type Value uint64

type Runtime struct{ stack []Value }

//go:noinline
func (r *Runtime) collect() {}

func (r *Runtime) quiet() {}

func (r *Runtime) make() Value { return Value(len(r.stack)) }

func use(vs ...Value) {}

// A type of its own for each way that a function becomes one of it, so that nothing but
// that way can tell what a call of it calls.
type (
	Assigned  func(r *Runtime)
	Declared  func(r *Runtime)
	Given     func(r *Runtime)
	Spread    func(r *Runtime)
	InField   func(r *Runtime)
	Unkeyed   func(r *Runtime)
	Returned  func(r *Runtime)
	Converted func(r *Runtime)
	First     func(r *Runtime)
	Second    func(r *Runtime)
	InSlice   func(r *Runtime)
	InMap     func(r *Runtime)
	Appended  func(r *Runtime)
	Sent      func(r *Runtime)
	Ranged    func(r *Runtime)
	Pointed   func(r *Runtime)
	OfTwo     func(r *Runtime)
	InAny     func(r *Runtime)
	Alone     func(r *Runtime)
	Quiet     func(r *Runtime)
	Method    func(r *Runtime)
	Literal   func(r *Runtime)
	Unmade    func(r *Runtime)
)

func collects(r *Runtime) { r.collect() }
func isQuiet(r *Runtime)  { r.quiet() }

func byAnAssignment(r *Runtime) {
	var f Assigned
	v := r.make() // want
	f = collects
	f(r)
	use(v)
}

var declared Declared = collects

func byADeclaration(r *Runtime) {
	v := r.make() // want
	declared(r)
	use(v)
}

func byAnArgument(r *Runtime) { givenTo(r, collects) }

func givenTo(r *Runtime, f Given) {
	v := r.make() // want
	f(r)
	use(v)
}

func byASpreadArgument(r *Runtime) { spreadTo(r, isQuiet, collects) }

func spreadTo(r *Runtime, fs ...Spread) {
	v := r.make() // want
	fs[1](r)
	use(v)
}

type holder struct {
	f InField
	u Unkeyed
	p func(r *Runtime)
}

func byAField(r *Runtime, h *holder) {
	h.f = collects
	v := r.make() // want
	h.f(r)
	use(v)
}

func byALiteralsField(r *Runtime) {
	h := holder{nil, collects, nil}
	v := r.make() // want
	h.u(r)
	use(v)
}

func gives() Returned { return collects }

func byAResult(r *Runtime) {
	v := r.make() // want
	gives()(r)
	use(v)
}

func byAConversion(r *Runtime) {
	v := r.make() // want
	Converted(collects)(r)
	use(v)
}

func byOneOfAnother(r *Runtime) {
	f := First(collects)
	g := Second(f)
	v := r.make() // want
	g(r)
	use(v)
}

func byASlice(r *Runtime) {
	l := []InSlice{collects}
	v := r.make() // want
	l[0](r)
	use(v)
}

func byAMap(r *Runtime) {
	m := map[string]InMap{"a": collects}
	v := r.make() // want
	m["a"](r)
	use(v)
}

func byAnAppend(r *Runtime) {
	var l []Appended
	l = append(l, collects)
	v := r.make() // want
	l[0](r)
	use(v)
}

func byAChannel(r *Runtime) {
	c := make(chan Sent, 1)
	c <- collects
	v := r.make() // want
	(<-c)(r)
	use(v)
}

func byARange(r *Runtime) {
	for _, f := range [...]Ranged{collects} {
		v := r.make() // want
		f(r)
		use(v)
	}
}

func byAPointer(r *Runtime) {
	var f Pointed
	set := func(p *Pointed) { *p = collects }
	set(&f)
	v := r.make() // want
	f(r)
	use(v)
}

func two() (OfTwo, error) { return collects, nil }

func byOneOfTwoResults(r *Runtime) {
	f, _ := two()
	v := r.make() // want
	f(r)
	use(v)
}

func byAnAssertion(r *Runtime) {
	var x any = InAny(collects)
	v := r.make() // want
	x.(InAny)(r)
	use(v)
}

func byAPlainAssertion(r *Runtime, x any) {
	v := r.make() // want
	x.(func(*Runtime))(r)
	use(v)
}

func bySwitchingOnTheType(r *Runtime, x any) {
	v := r.make() // want
	switch f := x.(type) {
	case func(*Runtime):
		f(r)
	}
	use(v)
}

func byAMethodsValue(r *Runtime) {
	f := r.collect
	v := r.make() // want
	f()
	use(v)
}

func byANamedMethodsValue(r *Runtime) {
	var f Method = asMethod(0).run
	v := r.make() // want
	f(r)
	use(v)
}

type asMethod int

func (asMethod) run(r *Runtime) { r.collect() }

func byAMethodsExpression(r *Runtime) {
	v := r.make() // want
	(*Runtime).collect(r)
	use(v)
}

func byAMethodsExpressionInAVariable(r *Runtime) {
	f := (*Runtime).collect
	v := r.make() // want
	f(r)
	use(v)
}

func byALiteral(r *Runtime) {
	v := r.make() // want
	func() { r.collect() }()
	use(v)
}

func byANamedLiteral(r *Runtime) {
	var f Literal = func(r *Runtime) { r.collect() }
	v := r.make() // want
	f(r)
	use(v)
}

func ofAnyFunction[F func(*Runtime)](r *Runtime, f F) {
	v := r.make() // want
	f(r)
	use(v)
}

func ofAnyLikeIt[F ~func(*Runtime)](r *Runtime, f F) {
	v := r.make() // want
	f(r)
	use(v)
}

func instances(r *Runtime) {
	ofAnyFunction(r, collects)
	ofAnyLikeIt(r, Alone(collects))
}

func ofTwoTypes[K, V any](r *Runtime, k K, v V) { r.collect() }

func byAnInstance(r *Runtime) {
	v := r.make() // want
	ofTwoTypes[int, string](r, 1, "")
	use(v)
}

type box[T any] struct{ f func(r *Runtime, x T) }

func byAGenericField(r *Runtime) {
	b := box[int]{f: func(r *Runtime, _ int) { r.collect() }}
	v := r.make() // want
	b.f(r, 1)
	use(v)
}

type runner interface{ run(r *Runtime) }

func byAnInterface(r *Runtime, x runner) {
	v := r.make() // want
	x.run(r)
	use(v)
}

type inside struct{ asMethod }

func byAnEmbeddedOne(r *Runtime) {
	v := r.make() // want
	inside{}.run(r)
	use(v)
}

func byGo(r *Runtime) {
	v := r.make() // want
	go collects(r)
	use(v)
}

func byADefer(r *Runtime) {
	v := r.make() // want
	defer use(v)
	defer collects(r)
}

func byADeferredResult(r *Runtime) Value {
	defer collects(r)
	return r.make() // want
}

func each(r *Runtime) func(yield func(int) bool) {
	return func(yield func(int) bool) {
		r.collect()
		yield(1)
	}
}

func byAnIterator(r *Runtime) {
	v := r.make() // want
	for range each(r) {
	}
	use(v)
}

func quietEach(yield func(int) bool) { yield(1) }

func inAnIteratorsLoop(r *Runtime) {
	loops(func(yield func(int) bool) {
		v := r.make() // want
		yield(1)
		use(v)
	}, r)
}

func loops(f func(yield func(int) bool), r *Runtime) {
	for range f {
		r.collect()
	}
}

func byAnotherPackage(r *Runtime, l []int) {
	v := r.make() // want
	slices.SortFunc(l, func(a, b int) int { r.collect(); return a - b })
	use(v)
}

type named struct{ r *Runtime }

func (n named) String() string { n.r.collect(); return "" }

func byAText(r *Runtime) {
	v := r.make() // want
	_ = fmt.Sprint(named{r})
	use(v)
}

type wrapped struct{ r *Runtime }

func (w wrapped) Error() string        { return "" }
func (w wrapped) Is(target error) bool { w.r.collect(); return false }

func byAnErrorsMethod(r *Runtime, err error) {
	v := r.make() // want
	_ = errors.Is(err, errors.ErrUnsupported)
	use(v)
}

// An error may be the host's wherever it is: what stopped a script is its context's.
func byAnErrorsText(r *Runtime, err error) {
	v := r.make() // want
	_ = err.Error()
	use(v)
	w := r.make() // want
	_ = fmt.Sprint(err)
	use(w)
}

func byWhatAnErrorIs(r *Runtime, err error) {
	var t *wrapped
	v := r.make() // want
	_ = errors.As(err, &t)
	use(v)
	w := r.make() // its type alone, and one of the package's own
	_, _ = err.(*wrapped)
	_ = err == errOwn
	_ = errOwn.Error()
	use(w)
}

var errOwn = errors.New("ways: the package's own")

func bodyless(r *Runtime)

func byWhatHasNoBody(r *Runtime) {
	v := r.make() // want lost
	bodyless(r)
	use(v)
}

type nobodys interface{ nothing(r *Runtime) }

func byWhatNobodyHas(r *Runtime, x nobodys) {
	v := r.make() // want lost
	x.nothing(r)
	use(v)
}

func byWhatNobodyMade(r *Runtime, f Unmade) {
	v := r.make() // want lost
	f(r)
	use(v)
}

func byAnAddress(r *Runtime, p unsafe.Pointer) {
	v := r.make() // want
	(*(*func(*Runtime))(p))(r)
	use(v)
}

// What another package gives may call what it was given.

func byWhatOnceGives(r *Runtime) {
	f := sync.OnceFunc(func() { r.collect() })
	v := r.make() // want
	f()
	use(v)
}

func byThePullsEnd(r *Runtime) {
	_, stop := iter.Pull(func(yield func(int) bool) {
		r.collect()
	})
	v := r.make() // want
	stop()
	use(v)
}

// Two that hand to one another what they were given, which one after them in the file gives.

func ringOne(r *Runtime, n int, f func(r *Runtime, n int)) {
	v := r.make() // want
	f(r, n)
	use(v)
	if n > 0 {
		ringTwo(r, n-1, f)
	}
}

func ringTwo(r *Runtime, n int, f func(r *Runtime, n int)) {
	v := r.make() // want
	f(r, n)
	use(v)
	if n > 0 {
		ringOne(r, n-1, f)
	}
}

func byARing(r *Runtime) { ringOne(r, 2, func(r *Runtime, n int) { r.collect() }) }

// Two that give one another's result.

func resultOne(n int) func(r *Runtime, a, b int) {
	if n > 0 {
		return resultTwo(n - 1)
	}
	return nil
}

func resultTwo(n int) func(r *Runtime, a, b int) {
	if n > 0 {
		return resultOne(n - 1)
	}
	return func(r *Runtime, a, b int) { r.collect() }
}

func byARingsResult(r *Runtime) {
	v := r.make() // want
	resultTwo(1)(r, 1, 2)
	use(v)
	w := r.make() // want
	resultOne(1)(r, 1, 2)
	use(w)
}

// Interfaces that types have from one another's.

type (
	ringed    interface{ inTheRing(r *Runtime) }
	ringedToo interface {
		inTheRing(r *Runtime)
		more()
	}
	hasRinged    struct{ ringed }
	hasRingedToo struct{ ringedToo }
	atTheEnd     struct{}
)

func (hasRinged) more() {}

func (atTheEnd) inTheRing(r *Runtime) { r.collect() }

func (atTheEnd) more() {}

func byRingedInterfaces(r *Runtime, x ringedToo, y ringed) {
	v := r.make() // want
	x.inTheRing(r)
	use(v)
	w := r.make() // want
	y.inTheRing(r)
	use(w)
}

// What the host may have put into a type of ours.

type (
	reads     interface{ Read(b []byte) (int, error) }
	hostReads struct{ io.Reader }
	ownReads  struct{}
)

func (ownReads) Read(b []byte) (int, error) { return 0, nil }

func (ownReads) Anything() {}

func byAnInterfaceInAType(r *Runtime, x reads) {
	v := r.make() // want
	x.Read(nil)
	use(v)
}

func byAnInterfaceWithNoName(r *Runtime, x any) {
	v := r.make() // want
	x.(interface{ Anything() }).Anything()
	use(v)
}

// A function that another package has kept.

var pool = sync.Pool{New: func() any { new(Runtime).collect(); return nil }}

func byAKeptFunction(r *Runtime) {
	v := r.make() // want
	pool.Get()
	use(v)
}

func byWhatAPanicIsGiven(r *Runtime) {
	v := r.make() // want
	func() {
		defer func() { recover() }()
		panic(fmt.Sprint(named{r}))
	}()
	use(v)
}

// The rules have a reason why a function of this type collects nothing, and one does.

func asksAPayload(r *Runtime, p heap.Payload, f func(heap.Payload)) {
	v := r.make() // want
	f(p)
	use(v)
}

func collectsForAPayload(heap.Payload) { new(Runtime).collect() }

var ofAPayload = map[int]func(heap.Payload){1: collectsForAPayload}

type hooks struct {
	never, tested func(r *Runtime)
}

func byAFieldThatNothingSets(r *Runtime, h *hooks) {
	v := r.make() // want lost
	h.never(r)
	use(v)
}

func byAFieldThatATestSets(r *Runtime, h *hooks) {
	v := r.make()
	h.tested(r)
	use(v)
}

// And what is in order: a call that is seen to come to nothing that collects.

func aQuietOne(r *Runtime) {
	var f Quiet = isQuiet
	v := r.make()
	f(r)
	use(v)
}

func aConversion(r *Runtime) {
	v := r.make()
	_ = Alone(collects)
	_ = uint64(v)
	use(v)
}

func aBuiltin(r *Runtime) {
	v := r.make()
	_ = min(len(r.stack), 1)
	clear(r.stack)
	use(v)
}

func aQuietMethodsValue(r *Runtime) {
	f := asQuiet(0).run
	v := r.make()
	f()
	use(v)
}

type asQuiet int

func (asQuiet) run() {}

func aQuietIterator(r *Runtime) {
	v := r.make()
	for range quietEach {
	}
	use(v)
}

func aQuietPull(r *Runtime) {
	next, stop := iter.Pull(quietEach)
	v := r.make()
	next()
	stop()
	use(v)
}

func aQuietDefer(r *Runtime) Value {
	defer isQuiet(r)
	return r.make()
}
