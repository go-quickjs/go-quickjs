package quickjs

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jsnum"
	"github.com/go-quickjs/go-quickjs/internal/parser"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// bytecodeFunc is the compiled form Eval hands to the interpreter. It is
// aliased so that the public package does not expose the internal type.
type bytecodeFunc = bytecode.Function

// vmObj is a small helper so this file does not repeat the conversion.
func vmObj(o vm.Object) vm.Value { return vm.Obj(o) }

// Kind classifies a Value.
type Kind uint8

const (
	KindUndefined Kind = iota
	KindNull
	KindBool
	KindNumber
	KindString
	KindSymbol
	KindBigInt
	KindObject
	KindArray
	KindFunction
)

func (k Kind) String() string {
	switch k {
	case KindUndefined:
		return "undefined"
	case KindNull:
		return "null"
	case KindBool:
		return "boolean"
	case KindNumber:
		return "number"
	case KindString:
		return "string"
	case KindSymbol:
		return "symbol"
	case KindBigInt:
		return "bigint"
	case KindArray:
		return "array"
	case KindFunction:
		return "function"
	}
	return "object"
}

// Value is a JavaScript value.
//
// A Value is only meaningful while the Runtime that produced it is open, and
// only to that Runtime: another refuses it with ErrForeignValue. So take what
// you need of it -- its String, its Float, what it decodes to -- before you
// close the Runtime. Once that is closed, by the host or because a panic broke
// it (ErrInternal), or the Value released, it cannot be read. Each of its
// methods that returns an error returns ErrClosed, as the Runtime's do, and
// where it is handed to the Runtime it is refused with the same. The others
// have no error to return:
//
//   - String is "<closed>" of a string, a symbol, an object and a BigInt of
//     2^49 or more, Float NaN, Int 0 and Bool false;
//   - Len is 0, Keys and Bytes find nothing, and SetCloneBrand brands
//     nothing;
//   - Kind and the Is methods tell what the Value itself says, which of an
//     object is not that it was an array or a function: it is of KindObject.
//
// A number, a boolean, undefined, null and a BigInt below 2^49 lie in the
// Value: of these the methods that return no error tell what they told before.
//
// An *Error stays readable: its Error and its Stack, not its Value.
//
// Values are compared with Equal and StrictEqual rather than ==, because
// JavaScript equality is not Go equality.
//
// A Value keeps what it names alive -- an object, and all that it reaches --
// until Go's collector has found that the host dropped it, or Release is
// called. One that a Go function given to the script captured is kept for as
// long as the script has the function: a function that captured its own object
// keeps it until the Runtime is closed. A value of a Scope is kept until that ends.
//
// The zero Value is the number zero, wherever it goes: handed to the engine --
// Set, a call's arguments, a Go function's result, a struct's field -- it is 0,
// and Kind, String, Float, Decode and the comparisons say so. It belongs to no
// runtime, so what needs one -- Get, Set, Call, New -- returns ErrClosed.
type Value struct {
	v    vm.Value
	root *heap.RootCell
	rt   *vm.Runtime
}

// wrapValue wraps a vm.Value for return to the Go host, allocating a host-root
// cell for engine-heap values so the collector traces them.
func wrapValue(rt *vm.Runtime, v vm.Value) Value {
	var root *heap.RootCell
	if rt != nil && v.NeedsHostRoot() {
		root = rt.NewHostRoot(v)
	}
	return Value{v: v, root: root, rt: rt}
}

// keep has v's root be there until here: without it Go's collector may find the root
// dead once a method has read what v names and needs v no more, and a collection of the
// runtime's on another goroutine then frees the object under the method. So whoever
// reads v.v calls it afterwards: once the runtime is held (EnterEntry, BeginUse), which
// keeps such a collection out, or else once done with the object
// (TestReadsOfValuesKeepThem).
func (v Value) keep() { runtime.KeepAlive(v.root) }

// foreign reports whether v belongs to a runtime other than rt, which must
// not take it (ErrForeignValue).
func (v Value) foreign(rt *vm.Runtime) bool { return v.rt != nil && v.rt != rt }

// checkIncoming validates a Value passed from the host into rt, rejecting
// foreign values with ErrForeignValue and released or closed values with
// ErrClosed.
func (v Value) checkIncoming(rt *vm.Runtime) error {
	if v.foreign(rt) {
		return ErrForeignValue
	}
	if v.closed() {
		return v.closedErr()
	}
	return nil
}

// closed reports whether v belongs to a Runtime that has been closed, whose
// heap a method of v must neither read nor write, or was released, so that
// what it names may be gone.
func (v Value) closed() bool {
	if v.rt == nil {
		return false
	}
	if v.root != nil && v.root.Released() {
		return true
	}
	host, _ := v.rt.Host.(*Runtime)
	return host != nil && host.closed
}

