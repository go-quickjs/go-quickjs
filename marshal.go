package quickjs

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// Conversion between Go and JavaScript values.
//
// The rules follow encoding/json where the two overlap, because that is what a
// Go programmer already knows: a struct becomes an object keyed by field name,
// a map becomes an object, a slice becomes an array, and a nil pointer becomes
// null. The differences are the ones JavaScript forces: undefined exists and is
// distinct from null, and a Go function becomes a callable value rather than
// being rejected.

// Encode converts a Go value to a JavaScript value.
func (r *Runtime) Encode(v any) (_ Value, err error) {
	var g vm.EntryGuard
	ok := r.enterHost(true, &g)
	if !ok {
		return Value{}, r.closedOrInitErr()
	}
	defer g.ExitTo(&err)
	out, err := r.encode(v)
	if err != nil {
		g.Complete()
		return Value{}, err
	}
	g.Complete()
	return wrapValue(r.rt, out), nil
}

func (r *Runtime) encode(v any) (vm.Value, error) { return encodeValue(r.rt, v) }

// A collection can come in the middle of a conversion, where the host's code runs, which
// may run a script: a map key's String, an error's Error. So what a conversion to script
// has made is never in Go's memory, which no collection reads: an element goes into its
// array, a property into its object, before the next is made. The array or the object
// is in a variable of the conversion's, which the collection finds on the stack: the
// host's call into the runtime is an entry within another, or under a frame.
//
// The other way, decoding, holds nothing in Go's memory but a list of keys, which
// it says it holds (vm.Runtime's HoldKeys): an array's elements it reads where
// they are, in the engine's heap.

// encodeValue converts a Go value into the engine's representation.
func encodeValue(rt *vm.Runtime, v any) (vm.Value, error) {
	if enc, ok := encodeScalar(v); ok {
		return enc, nil
	}
	switch x := v.(type) {
	case Value:
		return encodeOwn(rt, x)
	case string:
		return vm.Str(rt.NewString(x)), nil
	}
	return encodeMade(rt, v)
}

// encodeOwn is encodeValue of a Value, which is what it was made of.
func encodeOwn(rt *vm.Runtime, v Value) (vm.Value, error) {
	if err := v.checkIncoming(rt); err != nil {
		return vm.Undefined, err
	}
	return v.v, nil
}

// encodeScalar is encodeValue of a value that lies in no heap, and reports whether v is
// one.
func encodeScalar(v any) (vm.Value, bool) {
	switch x := v.(type) {
	case nil:
		return vm.Null, true
	case bool:
		return vm.Bool(x), true
	case int:
		return vm.Float(float64(x)), true
	case int8:
		return vm.Float(float64(x)), true
	case int16:
		return vm.Float(float64(x)), true
	case int32:
		return vm.Float(float64(x)), true
	case int64:
		return vm.Float(float64(x)), true
	case uint:
		return vm.Float(float64(x)), true
	case uint8:
		return vm.Float(float64(x)), true
	case uint16:
		return vm.Float(float64(x)), true
	case uint32:
		return vm.Float(float64(x)), true
	case uint64:
		return vm.Float(float64(x)), true
	case float32:
		return vm.Float(float64(x)), true
	case float64:
		return vm.Float(x), true
	}
	return vm.Undefined, false
}

// encodeMade is encodeValue of a value made of several.
func encodeMade(rt *vm.Runtime, v any) (vm.Value, error) {
	switch x := v.(type) {
	case []byte:
		// A byte slice becomes an array of numbers, which is right for a
		// small one. NewBytes, NewArrayBuffer and NewTypedArray make typed
		// arrays, with the host saying whether the memory is copied or
		// shared.
		vals := make([]vm.Value, len(x))
		for i, b := range x {
			vals[i] = vm.Float(float64(b))
		}
		a, err := rt.NewArray(vals)
		return vm.Obj(a), err
	case error:
		return rt.NewError("Error", x.Error()), nil
	}

	return encodeReflect(rt, reflect.ValueOf(v))
}

var (
	valueType   = reflect.TypeOf(Value{})
	stringType  = reflect.TypeOf("")
	promiseType = reflect.TypeOf((*Promise)(nil))
)

