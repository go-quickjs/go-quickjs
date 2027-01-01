package vm

import (
	"math"
	"testing"
	"unsafe"
)

// TestValueKinds verifies that every NaN-boxed Value constructor reports the
// expected JS language Kind.
func TestValueKinds(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	tests := []struct {
		v    Value
		want Kind
	}{
		{Float(1.5), KindNumber},
		{Float(0), KindNumber},
		{Float(math.Inf(1)), KindNumber},
		{Float(math.Inf(-1)), KindNumber},
		{Float(math.NaN()), KindNumber},
		{Int(42), KindNumber},
		{Undefined, KindUndefined},
		{Null, KindNull},
		{True, KindBool},
		{False, KindBool},
		{Str(r.newString("x")), KindString},
		{Sym(r.newSymbol("s", true)), KindSymbol},
		{shortBigConst(1), KindBigInt},
		{Obj(r.newObj(0, ClassObject)), KindObject},
		{uninitialized, KindUninitialized},
	}
	for _, tt := range tests {
		if got := tt.v.Kind(); got != tt.want {
			t.Errorf("Kind() = %v, want %v", got, tt.want)
		}
	}
}

// TestNaNNeverCollidesWithATag guards the invariant the whole NaN-boxed
// representation rests on. A negative quiet NaN has the same bit pattern as the
// tag space, so if Float failed to normalize it, a number would be
// misidentified as some other kind.
func TestNaNNeverCollidesWithATag(t *testing.T) {
	t.Parallel()
	candidates := []float64{
		math.NaN(),
		-math.NaN(),
		math.Float64frombits(0xFFF8000000000000), // tagBase
		math.Float64frombits(0xFFF8000000000001), // tagBase + 1
		math.Float64frombits(0xFFF8000000000007), // tagBase + 7
		math.Float64frombits(0xFFFFFFFFFFFFFFFF), // all ones
		math.Float64frombits(0x7FF8000000000000),
		0 / math.Inf(1) * math.Inf(1), // an arithmetic NaN
	}
	for _, f := range candidates {
		v := Float(f)
		if v.Kind() != KindNumber {
			t.Errorf("Float(%#x) has kind %v, want number",
				math.Float64bits(f), v.Kind())
		}
		if !v.IsNumber() {
			t.Errorf("Float(%#x).IsNumber() = false", math.Float64bits(f))
		}
		if f != f && !v.IsNaN() {
			t.Errorf("Float(NaN %#x).IsNaN() = false", math.Float64bits(f))
		}
	}
}

// TestEveryNonNumberTagIsDistinct verifies that every non-number Value tag
// decodes to a unique Kind without ambiguity.
func TestEveryNonNumberTagIsDistinct(t *testing.T) {
	t.Parallel()
	cases := []struct {
		k Kind
		v Value
	}{
		{KindUndefined, Undefined},
		{KindNull, Null},
		{KindBool, False},
		{KindString, Value(stringBits)},
		{KindSymbol, Value(symbolBits)},
		{KindBigInt, Value(heapBigBits)},
		{KindObject, Value(objectBits)},
		{KindUninitialized, uninitialized},
	}
	seen := map[Kind]bool{}
	for _, tc := range cases {
		got := tc.v.Kind()
		if got != tc.k {
			t.Errorf("tag for %v decoded as %v", tc.k, got)
		}
		if seen[got] {
			t.Errorf("duplicate tag for %v", got)
		}
		seen[got] = true
	}
}

// TestValueSizeIsEightBytes verifies that Value is the compact 8-byte
// pointer-free NaN-boxed representation required by the engine heap design.
func TestValueSizeIsEightBytes(t *testing.T) {
	t.Parallel()
	const want = 8
	if got := unsafe.Sizeof(Value(0)); got != want {
		t.Errorf("sizeof(Value) = %d, want %d", got, want)
	}
}

// TestBoolPayload verifies BoolValue extraction and canonical True/False
// constants.
func TestBoolPayload(t *testing.T) {
	t.Parallel()
	if !True.BoolValue() {
		t.Error("True.BoolValue() = false")
	}
	if False.BoolValue() {
		t.Error("False.BoolValue() = true")
	}
	if !Bool(true).StrictEquals(True) || !Bool(false).StrictEquals(False) {
		t.Error("Bool did not produce the shared constants")
	}
}

// TestTruthy verifies ToBoolean truthiness across all primitive and object
// value kinds.
func TestTruthy(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	tests := []struct {
		v    Value
		want bool
	}{
		{Float(1), true},
		{Float(0), false},
		{Float(math.Copysign(0, -1)), false}, // -0 is falsy
		{Float(math.NaN()), false},
		{Undefined, false},
		{Null, false},
		{True, true},
		{False, false},
		{Str(r.newString("")), false},
		{Str(r.newString("0")), true}, // a non-empty string is truthy
		{shortBigConst(0), false},
		{shortBigConst(1), true},
		{Obj(r.newObj(0, ClassObject)), true},
	}
	for _, tt := range tests {
		if got := r.Truthy(tt.v); got != tt.want {
			t.Errorf("Truthy(%v) = %v, want %v", tt.v.Kind(), got, tt.want)
		}
	}
}