// refused reports whether v is not to be read: it lies in the heap, and its
// runtime was closed or v released. What lies in the Value itself is readable
// for good.
func (v Value) refused() bool { return v.v.NeedsHostRoot() && v.closed() }

// closedText is the String of a Value that is refused.
const closedText = "<closed>"

// gone reports whether what v names is not there any more: v was released, or its
// runtime's heap closed. That of a runtime closed from inside its script, or
// broken by a panic, is there until the call that ran it has ended or the
// host closes it, which an *Error's text is read from until then.
func (v Value) gone() bool { return v.released() || v.rt != nil && v.rt.HeapClosed() }

// released reports whether v or a copy of it was released (Release).
func (v Value) released() bool { return v.root != nil && v.root.Released() }

// Release says that the host is done with v, so that the runtime's next
// collection can free what v alone kept, without waiting for Go's collector to
// find v dropped. It is not needed for that: a Value the host just drops is let go
// of too, only later. A second Release, of v or a copy of it, does nothing, nor
// does that of a number, a boolean, undefined or null, of the zero Value, or of a
// closed runtime's value.
//
// The bytes of a WebAssembly memory that Bytes gave of v last until then, and the
// memory with them until the runtime is closed if v is not released.
//
// Like every method of a Value it is called where the runtime is used: on another
// goroutine, Post it. Nothing tells the host of that mistake.
//
// A released value and its copies name nothing any more. Their methods answer
// as those of a closed runtime's values do (Value) -- with ErrClosed, or with
// what cannot be taken for an answer -- and passing one to the runtime is
// ErrClosed.
//
// A value of a Scope ends with that, and Release does nothing with it.
func (v Value) Release() {
	if v.root == nil || v.rt == nil || v.root.IsScope() {
		return
	}
	v.rt.BeginUse()
	defer v.rt.EndUse()
	v.rt.ReleaseHostValue(v.root, v.v)
	v.keep()
	v.rt.UseDone()
}

// Kind returns the value's type, distinguishing arrays and functions from plain
// objects because that is usually what a caller wants to branch on. Once the
// runtime is closed or the value released each of them is KindObject.
func (v Value) Kind() Kind {
	switch v.v.Kind() {
	case vm.KindUndefined:
		return KindUndefined
	case vm.KindNull:
		return KindNull
	case vm.KindBool:
		return KindBool
	case vm.KindNumber:
		return KindNumber
	case vm.KindString:
		return KindString
	case vm.KindSymbol:
		return KindSymbol
	case vm.KindBigInt:
		return KindBigInt
	}
	if v.rt == nil || v.closed() {
		return KindObject
	}
	kind := KindObject
	switch {
	case v.rt.IsCallable(v.v):
		kind = KindFunction
	case v.rt.IsArray(v.v):
		kind = KindArray
	}
	v.keep()
	return kind
}

// IsUndefined reports whether the value is undefined.
func (v Value) IsUndefined() bool { return v.v.IsUndefined() }

// IsNull reports whether the value is null.
func (v Value) IsNull() bool { return v.v.IsNull() }

// IsNullish reports whether the value is null or undefined.
func (v Value) IsNullish() bool { return v.v.IsNullish() }

// IsString reports whether the value is a string.
func (v Value) IsString() bool { return v.v.Kind() == vm.KindString }

// IsObject reports whether the value is an object, including arrays and
// functions.
func (v Value) IsObject() bool { return v.v.IsObject() }

// IsFunction reports whether the value can be called, which nothing can once the
// runtime is closed or the value released.
func (v Value) IsFunction() bool {
	if v.rt == nil || v.closed() {
		return false
	}
	f := v.rt.IsCallable(v.v)
	v.keep()
	return f
}

// IsArray reports whether the value is an array. It reports false once the
// runtime is closed or the value released.
func (v Value) IsArray() bool {
	if v.rt == nil || v.closed() {
		return false
	}
	a := v.rt.IsArray(v.v)
	v.keep()
	return a
}

// String returns the value's string form, as String(v) would in script.
//
// It satisfies fmt.Stringer, so a Value can be printed directly. A conversion
// that would throw -- a symbol, or an object whose toString throws -- yields a
// placeholder rather than panicking, because a String method must not fail.
// For the same reason it is "<closed>" where the value cannot be read any more:
// of a string, a symbol, an object or a large BigInt, once the runtime is closed
// or the value released.
//
// Each call makes a Go string. AppendString writes into a buffer of the host's,
// and returns an error in place of a placeholder.
func (v Value) String() string {
	if v.rt == nil {
		return "0" // the zero Value
	}
	if v.refused() {
		return closedText
	}
	if v.v.IsString() {
		text, _ := v.stringText()
		return text
	}
	var g vm.EntryGuard
	if _, ok := v.enterHost(true, &g); ok {
		defer g.Exit()
		s, err := v.rt.ToString(v.v)
		g.Complete()
		if err != nil {
			return "<" + v.Kind().String() + ">"
		}
		return v.rt.StrCopyGo(s)
	}
	if text, ok := v.ownText(); ok {
		return text
	}
	return closedText // the runtime was closed since
}