// maxConvertDepth is how deeply a value Encode or Decode converts may nest,
// as JSON's may (jsonMaxDepth): the conversion recurses once a level, and a
// Go stack that overflows ends the process, which a value that refers to
// itself -- a map holding itself, an object its own property -- made it do.
const maxConvertDepth = 10000

// errConvertDepth reports a value nested past maxConvertDepth.
var errConvertDepth = fmt.Errorf("quickjs: a value nests more than %d levels deep, or refers to itself", maxConvertDepth)

// wholeAtOnce reports whether encodeAt makes rv's value in one step.
func wholeAtOnce(rv reflect.Value) bool {
	k := rv.Kind()
	return k < reflect.Array || k == reflect.String
}

// encodeReflect is encodeValue of what rv has.
func encodeReflect(rt *vm.Runtime, rv reflect.Value) (vm.Value, error) {
	return encodeAt(rt, rv, 0)
}

// encodeResults converts what a Go function returned, an error at its end
// apart: nothing is undefined, and several results are an array of them, which
// is the only sensible mapping.
func encodeResults(rt *vm.Runtime, out []reflect.Value) (vm.Value, error) {
	switch len(out) {
	case 0:
		return vm.Undefined, nil
	case 1:
		return encodeReflect(rt, out[0])
	}
	return encodeList(rt, len(out), func(i int) (vm.Value, error) { return encodeAt(rt, out[i], 0) })
}

// encodeList is an array of n elements, each of which one gives.
func encodeList(rt *vm.Runtime, n int, one func(i int) (vm.Value, error)) (vm.Value, error) {
	a, err := rt.NewArrayWith(n, one)
	if err != nil {
		return vm.Undefined, err
	}
	return vm.Obj(a), nil
}

// encodeAt is encodeReflect of a value depth levels down.
func encodeAt(rt *vm.Runtime, rv reflect.Value, depth int) (vm.Value, error) {
	if depth > maxConvertDepth {
		return vm.Undefined, errConvertDepth
	}
	if !rv.IsValid() {
		return vm.Null, nil
	}
	// A value the host already built is passed through rather than reflected
	// over: a Value is a JavaScript value, not a struct with fields, and a
	// Promise is the promise it stands for.
	switch rv.Type() {
	case valueType:
		return encodeValue(rt, rv.Interface().(Value))
	case promiseType:
		if rv.IsNil() {
			return vm.Null, nil
		}
		return encodeValue(rt, rv.Interface().(*Promise).Value())
	}
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return vm.Null, nil
		}
		return encodeAt(rt, rv.Elem(), depth+1)

	case reflect.Bool:
		return vm.Bool(rv.Bool()), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return vm.Float(float64(rv.Int())), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return vm.Float(float64(rv.Uint())), nil
	case reflect.Float32, reflect.Float64:
		return vm.Float(rv.Float()), nil
	case reflect.String:
		return vm.Str(rt.NewString(rv.String())), nil

	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return vm.Null, nil
		}
		return encodeList(rt, rv.Len(), func(i int) (vm.Value, error) { return encodeAt(rt, rv.Index(i), depth+1) })

	case reflect.Map:
		if rv.IsNil() {
			return vm.Null, nil
		}
		o := rt.NewObject()
		iter := rv.MapRange()
		for iter.Next() {
			// Keys are stringified, since a JavaScript property key is a
			// string or a symbol.
			var key string
			if k := iter.Key(); k.Type() == stringType {
				key = k.String()
			} else {
				frames := rt.FrameDepth()
				key = fmt.Sprint(k.Interface())
				hostReturned(rt, frames)
			}
			val, err := encodeAt(rt, iter.Value(), depth+1)
			if err != nil {
				return vm.Undefined, err
			}
			if err := rt.DefineProp(o, rt.Intern(key), val); err != nil {
				return vm.Undefined, err
			}
		}
		return vm.Obj(o), nil

	case reflect.Struct:
		o := rt.NewObject()
		t := rv.Type()
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			name, omitEmpty, skip := fieldName(f)
			if skip {
				continue
			}
			fv := rv.Field(i)
			if omitEmpty && fv.IsZero() {
				continue
			}
			val, err := encodeAt(rt, fv, depth+1)
			if err != nil {
				return vm.Undefined, err
			}
			if err := rt.DefineProp(o, rt.Intern(name), val); err != nil {
				return vm.Undefined, err
			}
		}
		return vm.Obj(o), nil

	case reflect.Func:
		// An iter.Seq is a function too, but what it stands for is its
		// values: script is given an iterator over them (see seq.go).
		if two, ok := seqKind(rv.Type()); ok {
			return encodeSeq(rt, rv, two)
		}
		return wrapGoFunc(rt, rv, goCallOf(rv))
	}
	return vm.Undefined, fmt.Errorf("quickjs: cannot convert %s to a JavaScript value", rv.Type())
}

