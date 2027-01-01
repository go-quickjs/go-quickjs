package quickjs

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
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
	ok := r.enterHost(false, &g)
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

// What a conversion to script has made is in Go's memory until it is whole: the
// elements of a list in a slice, which no collection reads. And it may run script
// meanwhile, by a method of the host's: a map key's String. So each conversion
// holds collections off (startMaking) for as long as it takes: encodeValue, encodeReflect
// and encodeResults, one of which every other goes through.
//
// The other way, decoding, holds nothing in Go's memory but a list of keys, which
// it says it holds (vm.Runtime's HoldKeys): an array's elements it reads where
// they are, in the engine's heap.

// making is the time a conversion takes, in which no collection comes: from
// startMaking to its end, which is to be deferred.
type making struct{ h *heap.Heap }

func startMaking(rt *vm.Runtime) making {
	h := rt.Heap()
	if h != nil {
		h.EnterNoGC()
	}
	return making{h}
}

func (m making) end() {
	if m.h != nil {
		m.h.LeaveNoGC()
	}
}

// encodeValue converts a Go value into the engine's representation. One that is made of
// no more than itself leaves nothing for a collection to miss, and is not held.
func encodeValue(rt *vm.Runtime, v any) (vm.Value, error) {
	if enc, ok := encodeScalar(v); ok {
		return enc, nil
	}
	switch x := v.(type) {
	case Value:
		if err := x.checkIncoming(rt); err != nil {
			return vm.Undefined, err
		}
		return x.v, nil
	case string:
		return vm.Str(rt.NewString(x)), nil
	}
	return encodeMade(rt, v)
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
	defer startMaking(rt).end()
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
		return vm.Obj(rt.NewArray(vals)), nil
	case error:
		return rt.NewError("Error", x.Error()), nil
	}

	rv := reflect.ValueOf(v)
	return encodeReflect(rt, rv)
}

var (
	valueType   = reflect.TypeOf(Value{})
	promiseType = reflect.TypeOf((*Promise)(nil))
)

// maxConvertDepth is how deeply a value Encode or Decode converts may nest,
// as JSON's may (jsonMaxDepth): the conversion recurses once a level, and a
// Go stack that overflows ends the process, which a value that refers to
// itself -- a map holding itself, an object its own property -- made it do.
const maxConvertDepth = 10000

// errConvertDepth reports a value nested past maxConvertDepth.
var errConvertDepth = fmt.Errorf("quickjs: a value nests more than %d levels deep, or refers to itself", maxConvertDepth)