// ownText is the text of a value that lies in the Value itself, which is readable once
// the runtime is closed.
func (v Value) ownText() (string, bool) {
	switch v.v.Kind() {
	case vm.KindUndefined:
		return "undefined", true
	case vm.KindNull:
		return "null", true
	case vm.KindBool:
		return strconv.FormatBool(v.v.BoolValue()), true
	case vm.KindNumber:
		return jsnum.FormatFloat(v.v.Number()), true
	case vm.KindBigInt:
		if !v.v.IsHeapBigInt() {
			text := v.rt.ValueBigIntText(v.v)
			v.keep()
			return text, true
		}
	}
	return "", false
}

// AppendString appends the value's string form to b and returns the extended
// slice. The text is String's, byte for byte, and no Go string is made of it: a
// host that reads many strings uses one buffer for all,
//
//	buf, err = v.AppendString(buf[:0])
//
// and a string for which b has room allocates nothing on Go's heap, unless a
// script made it by many additions at its front, as s = x + s. Half a surrogate
// pair, which a script's string may have, is three bytes that are no valid UTF-8.
//
// Where String has a placeholder AppendString returns an error, and b as it
// was: what the conversion throws, of a symbol or an object whose toString
// throws, as an *Error, and ErrClosed once the runtime is closed or the value
// released. An object's toString has run before anything is appended.
func (v Value) AppendString(b []byte) ([]byte, error) {
	if v.rt == nil {
		return append(b, '0'), nil // the zero Value
	}
	if v.refused() {
		return b, v.closedErr()
	}
	if v.v.IsString() {
		s := v.v.String()
		if !v.rt.StrFlat(s) {
			return v.appendPieces(b), nil
		}
		b = v.rt.Heap().AppendString(b, heap.Ref(s))
		v.keep()
		return b, nil
	}
	return v.appendConverted(b)
}

// appendPieces is AppendString of a string that is in pieces, or beside others in a table.
func (v Value) appendPieces(b []byte) []byte {
	v.rt.BeginUse()
	defer v.rt.EndUse()
	b = v.rt.Heap().AppendString(b, heap.Ref(v.v.String()))
	v.keep()
	v.rt.UseDone()
	return b
}

// appendConverted is AppendString of any other value.
func (v Value) appendConverted(b []byte) (out []byte, err error) {
	out = b
	var g vm.EntryGuard
	host, ok := v.enterHost(true, &g)
	if !ok {
		text, ok := v.ownText()
		if !ok {
			return b, v.closedErr()
		}
		return append(b, text...), nil
	}
	defer g.ExitTo(&err)
	s, err := v.rt.ToString(v.v)
	if host != nil && host.closed {
		v.rt.ReleaseClosed()
		g.Complete()
		return b, ErrClosed
	}
	if err != nil {
		g.Complete()
		return b, wrapThrown(v.rt, err)
	}
	g.Complete()
	return v.rt.Heap().AppendString(b, heap.Ref(s)), nil
}

// Bool returns the value's truthiness, as a condition would treat it. Of a value
// that cannot be read any more, the runtime closed or the value released, it is
// false (Value).
func (v Value) Bool() bool {
	if v.refused() {
		return false
	}
	if v.rt == nil {
		n := v.v.Number()
		return n != 0 && !math.IsNaN(n)
	}
	b := v.rt.Truthy(v.v)
	v.keep()
	return b
}

// Float returns the value as a float64, converting if necessary. A value that
// cannot be converted yields NaN, and so does one that cannot be read any more,
// the runtime closed or the value released (Value).
func (v Value) Float() float64 {
	if v.rt == nil {
		return 0 // the zero Value
	}
	if v.v.IsNumber() {
		return v.v.Number()
	}
	var g vm.EntryGuard
	if _, ok := v.enterHost(true, &g); ok {
		defer g.Exit()
		n, err := v.rt.ToNumber(v.v)
		g.Complete()
		if err != nil {
			return math.NaN()
		}
		return n
	}
	switch v.v.Kind() {
	case vm.KindNull:
		return 0
	case vm.KindBool:
		if v.v.BoolValue() {
			return 1
		}
		return 0
	}
	return math.NaN()
}

// Int returns the value as an int, truncating toward zero. It is 0 where Float
// is NaN.
func (v Value) Int() int {
	f := v.Float()
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return int(f)
}