// fieldName resolves a struct field's JavaScript name from its tags.
//
// The `js` tag wins, then `json`, so a struct already annotated for
// encoding/json needs no changes.
func fieldName(f reflect.StructField) (name string, omitEmpty, skip bool) {
	tag, ok := f.Tag.Lookup("js")
	if !ok {
		tag = f.Tag.Get("json")
	}
	if tag == "-" {
		return "", false, true
	}
	parts := strings.Split(tag, ",")
	name = parts[0]
	if name == "" {
		name = f.Name
	}
	for _, opt := range parts[1:] {
		if opt == "omitempty" {
			omitEmpty = true
		}
	}
	return name, omitEmpty, false
}

// throwGoError turns the error a Go function returned into a thrown value.
//
// An error that already carries a JavaScript value is rethrown as that value: a
// callback that let one through is passing it on rather than reporting a
// failure of its own, and wrapping it would lose which kind it was. Source that
// failed to compile is a SyntaxError for the same reason.
func throwGoError(rt *vm.Runtime, err error) error {
	depth := rt.FrameDepth()
	thrown := goErrorThrown(rt, err)
	hostReturned(rt, depth)
	return thrown
}

// goErrorThrown is throwGoError, which asks after the error's own methods.
func goErrorThrown(rt *vm.Runtime, err error) error {
	// A host function that says the runtime's own context has ended -- or
	// its worker has been told to stop -- is stopping the script, not
	// throwing: nothing catches it, as nothing catches a cancelled context
	// the interpreter notices itself. Any other deadline, one of the host's
	// own requests say, is an error like any other.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		if stopped := rt.Interrupted(); stopped != nil {
			return rt.Stop(stopped)
		}
	}
	return thrownGoError(rt, err)
}

// thrownGoError is the exception a Go error is thrown as, which is also the
// reason a promise the host rejects with it is rejected with: the value it
// already carries, a SyntaxError for source that failed to compile, or an
// Error with its message.
func thrownGoError(rt *vm.Runtime, err error) error {
	var jsErr *Error
	if errors.As(err, &jsErr) {
		if jsErr.value.rt != rt || jsErr.value.closed() {
			// An exception of another runtime is its objects, which this one
			// must not hold -- nor run their code on its goroutine. Only its
			// message crosses, and the Go error it was made from. A released
			// exception value similarly cannot be rethrown by reference.
			return rt.ThrowError(&crossedError{msg: jsErr.Error(), cause: jsErr.Unwrap()})
		}
		if jsErr.thrown != nil {
			return jsErr.thrown
		}
		return rt.ThrowValue(jsErr.value.v)
	}
	var synErr *SyntaxError
	if errors.As(err, &synErr) {
		// The message is what the parser said, as eval reports it, without
		// the prefixes a Go caller reads it with.
		msg := strings.TrimPrefix(synErr.Error(), "quickjs: ")
		return rt.ThrowSyntaxError("%s", strings.TrimPrefix(msg, "SyntaxError: "))
	}
	return rt.ThrowError(err)
}

// crossedError is another runtime's exception as it reaches this one: its
// message, and the Go error it was made from, if any.
type crossedError struct {
	msg   string
	cause error
}

func (e *crossedError) Error() string { return e.msg }
func (e *crossedError) Unwrap() error { return e.cause }