// TestTypeOf verifies Runtime.TypeOf across every primitive kind, ordinary
// objects, and callable functions.
func TestTypeOf(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	fn := r.newObj(0, ClassFunction)
	r.objSetData(fn, &funcData{})

	tests := []struct {
		v    Value
		want string
	}{
		{Float(1), "number"},
		{Undefined, "undefined"},
		{Null, "object"}, // the famous mistake, preserved
		{True, "boolean"},
		{Str(r.newString("x")), "string"},
		{Sym(r.newSymbol("s", true)), "symbol"},
		{shortBigConst(1), "bigint"},
		{Obj(r.newObj(0, ClassObject)), "object"},
		{Obj(fn), "function"},
	}
	for _, tt := range tests {
		if got := r.TypeOf(tt.v); got != tt.want {
			t.Errorf("TypeOf() = %q, want %q", got, tt.want)
		}
	}
}

// TestStrictEquals verifies JavaScript === semantics across numbers, strings,
// symbols, objects, null, and undefined.
func TestStrictEquals(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	o := r.newObj(0, ClassObject)
	s := r.newSymbol("s", true)

	// NaN is not equal to itself, and +0 === -0.
	if r.StrictEquals(Float(math.NaN()), Float(math.NaN())) {
		t.Error("NaN === NaN should be false")
	}
	if !r.StrictEquals(Float(0), Float(math.Copysign(0, -1))) {
		t.Error("+0 === -0 should be true")
	}
	if !r.StrictEquals(Str(r.newString("ab")), Str(r.newString("ab"))) {
		t.Error("equal strings should be ===")
	}
	if r.StrictEquals(Str(r.newString("a")), Str(r.newString("b"))) {
		t.Error("different strings should not be ===")
	}
	if !r.StrictEquals(Obj(o), Obj(o)) {
		t.Error("an object should be === itself")
	}
	if r.StrictEquals(Obj(o), Obj(r.newObj(0, ClassObject))) {
		t.Error("distinct objects should not be ===")
	}
	if !r.StrictEquals(Sym(s), Sym(s)) {
		t.Error("a symbol should be === itself")
	}
	if r.StrictEquals(Sym(s), Sym(r.newSymbol("s", true))) {
		t.Error("symbols with the same description are still distinct")
	}
	// Different types are never strictly equal.
	if r.StrictEquals(Float(0), Str(r.newString("0"))) {
		t.Error("0 === \"0\" should be false")
	}
	if r.StrictEquals(Null, Undefined) {
		t.Error("null === undefined should be false")
	}
}

// TestSameValueAndSameValueZero verifies SameValueZero and SameValue (Object.is)
// handling of NaN and signed zeroes.
func TestSameValueAndSameValueZero(t *testing.T) {
	t.Parallel()
	nan, zero, negZero := Float(math.NaN()), Float(0), Float(math.Copysign(0, -1))

	// SameValueZero: NaN equals itself, +0 equals -0.
	if !nan.SameValueZero(nan) {
		t.Error("SameValueZero(NaN, NaN) should be true")
	}
	if !zero.SameValueZero(negZero) {
		t.Error("SameValueZero(+0, -0) should be true")
	}
	// SameValue (Object.is): NaN equals itself, +0 differs from -0.
	if !nan.SameValue(nan) {
		t.Error("SameValue(NaN, NaN) should be true")
	}
	if zero.SameValue(negZero) {
		t.Error("SameValue(+0, -0) should be false")
	}
}

// BenchmarkKindDispatch measures the cost of the kind check that every
// instruction in the interpreter performs.
func BenchmarkKindDispatch(b *testing.B) {
	r := newTestRuntime(b, Config{})
	defer r.Close()
	vals := []Value{
		Float(1.5), Undefined, Null, True,
		Str(r.newString("x")), Obj(r.newObj(0, ClassObject)),
	}
	b.ReportAllocs()
	var n int
	for b.Loop() {
		for _, v := range vals {
			n += int(v.Kind())
		}
	}
	if n == 0 {
		b.Fatal("optimized away")
	}
}

// BenchmarkFloatConstruction measures NaN-boxing float64 construction overhead.
func BenchmarkFloatConstruction(b *testing.B) {
	b.ReportAllocs()
	var v Value
	for b.Loop() {
		v = Float(3.14159)
	}
	if v.Kind() != KindNumber {
		b.Fatal("unexpected kind")
	}
}
