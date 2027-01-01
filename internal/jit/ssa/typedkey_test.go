package ssa

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// A site is compiled for the one element type it has met, has a case in line for
// each of a few, and none where it has met more, or none native code makes
// (typedKey).
func TestTypedKey(t *testing.T) {
	t.Parallel()
	i8, i32, u8 := uint16(1)<<abi.ElemInt8, uint16(1)<<abi.ElemInt32, uint16(1)<<abi.ElemUint8
	f32, f64 := uint16(1)<<abi.ElemFloat32, uint16(1)<<abi.ElemFloat64
	f16, big := uint16(1)<<abi.ElemFloat16, uint16(1)<<abi.ElemBigInt64
	for _, tc := range []struct {
		met  uint16
		one  int32
		some uint16
	}{
		{0, -1, 0}, {i8, abi.ElemInt8, 0}, {f64, abi.ElemFloat64, 0}, {f16, -1, 0}, {big, -1, 0},
		{i8 | f32, -1, i8 | f32}, {i8 | f16, -1, i8}, {f64 | big, -1, f64}, {f16 | big, -1, 0},
		{i8 | f32 | f64 | i32, -1, i8 | f32 | f64 | i32},
		{i8 | f32 | f64 | i32 | f16, -1, i8 | f32 | f64 | i32},
		{i8 | f32 | f64 | i32 | u8, -1, 0}, {i8 | f32 | f64 | i32 | u8 | f16, -1, 0},
	} {
		v := &Value{Key: typedKey(tc.met)}
		if one, some := TypedKindOf(v), TypedKindsOf(v); one != tc.one || some != tc.some {
			t.Errorf("met %#x: compiled for type %d, cases of %#x; want %d, %#x", tc.met, one, some, tc.one, tc.some)
		}
		if half := tc.met&f16 != 0; TypedHalf(v) != half {
			t.Errorf("met %#x: Float16Arrays: %v, want %v", tc.met, !half, half)
		}
		if many := tc.met&^f16 == i8|f32|f64|i32|u8; TypedMany(v) != many {
			t.Errorf("met %#x: more types than it has cases of: %v, want %v", tc.met, !many, many)
		}
	}
}