// wrapGoFunc makes a Go function callable from JavaScript.
//
// Three shapes get special treatment. A first parameter of type *Runtime receives
// the runtime so the function can call back into the engine, one of type *Scope
// a scope that has the arguments and ends with the call, and a final result
// of type error becomes a thrown exception rather than a returned value.
//
// A function of a signature that is called without reflection has its call; a nil one is
// for any function.
//
// Not inlined: its closure is known by its name (vm's holdsNothing).
//
//go:noinline
func wrapGoFunc(rt *vm.Runtime, fv reflect.Value, call *goCall) (vm.Value, error) {
	t := fv.Type()

	wantsRuntime := t.NumIn() > 0 && t.In(0) == runtimeType
	wantsScope := t.NumIn() > 0 && t.In(0) == scopeType
	firstArg := 0
	if wantsRuntime || wantsScope {
		firstArg = 1
	}
	returnsError := t.NumOut() > 0 && t.Out(t.NumOut()-1) == errorType

	// A variadic function takes whatever arguments are left over in its last
	// parameter, so its declared arity counts the ones before that: a call
	// supplying none of them is still a complete call.
	variadic := t.IsVariadic()
	fixed := t.NumIn()
	var restElem reflect.Type
	if variadic {
		fixed--
		restElem = t.In(fixed).Elem()
	}
	arity := fixed - firstArg
	// The parameters' types, which a call would ask for again: nil for a Value's.
	params, restValues := make([]reflect.Type, arity), restElem == valueType
	for i := range params {
		if p := t.In(firstArg + i); p != valueType {
			params[i] = p
		}
	}
	name := "" // a Go function has no name the engine can see

	native := func(callRT *vm.Runtime, this vm.Value, args []vm.Value, open bool) (vm.Value, error) {
		if call != nil {
			return call.call(callRT, args, open)
		}
		in := make([]reflect.Value, 0, max(t.NumIn(), firstArg+len(args)))
		var of *heap.RootCell
		if wantsRuntime || wantsScope {
			host := hostOf(callRT)
			if wantsScope {
				s := host.NewScope()
				defer s.closeInCall() // once the result has been converted
				of = s.s.Cell()
				in = append(in, reflect.ValueOf(s))
			} else {
				in = append(in, reflect.ValueOf(host))
			}
		}
		for i, pt := range params {
			var av vm.Value
			if i < len(args) {
				av = args[i]
			} else {
				av = vm.Undefined
			}
			if pt == nil {
				in = append(in, valueArgument(callRT, of, av))
				continue
			}
			dst := reflect.New(pt).Elem()
			if err := decodeInto(callRT, of, av, dst); err != nil {
				return vm.Undefined, badArgument(callRT, i, err)
			}
			in = append(in, dst)
		}
		if variadic {
			for i := arity; i < len(args); i++ {
				if restValues {
					in = append(in, valueArgument(callRT, of, args[i]))
					continue
				}
				dst := reflect.New(restElem).Elem()
				if err := decodeInto(callRT, of, args[i], dst); err != nil {
					return vm.Undefined, badArgument(callRT, i, err)
				}
				in = append(in, dst)
			}
		}

		depth := callRT.FrameDepth()
		callRT.HostCode(open)
		out := fv.Call(in)
		if err := goFuncReturned(callRT, fv, depth, open); err != nil {
			return vm.Undefined, err
		}
		if returnsError {
			if e := out[len(out)-1]; !e.IsNil() {
				// A returned error becomes a thrown exception.
				return vm.Undefined, throwGoError(callRT, e.Interface().(error))
			}
			out = out[:len(out)-1]
		}
		if len(out) == 1 && wholeAtOnce(out[0]) {
			// As encodeResults has it, without a call of it between.
			return encodeAt(callRT, out[0], 0)
		}
		return encodeResults(callRT, out)
	}

	return rt.NewHostFunction(name, arity, native), nil
}

// hostOf is the Runtime the host made, which a function that takes one is given, so that
// what it compiles is compiled as that runtime compiles.
func hostOf(rt *vm.Runtime) *Runtime {
	if host, _ := rt.Host.(*Runtime); host != nil {
		return host
	}
	return &Runtime{rt: rt}
}