func (v Value) stringText() (string, bool) {
	if !v.v.IsString() {
		return "", false
	}
	if v.rt != nil && !v.gone() {
		if s := v.v.String(); !v.rt.StrFlat(s) {
			return v.piecesText(), true
		}
		text := v.rt.StrCopyGo(v.v.String())
		v.keep()
		return text, true
	}
	return "", false
}

// piecesText is stringText of a string that is in pieces, or beside others in a table.
func (v Value) piecesText() string {
	v.rt.BeginUse()
	defer v.rt.EndUse()
	text := v.rt.StrCopyGo(v.v.String())
	v.keep()
	v.rt.UseDone()
	return text
}

// bigIntParts are the sign and the words of v, a BigInt that lies in the heap: the
// heap's own, so that who has read them keeps v until then.
func (v Value) bigIntParts() (neg bool, words []uint64, ok bool) {
	if !v.v.IsHeapBigInt() {
		return false, nil, false
	}
	if v.rt != nil && !v.gone() {
		neg, words, ok := v.rt.HeapBigIntParts(v.v)
		v.keep()
		return neg, words, ok
	}
	return false, nil, false
}

// StrictEqual reports whether two values are === to each other. Objects and
// symbols of two runtimes never are.
//
// Of values of a closed runtime, and of those released, it tells what it can
// without reading them: two Values of one object, symbol, string or BigInt are
// equal yet once the runtime is closed, while a released Value is equal to its
// copies alone; and no string or BigInt is equal to another of the same text,
// which is not known any more.
func (v Value) StrictEqual(other Value) bool {
	if v.v.Kind() != other.v.Kind() {
		return false
	}
	if v.v.NeedsHostRoot() || other.v.NeedsHostRoot() {
		ended := v.closed() || other.closed()
		if ended || !v.v.IsString() && !v.v.IsHeapBigInt() {
			// An object or a symbol is named by its place in its runtime's heap, as a
			// string and a BigInt are that cannot be read. That of another runtime may
			// have the same, and so may what was made there since one was released.
			return v.v == other.v && v.rt == other.rt && (v.root == other.root || !v.released() && !other.released())
		}
	}
	rt := v.rt
	switch {
	case rt == nil:
		rt = other.rt
	case rt != other.rt:
		if a, ok := v.stringText(); ok {
			b, _ := other.stringText()
			return a == b
		}
		if v.v.IsHeapBigInt() && other.v.IsHeapBigInt() {
			negA, wordsA, _ := v.bigIntParts()
			negB, wordsB, _ := other.bigIntParts()
			eq := vm.EqualBigIntParts(negA, wordsA, negB, wordsB)
			v.keep()
			other.keep()
			return eq
		}
	case v.v.IsString() && (!rt.StrFlat(v.v.String()) || !rt.StrFlat(other.v.String())):
		rt.BeginUse()
		defer rt.EndUse()
	}
	eq := rt.StrictEquals(v.v, other.v)
	v.keep()
	other.keep()
	return eq
}

// Equal reports whether two values are == to each other, applying the coercion
// rules that the loose equality operator uses.
func (v Value) Equal(other Value) (_ bool, err error) {
	if v.closed() {
		return false, v.closedErr()
	}
	if other.closed() {
		return false, other.closedErr()
	}
	rt := v.rt
	if rt == nil {
		// The zero Value is 0, compared in the other's runtime -- or with
		// another zero Value, equal to it.
		if rt = other.rt; rt == nil {
			return true, nil
		}
	} else if other.foreign(rt) {
		return false, ErrForeignValue
	}
	if v.v.IsObject() == other.v.IsObject() {
		return v.equalUnconverted(rt, other)
	}
	// Loose equality can call user code through valueOf, so it can fail.
	host, _ := rt.Host.(*Runtime)
	g := rt.EnterEntry(true, rt.OnUnwound)
	defer g.ExitTo(&err)
	v.keep()
	other.keep()
	res, err := rt.Call(host.looseEqualsFn(rt), vm.Undefined,
		[]vm.Value{v.v, other.v})
	if host != nil && host.closed {
		rt.ReleaseClosed()
		g.Complete()
		return false, ErrClosed
	}
	if err != nil {
		g.Complete()
		return false, wrapThrown(rt, err)
	}
	g.Complete()
	return rt.Truthy(res), nil
}

// equalUnconverted is Equal in rt where nothing is converted, or no object is: no
// script runs. It is a function of its own for its defer: with both, Equal has
// more returns than Go lays a defer's call out at, and each would look for
// those there are.
func (v Value) equalUnconverted(rt *vm.Runtime, other Value) (bool, error) {
	rt.BeginUse()
	defer rt.EndUse()
	v.keep()
	other.keep()
	res, err := rt.LooseEquals(v.v, other.v)
	return res.Truthy(), wrapThrown(rt, err)
}

