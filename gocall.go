package quickjs

import (
	"math"
	"reflect"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

//go:generate go run ./internal/gocallgen/cmd

// A Go function that a script calls is called by reflection (wrapGoFunc), or, where its
// signature is one of those the guide lists, as Go calls a function: the arguments are
// put into a goArgs by the kind of each, callListed has one line for each signature, and
// the result is taken out of a goResults by its kind. Both ways are the same to the script
// and to the function (TestGoCallsBothWays).

// A place is what a signature has in one place: a parameter or the results.
type place uint8

const (
	placeNone place = iota
	placeString
	placeFloat
	placeInt
	placeBool
	placeValue
	// Results alone, of which goCallListed has a bit each.
	placeError
	placeValueError
	// Parameters alone: the rest of them, each a Value.
	placeRest
	places

	// What comes before the parameters that a script gives.
	placeScope   = 1
	placeRuntime = 2

	// anyResult has the bits of all results.
	anyResult = 1<<placeRest - 1
)

// goCall is how a Go function is called without reflection.
type goCall struct {
	_      [0]func() // no equality function: nobody compares two
	fn     any       // of a type callListed has
	of     reflect.Value
	first  place
	params [2]place
	n      int // how many of params there are, but for placeRest
	result place
}

// goArgs is what a call gives the function: a parameter is in the array of its kind at
// its own place.
type goArgs struct {
	scope   *Scope
	host    *Runtime
	rest    []Value
	strings [2]string
	floats  [2]float64
	ints    [2]int
	values  [2]Value
	bool    bool
}

// goResults is what the function returned, in the variables its results are kept in.
type goResults struct {
	string string
	float  float64
	int    int
	value  Value
	err    error
	bool   bool
}

var (
	errorType   = reflect.TypeFor[error]()
	runtimeType = reflect.TypeFor[*Runtime]()
	scopeType   = reflect.TypeFor[*Scope]()
)

// placeOf is what t is in a signature, and placeNone of a type that no listed one has.
func placeOf(t reflect.Type) place {
	switch t {
	case stringType:
		return placeString
	case reflect.TypeFor[float64]():
		return placeFloat
	case reflect.TypeFor[int]():
		return placeInt
	case reflect.TypeFor[bool]():
		return placeBool
	case valueType:
		return placeValue
	case errorType:
		return placeError
	}
	return placeNone
}

// goCallOf is how the Go function fv is called without reflection, nil where its
// signature is not listed. It is asked once, as the function is made a script's. A nil
// function is reflection's, whose panic at the call says what was called. Nor does fv come
// from an unexported field, whose function fv.Interface would not give: encodeAt skips those.
func goCallOf(fv reflect.Value) *goCall {
	if fv.IsNil() {
		return nil
	}
	t := fv.Type()
	c := &goCall{of: fv}
	in := t.NumIn()
	if in > 0 {
		switch t.In(0) {
		case scopeType:
			c.first = placeScope
		case runtimeType:
			c.first = placeRuntime
		}
	}
	from := 0
	if c.first != placeNone {
		from = 1
	}
	if in-from > len(c.params) {
		return nil
	}
	for i := from; i < in; i++ {
		p := placeOf(t.In(i))
		if t.IsVariadic() && i == in-1 {
			if t.In(i).Elem() == valueType {
				p = placeRest
			}
		} else {
			c.n++
		}
		if p == placeNone {
			return nil
		}
		c.params[i-from] = p
	}
	switch out := t.NumOut(); {
	case out == 0:
	case out == 1:
		if c.result = placeOf(t.Out(0)); c.result == placeNone {
			return nil
		}
	case out == 2 && t.Out(0) == valueType && t.Out(1) == errorType:
		c.result = placeValueError
	default:
		return nil
	}
	if goCallListed[c.first][c.params[0]][c.params[1]]>>c.result&1 == 0 {
		return nil
	}
	if t.Name() != "" {
		// A type of the host's own, whose values callListed's are converted to.
		ins, outs := make([]reflect.Type, in), make([]reflect.Type, t.NumOut())
		for i := range ins {
			ins[i] = t.In(i)
		}
		for i := range outs {
			outs[i] = t.Out(i)
		}
		fv = fv.Convert(reflect.FuncOf(ins, outs, t.IsVariadic()))
	}
	c.fn = fv.Interface()
	return c
}

// call is wrapGoFunc's function of a listed signature.
func (c *goCall) call(rt *vm.Runtime, args []vm.Value, open bool) (vm.Value, error) {
	var a goArgs
	var of *heap.RootCell
	switch c.first {
	case placeScope:
		a.scope = hostOf(rt).NewScope()
		defer a.scope.closeInCall() // once the result has been converted
		of = a.scope.s.Cell()
	case placeRuntime:
		a.host = hostOf(rt)
	}
	for i := range c.n {
		val := vm.Undefined
		if i < len(args) {
			val = args[i]
		}
		if err := a.take(rt, of, c.params[i&1], i&1, val); err != nil {
			return vm.Undefined, badArgument(rt, i, err)
		}
	}
	if c.params[0] == placeRest {
		a.rest = make([]Value, len(args)) // never nil, as reflect has it
		for i, val := range args {
			a.rest[i] = wrapOf(rt, of, val)
		}
	}
	depth := rt.FrameDepth()
	rt.HostCode(open)
	r := callListed(c.fn, &a)
	if err := goFuncReturned(rt, c.of, depth, open); err != nil {
		return vm.Undefined, err
	}
	if r.err != nil {
		return vm.Undefined, throwGoError(rt, r.err)
	}
	switch c.result {
	case placeString:
		return vm.Str(rt.NewString(r.string)), nil
	case placeFloat:
		return vm.Float(r.float), nil
	case placeInt:
		return vm.Float(float64(r.int)), nil
	case placeBool:
		return vm.Bool(r.bool), nil
	case placeValue, placeValueError:
		return encodeOwn(rt, r.value)
	}
	return vm.Undefined, nil
}

// take puts val into a as the parameter i, which is a p.
func (a *goArgs) take(rt *vm.Runtime, of *heap.RootCell, p place, i int, val vm.Value) error {
	switch p {
	case placeValue:
		a.values[i] = wrapOf(rt, of, val)
	case placeBool:
		a.bool = rt.Truthy(val)
	case placeString:
		s, err := rt.ToString(val)
		if err != nil {
			return err
		}
		a.strings[i] = rt.StrCopyGo(s)
	default:
		n, err := toNumber(rt, val)
		if err != nil {
			return err
		}
		if p == placeFloat {
			a.floats[i] = n
			return nil
		}
		whole := int64(n)
		if math.IsNaN(n) || math.IsInf(n, 0) || int64(int(whole)) != whole {
			return notAnInt(n)
		}
		a.ints[i] = int(whole)
	}
	return nil
}

// notAnInt is the error of a number that is no int, decodeInto's.
func notAnInt(n float64) error {
	var i int
	return decodeInto(nil, nil, vm.Float(n), reflect.ValueOf(&i).Elem())
}