// badArgument is the exception of an argument, the i-th, that err says does not convert.
func badArgument(rt *vm.Runtime, i int, err error) error {
	return rt.ThrowTypeError("argument %d: %s", i+1, err.Error())
}

// goFuncReturned is asked right after the Go function fv, which was called at the frame
// depth, and gives the error that ends the script where there is one.
//
// A panic leaving the function unwinds the script that called it, up to the call into
// the runtime that ran it, which records it (vm.Unwound). One that the function recovered
// for itself, of a call it made into the runtime, left the frames of that call: the script
// would go on in them, and the recorded panic goes on in its place (vm.HostUnwoundCheck).
func goFuncReturned(rt *vm.Runtime, fv reflect.Value, depth int, open bool) error {
	if !rt.HostBack(open) {
		panic(vm.SharedBy("the Go function " + goFuncPlace(fv)))
	}
	hostReturned(rt, depth)
	// A function that closed its runtime -- as process.exit does -- has ended the script
	// there: nothing more of it runs, not a catch and not a finally.
	if host, _ := rt.Host.(*Runtime); host != nil && host.closed {
		return ErrClosed
	}
	return nil
}

// valueArgument is val for a parameter of type Value, of the scope that has the cell of,
// if it is a scope's. It is made where reflect takes it from, by one allocation:
// decodeInto makes it in an interface and copies it into another.
func valueArgument(rt *vm.Runtime, of *heap.RootCell, val vm.Value) reflect.Value {
	v := new(Value)
	*v = wrapOf(rt, of, val)
	return reflect.ValueOf(v).Elem()
}

// ---------------------------------------------------------------------------
// Decoding
// ---------------------------------------------------------------------------

// Decode converts a JavaScript value into a Go value, following the conventions
// of encoding/json.
//
// dst must be a non-nil pointer. A *any receives the natural Go form: nil for
// null and undefined, bool, float64, string, []any or map[string]any.
//
// A conversion may run script, a getter or a valueOf, which may change what is being
// decoded. A list gives as many elements as it had when its turn came, each as it is when
// its own comes; one that is gone by then keeps the zero value, as a hole does.
//
// Where the script throws on the way -- a getter, a valueOf -- the error says
// where in the value it was, and errors.As finds the *Error in it.
func (v Value) Decode(dst any) (err error) {
	rv := reflect.ValueOf(dst)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("quickjs: Decode requires a non-nil pointer, got %T", dst)
	}
	if v.closed() {
		return v.closedErr()
	}
	if v.rt == nil {
		return decodeInto(nil, nil, v.v, rv.Elem()) // gcroot: with no runtime there is no exception
	}
	var g vm.EntryGuard
	_, ok := v.enterHost(true, &g)
	if !ok {
		return v.closedErr()
	}
	defer g.ExitTo(&err)
	// The one way out: what a getter or a conversion threw is held for the host.
	err = heldThrown(v.rt, decodeInto(v.rt, v.root, v.v, rv.Elem()))
	g.Complete()
	return err
}

// decodeInto converts one value into a settable destination. What it gives the
// host is of the scope that has the cell of, if it is a scope's. rt is nil for
// the zero Value, which is the number zero: decoding a number needs no
// runtime but to make its string.
func decodeInto(rt *vm.Runtime, of *heap.RootCell, val vm.Value, dst reflect.Value) error {
	d := decoder{rt: rt, of: of}
	return d.at(val, dst, 0)
}

// A decoder converts one value, with what it refers to.
type decoder struct {
	rt *vm.Runtime
	of *heap.RootCell
}

// toNumber is rt's ToNumber, a number's its own.
func toNumber(rt *vm.Runtime, v vm.Value) (float64, error) {
	if v.IsNumber() {
		return v.Number(), nil
	}
	return rt.ToNumber(v)
}