// looseEqualsFn is looseEqualsNative as a function of rt's current realm, whose errors
// it throws. The one of the runtime's own realm, which lives as long as the runtime, is
// made once and kept; in another a new one is made, which keeps no realm.
func (r *Runtime) looseEqualsFn(rt *vm.Runtime) vm.Value {
	if r == nil || !rt.InOwnRealm() {
		return rt.NewFunction("", 2, looseEqualsNative)
	}
	if r.looseEquals.rt == nil {
		r.looseEquals = wrapValue(rt, rt.NewFunction("", 2, looseEqualsNative))
	}
	fn := r.looseEquals.v
	r.looseEquals.keep()
	return fn
}

// looseEqualsNative exposes the interpreter's == so that Equal can reuse it
// rather than reimplementing the coercion table.
func looseEqualsNative(rt *vm.Runtime, this vm.Value, args []vm.Value) (vm.Value, error) {
	return rt.LooseEquals(args[0], args[1])
}

// Get reads a property.
func (v Value) Get(name string) (Value, error) {
	if v.readable() {
		got, root, how := v.rt.ReadProp(v.v, v.root, name)
		v.keep()
		if how == vm.ReadMade {
			return Value{v: got, root: root, rt: v.rt}, nil
		}
		if how == vm.ReadGetter {
			return v.getFound(got)
		}
	}
	return v.getEntered(name)
}

// getFound is Get, or Index, by an entry where the read has handed on the getter it found
// (vm.Runtime.ReadProp). v is open, and so is its runtime: the read has asked.
func (v Value) getFound(getter vm.Value) (_ Value, err error) {
	var g vm.EntryGuard
	v.rt.EnterFound(&g, v.rt.OnUnwound)
	v.keep()
	defer g.ExitTo(&err)
	res, err := v.rt.GetFound(getter, v.v)
	if host, _ := v.rt.Host.(*Runtime); host != nil && host.closed {
		v.rt.ReleaseClosed()
		g.Complete()
		return Value{}, ErrClosed
	}
	if err != nil {
		g.Complete()
		return Value{}, wrapThrown(v.rt, err)
	}
	g.Complete()
	return v.give(res), nil
}

// getEntered is Get by an entry.
func (v Value) getEntered(name string) (_ Value, err error) {
	var g vm.EntryGuard
	host, ok := v.enterHost(true, &g)
	if !ok {
		return Value{}, v.closedErr()
	}
	defer g.ExitTo(&err)
	res, err := v.rt.GetProp(v.v, v.rt.Intern(name))
	if host != nil && host.closed {
		v.rt.ReleaseClosed()
		g.Complete()
		return Value{}, ErrClosed
	}
	if err != nil {
		g.Complete()
		return Value{}, wrapThrown(v.rt, err)
	}
	g.Complete()
	return v.give(res), nil
}

// Set writes a property, converting the Go value with Encode's rules.
func (v Value) Set(name string, val any) (err error) {
	if enc, ok := encodeScalar(val); ok && v.readable() {
		wrote := v.rt.WriteProp(v.v, name, enc, false)
		v.keep()
		if wrote {
			return nil
		}
	}
	var g vm.EntryGuard
	host, ok := v.enterHost(true, &g)
	if !ok {
		return v.closedErr()
	}
	defer g.ExitTo(&err)
	encoded, err := encodeValue(v.rt, val)
	if err != nil {
		g.Complete()
		return err
	}
	sc := v.rt.Heap().OpenHandleScope()
	v.rt.Heap().PinValue(v.v.HeapValue())
	v.rt.Heap().PinValue(encoded.HeapValue())
	err = v.rt.SetProp(v.v, v.rt.Intern(name), encoded)
	if (host == nil || !host.closed) && !v.rt.HeapClosed() {
		v.rt.Heap().CloseHandleScope(sc)
	}
	if host != nil && host.closed {
		v.rt.ReleaseClosed()
		g.Complete()
		return ErrClosed
	}
	g.Complete()
	return wrapThrown(v.rt, err)
}

// Index reads an array element.
func (v Value) Index(i int) (Value, error) {
	if v.readable() && uint(i) < 1<<31 {
		got, root, how := v.rt.ReadIndex(v.v, v.root, uint32(i))
		v.keep()
		if how == vm.ReadMade {
			return Value{v: got, root: root, rt: v.rt}, nil
		}
		if how == vm.ReadGetter {
			return v.getFound(got)
		}
	}
	return v.indexEntered(i)
}

// indexEntered is Index by an entry.
func (v Value) indexEntered(i int) (_ Value, err error) {
	var g vm.EntryGuard
	host, ok := v.enterHost(true, &g)
	if !ok {
		return Value{}, v.closedErr()
	}
	defer g.ExitTo(&err)
	res, err := v.rt.GetProp(v.v, v.rt.IndexKey(i))
	if host != nil && host.closed {
		v.rt.ReleaseClosed()
		g.Complete()
		return Value{}, ErrClosed
	}
	if err != nil {
		g.Complete()
		return Value{}, wrapThrown(v.rt, err)
	}
	g.Complete()
	return v.give(res), nil
}

