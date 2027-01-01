// Package args has each way a built-in can write into the arguments it is given,
// and a function into a list that grows, on the lines that end in "want", and
// beside them what is in order.
package args

import "slices"

type (
	Runtime struct{ kept []Value }
	Value   uint64

	NativeFunc func(r *Runtime, this Value, args []Value) (Value, error)
	list       struct{ r *Runtime }
)

func (l list) values() []Value { return l.r.kept }

func element(r *Runtime, this Value, args []Value) (Value, error) {
	args[0] = this // want
	return 0, nil
}

func counted(r *Runtime, this Value, args []Value) (Value, error) {
	args[0]++ // want
	return 0, nil
}

func part(r *Runtime, this Value, args []Value) (Value, error) {
	var rest = args[1:]
	more := rest[1:]
	more[0] = this // want
	return 0, nil
}

func copied(r *Runtime, this Value, args []Value) (Value, error) {
	copy(args[1:], args) // want
	return 0, nil
}

func cleared(r *Runtime, this Value, args []Value) (Value, error) {
	clear(args) // want
	return 0, nil
}

func appended(r *Runtime, this Value, args []Value) (Value, error) {
	return call(append(args, this)), nil // want
}

func address(r *Runtime, this Value, args []Value) (Value, error) {
	set(&args[0]) // want
	return 0, nil
}

func sorted(r *Runtime, this Value, args []Value) (Value, error) {
	slices.Sort(args) // want
	return 0, nil
}

func given(r *Runtime, this Value, args []Value) (Value, error) {
	swap2(3, args) // want
	return 0, nil
}

func inside(r *Runtime, this Value, args []Value) (Value, error) {
	f := func() { args[0] = this } // want
	f()
	return 0, nil
}

var literal = NativeFunc(func(r *Runtime, this Value, args []Value) (Value, error) {
	args[0] = this // want
	return 0, nil
})

func leaf(r *Runtime, this Value, args []Value, mayStore bool) (Value, bool) {
	args[0] = this // want
	return 0, false
}

func early(r *Runtime, this Value, args []Value) (Value, error) {
	args[0] = this // want
	args = slices.Clone(args)
	return 0, nil
}

func fine(r *Runtime, this Value, args []Value) (Value, error) {
	own := append([]Value(nil), args...)
	own[0] = this
	longer := append(args[:1:1], this)
	copy(own, args)
	args = append([]Value{this}, args...)
	args[0], args = 1, args[1:]
	swap(longer)
	return call(args), nil
}

// method is no built-in, and it is its callers that are asked.
func method(args []Value) { args[0] = 0 }

func gathered(l list) {
	l.values()[0] = 1 // want
}

func gatheredSorted(l list) {
	slices.Sort(l.values()) // want
}

func through(l list) {
	vs, n := both(l)
	swap(vs[n:]) // want
}

func both(l list) ([]Value, int) { return one(l), 1 }

func one(l list) []Value {
	vs := l.values()
	return vs
}

func gatheredFine(l list) {
	vs := slices.Clone(l.values())
	swap(vs)
	call(l.values())
}

func swap2(n int, vs []Value) { swap(vs[:n]) }
func swap(vs []Value)         { vs[0], vs[1] = vs[1], vs[0] }
func call(vs []Value) Value   { return vs[0] }
func set(v *Value)            { *v = 1 }

var _ = []any{element, counted, part, copied, cleared, appended, address, sorted, given, inside, literal, leaf, early, fine, method, gathered, gatheredSorted, through, gatheredFine}