// at is decodeInto of a value depth levels down.
//
// It defers nothing, which each of its many returns would ask after, and what it calls
// for a list, a map or a structure has the variables of that alone: it is called for
// each number of a list.
func (d *decoder) at(val vm.Value, dst reflect.Value, depth int) error {
	if depth > maxConvertDepth {
		return errConvertDepth
	}
	rt := d.rt
	// A destination of type Value or any takes the value as-is.
	switch dst.Type() {
	case valueType:
		dst.Set(reflect.ValueOf(wrapOf(rt, d.of, val)))
		return nil
	}
	if dst.Kind() == reflect.Interface && dst.NumMethod() == 0 {
		natural, err := d.natural(val, depth)
		if err != nil {
			return err
		}
		if natural == nil {
			dst.Set(reflect.Zero(dst.Type()))
			return nil
		}
		dst.Set(reflect.ValueOf(natural))
		return nil
	}

	switch dst.Kind() {
	case reflect.Pointer:
		if val.IsNullish() {
			dst.Set(reflect.Zero(dst.Type()))
			return nil
		}
		p := reflect.New(dst.Type().Elem())
		if err := d.at(val, p.Elem(), depth+1); err != nil {
			return err
		}
		dst.Set(p)
		return nil

	case reflect.Bool:
		dst.SetBool(rt.Truthy(val))
		return nil

	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := toNumber(rt, val)
		if err != nil {
			return err
		}
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return fmt.Errorf("cannot convert %v to %s", n, dst.Type())
		}
		if dst.OverflowInt(int64(n)) {
			return fmt.Errorf("%v overflows %s", n, dst.Type())
		}
		dst.SetInt(int64(n))
		return nil

	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := toNumber(rt, val)
		if err != nil {
			return err
		}
		if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
			return fmt.Errorf("cannot convert %v to %s", n, dst.Type())
		}
		if dst.OverflowUint(uint64(n)) {
			return fmt.Errorf("%v overflows %s", n, dst.Type())
		}
		dst.SetUint(uint64(n))
		return nil

	case reflect.Float32, reflect.Float64:
		n, err := toNumber(rt, val)
		if err != nil {
			return err
		}
		dst.SetFloat(n)
		return nil

	case reflect.String:
		if rt == nil {
			dst.SetString("0") // the zero Value
			return nil
		}
		s, err := rt.ToString(val)
		if err != nil {
			return err
		}
		dst.SetString(rt.StrCopyGo(s))
		return nil

	case reflect.Slice:
		return d.list(val, dst, depth)

	case reflect.Map:
		return d.dict(val, dst, depth)

	case reflect.Struct:
		return d.structure(val, dst, depth)
	}
	return fmt.Errorf("quickjs: cannot decode into %s", dst.Type())
}

// list is at of a slice.
func (d *decoder) list(val vm.Value, dst reflect.Value, depth int) error {
	if val.IsNullish() {
		dst.Set(reflect.Zero(dst.Type()))
		return nil
	}
	if !d.rt.IsArray(val) {
		return fmt.Errorf("cannot decode %s into %s", describeKind(d.rt, val), dst.Type())
	}
	o := val.Object()
	n := d.rt.ElementCount(o)
	out := reflect.MakeSlice(dst.Type(), n, n)
	for i := range n {
		// The conversion of the one before may have changed the list.
		el, ok := d.rt.ElementAt(o, i)
		if !ok {
			continue
		}
		if err := d.at(el, out.Index(i), depth+1); err != nil {
			return located(err, "index %d", i)
		}
	}
	dst.Set(out)
	return nil
}

// dict is at of a map.
func (d *decoder) dict(val vm.Value, dst reflect.Value, depth int) error {
	if val.IsNullish() {
		dst.Set(reflect.Zero(dst.Type()))
		return nil
	}
	rt := d.rt
	if !val.IsObject() {
		return fmt.Errorf("cannot decode %s into %s", describeKind(rt, val), dst.Type())
	}
	if dst.Type().Key().Kind() != reflect.String {
		return fmt.Errorf("quickjs: a map key must be a string, not %s", dst.Type().Key())
	}
	out := reflect.MakeMap(dst.Type())
	keys := rt.OwnKeys(val.Object())
	defer rt.CloseHeld(rt.OpenHeld())
	rt.HoldKeys(keys)
	for _, k := range keys {
		pv, err := rt.GetProp(val, k)
		if err != nil {
			return err
		}
		ev := reflect.New(dst.Type().Elem()).Elem()
		if err := d.at(pv, ev, depth+1); err != nil {
			return located(err, "key %q", rt.AtomName(k))
		}
		out.SetMapIndex(reflect.ValueOf(rt.AtomName(k)).Convert(dst.Type().Key()), ev)
	}
	dst.Set(out)
	return nil
}