// Len returns an array's length, or 0 for a value that is not array-like.
func (v Value) Len() int {
	if !v.v.IsObject() {
		return 0
	}
	if v.readable() {
		got, _, how := v.rt.ReadProp(v.v, v.root, "length")
		v.keep()
		if how == vm.ReadMade && got.IsNumber() {
			return lenOf(got.Number())
		}
		if how == vm.ReadGetter {
			v.rt.LeaveFound()
		}
	}
	var g vm.EntryGuard
	_, ok := v.enterHost(true, &g)
	if !ok {
		return 0
	}
	defer g.Exit()
	n, err := v.rt.GetProp(v.v, v.rt.Intern("length"))
	if err != nil {
		g.Complete()
		return 0
	}
	f, err := toNumber(v.rt, n)
	g.Complete()
	if err != nil {
		return 0
	}
	return lenOf(f)
}

// lenOf is a length read as f.
func lenOf(f float64) int {
	if math.IsNaN(f) {
		return 0
	}
	return int(f)
}

// Keys returns an object's own enumerable string keys, in specification order.
func (v Value) Keys() []string {
	if !v.v.IsObject() {
		return nil
	}
	var g vm.EntryGuard
	_, ok := v.enterHost(true, &g)
	if !ok {
		return nil
	}
	defer g.Exit()
	atoms := v.rt.OwnKeys(v.v.Object())
	out := make([]string, len(atoms))
	for i, a := range atoms {
		out[i] = v.rt.AtomName(a)
	}
	g.Complete()
	return out
}

// Call invokes the value as a function with the given arguments.
//
// Arguments are converted with Encode's rules, so ordinary Go values may be
// passed directly.
func (v Value) Call(args ...any) (Value, error) {
	return v.CallWithThis(Value{v: vm.Undefined, rt: v.rt}, args...)
}

// CallWithThis invokes the value as a function with an explicit receiver.
func (v Value) CallWithThis(this Value, args ...any) (_ Value, err error) {
	var g vm.EntryGuard
	host, ok := v.enterHost(true, &g)
	if !ok {
		return Value{}, v.closedErr()
	}
	defer g.ExitTo(&err)
	if !v.rt.IsCallable(v.v) {
		g.Complete()
		return Value{}, fmt.Errorf("quickjs: %s is not a function", v.Kind())
	}
	if this.foreign(v.rt) {
		g.Complete()
		return Value{}, ErrForeignValue
	}
	if this.closed() {
		g.Complete()
		return Value{}, this.closedErr()
	}
	sc := v.rt.Heap().OpenHandleScope()
	v.rt.Heap().PinValue(v.v.HeapValue())
	v.rt.Heap().PinValue(this.v.HeapValue())
	for _, a := range args {
		enc, err := encodeValue(v.rt, a)
		if err != nil {
			v.rt.Heap().CloseHandleScope(sc)
			g.Complete()
			return Value{}, err
		}
		v.rt.Heap().PinValue(enc.HeapValue())
	}
	v.rt.ClearStop()
	v.rt.SayEntry(&g)
	res, err := v.rt.CallPinned(v.v, this.v, sc, 2)
	if host != nil && host.closed {
		// The function closed its Runtime, which stopped it.
		v.rt.ReleaseClosed()
		g.Complete()
		return Value{}, ErrClosed
	}
	if err != nil {
		if !v.rt.HeapClosed() {
			v.rt.Heap().CloseHandleScope(sc)
		}
		g.Complete()
		return Value{}, wrapThrown(v.rt, err)
	}
	out := v.give(res)
	if !v.rt.HeapClosed() {
		v.rt.Heap().CloseHandleScope(sc)
	}
	g.Complete()
	return out, nil
}

// CallContext is Call with cancellation, as EvalContext is Eval with it: the
// function stops when ctx is cancelled or its deadline passes, and the error
// then wraps ctx.Err(), so errors.Is(err, context.DeadlineExceeded) identifies
// a timeout. Called from inside a running script -- by a Go function the
// script called -- or while the jobs run -- by a function EnqueueJob or an
// AsyncWork was given, or a handler of the host's -- it is bounded by the
// script's context, or the jobs', as well; ctx stops this call alone, and the
// script, or the queue, goes on after it.
func (v Value) CallContext(ctx context.Context, args ...any) (Value, error) {
	return v.CallWithThisContext(ctx, Value{v: vm.Undefined, rt: v.rt}, args...)
}