func encodeReflect(rt *vm.Runtime, rv reflect.Value) (vm.Value, error) {
	if k := rv.Kind(); k < reflect.Array || k == reflect.String {
		return encodeAt(rt, rv, 0) // whole at once
	}
	defer startMaking(rt).end()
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
	defer startMaking(rt).end()
	vals := make([]vm.Value, len(out))
	for i, o := range out {
		v, err := encodeAt(rt, o, 0)
		if err != nil {
			return vm.Undefined, err
		}
		vals[i] = v
	}
	return vm.Obj(rt.NewArray(vals)), nil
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
		vals := make([]vm.Value, rv.Len()) // gcroot: encodeReflect's short way, which holds nothing, has no list
		for i := 0; i < rv.Len(); i++ {
			el, err := encodeAt(rt, rv.Index(i), depth+1)
			if err != nil {
				return vm.Undefined, err
			}
			vals[i] = el
		}
		return vm.Obj(rt.NewArray(vals)), nil

	case reflect.Map:
		if rv.IsNil() {
			return vm.Null, nil
		}
		o := rt.NewObject()
		iter := rv.MapRange()
		for iter.Next() {
			// Keys are stringified, since a JavaScript property key is a
			// string or a symbol.
			frames := rt.FrameDepth()
			key := fmt.Sprint(iter.Key().Interface())
			hostReturned(rt, frames)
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
		return wrapGoFunc(rt, rv)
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
// Two shapes get special treatment. A first parameter of type *Runtime receives
// the runtime so the function can call back into the engine, and a final result
// of type error becomes a thrown exception rather than a returned value.
func wrapGoFunc(rt *vm.Runtime, fv reflect.Value) (vm.Value, error) {
	t := fv.Type()

	wantsRuntime := t.NumIn() > 0 && t.In(0) == reflect.TypeOf((*Runtime)(nil))
	firstArg := 0
	if wantsRuntime {
		firstArg = 1
	}
	returnsError := t.NumOut() > 0 && t.Out(t.NumOut()-1) == reflect.TypeOf((*error)(nil)).Elem()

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
	name := "" // a Go function has no name the engine can see

	native := func(callRT *vm.Runtime, this vm.Value, args []vm.Value) (vm.Value, error) {
		in := make([]reflect.Value, 0, max(t.NumIn(), firstArg+len(args)))
		if wantsRuntime {
			// The function is given the Runtime the host made, so that what
			// it compiles is compiled as that runtime compiles.
			host, _ := callRT.Host.(*Runtime)
			if host == nil {
				host = &Runtime{rt: callRT}
			}
			in = append(in, reflect.ValueOf(host))
		}
		for i := 0; i < arity; i++ {
			pt := t.In(firstArg + i)
			var av vm.Value
			if i < len(args) {
				av = args[i]
			} else {
				av = vm.Undefined
			}
			dst := reflect.New(pt).Elem()
			if err := decodeInto(callRT, av, dst); err != nil {
				return vm.Undefined, callRT.ThrowTypeError(
					"argument %d: %s", i+1, err.Error())
			}
			in = append(in, dst)
		}
		if variadic {
			for i := arity; i < len(args); i++ {
				dst := reflect.New(restElem).Elem()
				if err := decodeInto(callRT, args[i], dst); err != nil {
					return vm.Undefined, callRT.ThrowTypeError(
						"argument %d: %s", i+1, err.Error())
				}
				in = append(in, dst)
			}
		}

		// A panic leaving the function unwinds the script that called it,
		// up to the call into the runtime that ran it, which records it
		// (vm.Unwound). One that the function recovered for itself, of a
		// call it made into the runtime, left the frames of that call: the
		// script would go on in them, and the recorded panic goes on in
		// its place (vm.HostUnwoundCheck).
		depth := callRT.FrameDepth()
		out := fv.Call(in)
		hostReturned(callRT, depth)

		// A function that closed its runtime -- as process.exit does -- has
		// ended the script there: nothing more of it runs, not a catch and
		// not a finally, as V8's TerminateExecution has it.
		if host, _ := callRT.Host.(*Runtime); host != nil && host.closed {
			return vm.Undefined, ErrClosed
		}
		if returnsError {
			if e := out[len(out)-1]; !e.IsNil() {
				// A returned error becomes a thrown exception.
				return vm.Undefined, throwGoError(callRT, e.Interface().(error))
			}
			out = out[:len(out)-1]
		}
		return encodeResults(callRT, out)
	}

	return rt.NewFunction(name, arity, native), nil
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
// Where the script throws on the way -- a getter, a valueOf -- the error says
// where in the value it was, and errors.As finds the *Error in it.
func (v Value) Decode(dst any) (err error) {
	rv := reflect.ValueOf(dst)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("quickjs: Decode requires a non-nil pointer, got %T", dst)
	}
	if v.closed() {
		return ErrClosed
	}
	if v.rt == nil {
		return decodeInto(nil, v.v, rv.Elem())
	}
	var g vm.EntryGuard
	_, ok := v.enterHost(false, &g)
	if !ok {
		return ErrClosed
	}
	defer g.ExitTo(&err)
	// The one way out: what a getter or a conversion threw is held for the host.
	err = heldThrown(v.rt, decodeInto(v.rt, v.v, rv.Elem()))
	g.Complete()
	return err
}

// decodeInto converts one value into a settable destination. rt is nil for
// the zero Value, which is the number zero: decoding a number needs no
// runtime but to make its string.
func decodeInto(rt *vm.Runtime, val vm.Value, dst reflect.Value) error {
	return decodeAt(rt, val, dst, 0)
}

// toNumber is rt's ToNumber, a number's its own.
func toNumber(rt *vm.Runtime, v vm.Value) (float64, error) {
	if v.IsNumber() {
		return v.Number(), nil
	}
	return rt.ToNumber(v)
}

// decodeAt is decodeInto of a value depth levels down.
func decodeAt(rt *vm.Runtime, val vm.Value, dst reflect.Value, depth int) error {
	if depth > maxConvertDepth {
		return errConvertDepth
	}
	// A destination of type Value or any takes the value as-is.
	switch dst.Type() {
	case reflect.TypeOf(Value{}):
		dst.Set(reflect.ValueOf(wrapValue(rt, val)))
		return nil
	}
	if dst.Kind() == reflect.Interface && dst.NumMethod() == 0 {
		natural, err := naturalAt(rt, val, depth)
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
		if err := decodeAt(rt, val, p.Elem(), depth+1); err != nil {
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
		if val.IsNullish() {
			dst.Set(reflect.Zero(dst.Type()))
			return nil
		}
		if !rt.IsArray(val) {
			return fmt.Errorf("cannot decode %s into %s", describeKind(rt, val), dst.Type())
		}
		elems := rt.ArrayElements(val.Object())
		out := reflect.MakeSlice(dst.Type(), len(elems), len(elems))
		for i, el := range elems {
			if vm.IsHole(el) {
				continue
			}
			if err := decodeAt(rt, el, out.Index(i), depth+1); err != nil {
				return located(err, "index %d", i)
			}
		}
		dst.Set(out)
		return nil

	case reflect.Map:
		if val.IsNullish() {
			dst.Set(reflect.Zero(dst.Type()))
			return nil
		}
		if !val.IsObject() {
			return fmt.Errorf("cannot decode %s into %s", describeKind(rt, val), dst.Type())
		}
		if dst.Type().Key().Kind() != reflect.String {
			return fmt.Errorf("quickjs: a map key must be a string, not %s", dst.Type().Key())
		}
		out := reflect.MakeMap(dst.Type())
		keys := rt.OwnKeys(val.Object())
		sc := rt.OpenHeld()
		defer rt.CloseHeld(sc)
		rt.HoldKeys(keys)
		for _, k := range keys {
			pv, err := rt.GetProp(val, k)
			if err != nil {
				return err
			}
			ev := reflect.New(dst.Type().Elem()).Elem()
			if err := decodeAt(rt, pv, ev, depth+1); err != nil {
				return located(err, "key %q", rt.AtomName(k))
			}
			out.SetMapIndex(reflect.ValueOf(rt.AtomName(k)).Convert(dst.Type().Key()), ev)
		}
		dst.Set(out)
		return nil

	case reflect.Struct:
		if val.IsNullish() {
			return nil
		}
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
			if err := decodeAt(rt, pv, dst.Field(i), depth+1); err != nil {
				return located(err, "field %s", f.Name)
			}
		}
		return nil
	}
	return fmt.Errorf("quickjs: cannot decode into %s", dst.Type())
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

// naturalAt converts a value depth levels down to the Go form a *any
// destination receives.
func naturalAt(rt *vm.Runtime, val vm.Value, depth int) (any, error) {
	if depth > maxConvertDepth {
		return nil, errConvertDepth
	}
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
		elems := rt.ArrayElements(val.Object())
		out := make([]any, len(elems))
		for i, el := range elems {
			if vm.IsHole(el) {
				continue
			}
			nv, err := naturalAt(rt, el, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = nv
		}
		return out, nil
	}
	if rt.IsCallable(val) {
		// A function has no natural Go form, so it stays a Value.
		return wrapValue(rt, val), nil
	}
	out := make(map[string]any)
	keys := rt.OwnKeys(val.Object())
	sc := rt.OpenHeld()
	defer rt.CloseHeld(sc)
	rt.HoldKeys(keys)
	for _, k := range keys {
		pv, err := rt.GetProp(val, k)
		if err != nil {
			return nil, err
		}
		nv, err := naturalAt(rt, pv, depth+1)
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