// structure is at of a struct.
func (d *decoder) structure(val vm.Value, dst reflect.Value, depth int) error {
	if val.IsNullish() {
		return nil
	}
	rt := d.rt
	if !val.IsObject() {
		return fmt.Errorf("cannot decode %s into %s", describeKind(rt, val), dst.Type())
	}
	t := dst.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, skip := fieldName(f)
		if skip {
			continue
		}
		pv, err := rt.GetProp(val, rt.Intern(name))
		if err != nil {
			return err
		}
		// An absent property leaves the field at its zero value, as
		// encoding/json does.
		if pv.IsUndefined() {
			continue
		}
		if err := d.at(pv, dst.Field(i), depth+1); err != nil {
			return located(err, "field %s", f.Name)
		}
	}
	return nil
}

// located is err with where in the value it arose, as "field Name: ...";
// but the depth error as it is, which would otherwise carry thousands of
// places, one for each level of a value that refers to itself.
func located(err error, format string, args ...any) error {
	if errors.Is(err, errConvertDepth) {
		return err
	}
	return fmt.Errorf(format+": %w", append(args, err)...)
}

// natural converts a value depth levels down to the Go form a *any
// destination receives.
func (d *decoder) natural(val vm.Value, depth int) (any, error) {
	if depth > maxConvertDepth {
		return nil, errConvertDepth
	}
	rt := d.rt
	switch val.Kind() {
	case vm.KindUndefined, vm.KindNull:
		return nil, nil
	case vm.KindBool:
		return val.BoolValue(), nil
	case vm.KindNumber:
		return val.Number(), nil
	case vm.KindString:
		return rt.StrCopyGo(val.String()), nil
	case vm.KindBigInt:
		return rt.ValueBigIntText(val), nil
	case vm.KindSymbol:
		return rt.SymbolString(val.Symbol()), nil
	}
	if rt.IsArray(val) {
		return d.naturalList(val, depth)
	}
	if rt.IsCallable(val) {
		// A function has no natural Go form, so it stays a Value.
		return wrapOf(rt, d.of, val), nil
	}
	return d.naturalDict(val, depth)
}

// naturalList is natural of an array.
func (d *decoder) naturalList(val vm.Value, depth int) (any, error) {
	o := val.Object()
	out := make([]any, d.rt.ElementCount(o))
	for i := range out {
		el, ok := d.rt.ElementAt(o, i) // as list
		if !ok {
			continue
		}
		nv, err := d.natural(el, depth+1)
		if err != nil {
			return nil, err
		}
		out[i] = nv
	}
	return out, nil
}

// naturalDict is natural of another object.
func (d *decoder) naturalDict(val vm.Value, depth int) (any, error) {
	rt := d.rt
	out := make(map[string]any)
	keys := rt.OwnKeys(val.Object())
	defer rt.CloseHeld(rt.OpenHeld())
	rt.HoldKeys(keys)
	for _, k := range keys {
		pv, err := rt.GetProp(val, k)
		if err != nil {
			return nil, err
		}
		nv, err := d.natural(pv, depth+1)
		if err != nil {
			return nil, err
		}
		out[rt.AtomName(k)] = nv
	}
	return out, nil
}

func describeKind(rt *vm.Runtime, v vm.Value) string {
	switch {
	case rt.IsArray(v):
		return "array"
	case rt.IsCallable(v):
		return "function"
	}
	return v.Kind().String()
}

// goFuncPlace names the Go function fv, with the file and the line it begins at.
func goFuncPlace(fv reflect.Value) string {
	f := runtime.FuncForPC(fv.Pointer())
	if f == nil {
		return fv.Type().String()
	}
	file, line := f.FileLine(f.Entry())
	return fmt.Sprintf("%s (%s:%d)", f.Name(), filepath.Base(file), line)
}