// CallWithThisContext is CallWithThis with cancellation, as CallContext is
// Call with it.
func (v Value) CallWithThisContext(ctx context.Context, this Value, args ...any) (res Value, err error) {
	if v.rt == nil {
		return Value{}, ErrClosed
	}
	r, _ := v.rt.Host.(*Runtime)
	if r == nil || r.closed {
		return Value{}, ErrClosed
	}
	_, ctxL := r.enter(ctx)
	defer ctxL.leave(&err)
	res, err = v.CallWithThis(this, args...)
	var jsErr *Error
	if err != nil && !errors.As(err, &jsErr) &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return Value{}, fmt.Errorf("quickjs: execution interrupted: %w", err)
	}
	return res, err
}

// New invokes the value as a constructor.
func (v Value) New(args ...any) (_ Value, err error) {
	var g vm.EntryGuard
	host, ok := v.enterHost(true, &g)
	if !ok {
		return Value{}, v.closedErr()
	}
	defer g.ExitTo(&err)
	sc := v.rt.Heap().OpenHandleScope()
	v.rt.Heap().PinValue(v.v.HeapValue())
	for _, a := range args {
		enc, err := encodeValue(v.rt, a)
		if err != nil {
			v.rt.Heap().CloseHandleScope(sc)
			g.Complete()
			return Value{}, err
		}
		v.rt.Heap().PinValue(enc.HeapValue())
	}
	v.rt.ClearStop()
	res, err := v.rt.ConstructPinned(v.v, sc, 1)
	if host != nil && host.closed {
		// The constructor closed its Runtime, which stopped it.
		v.rt.ReleaseClosed()
		g.Complete()
		return Value{}, ErrClosed
	}
	if err != nil {
		if !v.rt.HeapClosed() {
			v.rt.Heap().CloseHandleScope(sc)
		}
		g.Complete()
		return Value{}, wrapThrown(v.rt, err)
	}
	out := v.give(res)
	if !v.rt.HeapClosed() {
		v.rt.Heap().CloseHandleScope(sc)
	}
	g.Complete()
	return out, nil
}

// Error is a JavaScript exception that reached Go.
//
// The thrown value is preserved rather than formatted, so a script that throws
// a custom object can have it inspected here.
type Error struct {
	value Value
	stack []vm.StackEntry
	// thrown is the exception as the engine threw it, which a Go function
	// returning the error throws on unchanged.
	thrown *vm.Thrown
}

// wrapThrown is an error from the engine as the API reports it: an exception
// is an *Error, whose thrown value it holds for the host (wrapValue). It runs
// none of the script's code.
func wrapThrown(rt *vm.Runtime, err error) error {
	if err == nil {
		return nil // before thrown, which As has on Go's heap
	}
	// The engine wraps no exception, and what stopped a script may be an error of the host's,
	// which is not asked for one.
	if thrown, ok := err.(*vm.Thrown); ok {
		v := Value{v: thrown.Value, root: rt.NewThrownRoot(thrown.Value), rt: rt}
		return &Error{value: v, stack: thrown.Stack(), thrown: thrown}
	}
	return err
}

// heldThrown is err, from the engine, for the host to keep where its text is to
// stay as it is: an exception, however deep in err, is held as wrapThrown holds
// it, and errors.As finds the *Error.
func heldThrown(rt *vm.Runtime, err error) error {
	if err == nil {
		return nil
	}
	var thrown *vm.Thrown
	if !errors.As(err, &thrown) {
		return err
	}
	held := wrapThrown(rt, thrown) // first: until then nothing holds what was thrown
	return &thrownWithText{text: err.Error(), err: held}
}

// thrownWithText is an *Error under a text of its own.
type thrownWithText struct {
	text string
	err  error
}

func (e *thrownWithText) Error() string { return e.text }
func (e *thrownWithText) Unwrap() error { return e.err }

// Error is the thrown value as a string, as Value's String has it. Of an
// error object it is the error's name and message also once a panic has
// broken the runtime (ErrInternal) or its context has stopped it, where
// they are data properties: a Go function may panic with the *Error of a
// call it made, and a host report it. So it is once the runtime is closed or
// the thrown value released, of a string and a BigInt as well.
func (e *Error) Error() string {
	v := e.value
	refused := v.refused()
	if refused {
		if c := e.ended(); c != nil && c.HasText {
			return c.Text
		}
	}
	if rt := v.rt; rt != nil && !v.gone() {
		rt.BeginUse()
		s, ok := rt.StoppedErrorText(v.v)
		rt.EndUseNow()
		v.keep()
		if ok {
			return s
		}
	}
	if refused {
		return "<" + v.Kind().String() + ">" // it has no text but what a script would give it
	}
	return v.String()
}

// ended is what e answers with once its value cannot be read any more, nil before and
// where nothing is known.
func (e *Error) ended() *heap.ClosedError {
	v := e.value
	if c := v.root.Closed(); c != nil || !v.refused() || v.gone() {
		return c
	}
	// The runtime was closed by its script, or broken, and its heap is there yet.
	v.rt.BeginUse()
	c := v.rt.ClosedThrown(v.root, v.v)
	v.rt.EndUseNow()
	v.keep()
	return c
}

// Value returns the thrown value, which is as any other: once the runtime is
// closed its String is "<closed>", where e still has the text.
func (e *Error) Value() Value { return e.value }

// Unwrap returns the Go error the exception was made from: what a Go function
// the script called returned, which the script threw on -- uncaught, or
// caught and rethrown as the same object. errors.Is and errors.As reach it
// through the *Error. It is nil for an exception the script made itself.
func (e *Error) Unwrap() error {
	if e.thrown == nil {
		return nil
	}
	return e.thrown.Cause() // gcroot: the host's own error, of which e keeps the object
}

// Stack renders the JavaScript stack trace at the point of the throw.
//
// A thrown Error carries its own trace, written when it was built, so that is
// what is reported for one; anything else thrown gets the frames recorded at
// the throw.
func (e *Error) Stack() string {
	if len(e.stack) == 0 {
		if c := e.ended(); c != nil {
			if c.Stack != nil {
				if text := c.Stack(); text != "" {
					return text
				}
			}
		} else if text := e.ownStack(); text != "" {
			return text
		}
	}
	var sb strings.Builder
	sb.WriteString(e.Error())
	for _, f := range e.stack {
		name := f.Function
		if name == "" {
			name = "<anonymous>"
		}
		fmt.Fprintf(&sb, "\n    at %s", name)
		switch {
		case f.Source != "" && f.Column > 0:
			fmt.Fprintf(&sb, " (%s:%d:%d)", f.Source, f.Line, f.Column)
		case f.Source != "":
			fmt.Fprintf(&sb, " (%s:%d)", f.Source, f.Line)
		}
	}
	return sb.String()
}

// ownStack is the stack property of the value thrown, "" where it has none.
// It is read as Get would.
func (e *Error) ownStack() (text string) {
	rt := e.value.rt
	if rt == nil || e.value.refused() {
		return ""
	}
	g := rt.EnterEntry(true, nil)
	defer g.Exit()
	e.value.keep()
	if v, err := rt.GetProp(e.value.v, rt.Intern("stack")); err == nil && !v.IsUndefined() {
		text = wrapValue(rt, v).String()
	}
	g.Complete()
	return text
}

// SyntaxError reports source that failed to parse or compile, and where: the
// name the source was compiled under, and the line and column in it, which
// Position reports and the message ends with -- "(main.js:3:9)", or "(line 3,
// column 9)" for source with no name.
type SyntaxError struct {
	err          error
	msg          string
	file         string
	line, column int
}

// newSyntaxError is err, from the parser or the compiler, as source named
// file reports it: with its position placed as WithOffset places the source,
// lineOffset lines down and, on its first line, columnOffset columns in. eval
// code, and source that is only checked, has no name.
func newSyntaxError(err error, file string, lineOffset, columnOffset int) *SyntaxError {
	if file == "<eval>" || file == "<check>" {
		file = ""
	}
	e := &SyntaxError{err: err, msg: strings.TrimPrefix(err.Error(), "SyntaxError: "), file: file}
	var pe *parser.Error
	var ce *compiler.Error
	switch {
	case errors.As(err, &pe):
		e.msg, e.line, e.column = pe.Msg, pe.Line, pe.Col
		if e.line > 0 {
			if e.line == 1 && e.column > 0 {
				e.column += columnOffset
			}
			e.line += lineOffset
		}
	case errors.As(err, &ce):
		// The compiler's positions are placed in the file already.
		e.msg, e.line, e.column = ce.Msg, ce.Line, ce.Col
	}
	return e
}

func (e *SyntaxError) Error() string {
	var where string
	switch {
	case e.line <= 0:
		where = e.file
	case e.file != "" && e.column > 0:
		where = fmt.Sprintf("%s:%d:%d", e.file, e.line, e.column)
	case e.file != "":
		where = fmt.Sprintf("%s:%d", e.file, e.line)
	case e.column > 0:
		where = fmt.Sprintf("line %d, column %d", e.line, e.column)
	default:
		where = fmt.Sprintf("line %d", e.line)
	}
	if where == "" {
		return "quickjs: SyntaxError: " + e.msg
	}
	return "quickjs: SyntaxError: " + e.msg + " (" + where + ")"
}

func (e *SyntaxError) Unwrap() error { return e.err }

// Position reports where the source failed: the name it was compiled under --
// empty for code with none, as Eval's and eval's -- and the line and column,
// counting from 1 and placed as WithOffset placed the source. A line or column
// the compiler does not know is 0.
func (e *SyntaxError) Position() (file string, line, column int) {
	return e.file, e.line, e.column
}
