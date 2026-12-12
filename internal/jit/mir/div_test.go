package mir

import (
	"math"
	"math/bits"
	"testing"
)

func TestU32DivMagic(t *testing.T) {
	t.Parallel()
	divisors := []uint32{
		0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 15, 16, 17,
		100, 255, 256, 257, 1000, 65521, 65535, 65536, 65537,
		1000000007, 0x7ffffffe, 0x7fffffff, 0x80000000, 0x80000001, 0xfffffffe, 0xffffffff,
	}
	if _, _, ok := u32DivMagic(65521); !ok {
		t.Fatalf("expected u32DivMagic(65521) to succeed")
	}
	for _, d := range divisors {
		m, sh, ok := u32DivMagic(d)
		if d < 3 || d&(d-1) == 0 {
			if ok {
				t.Errorf("u32DivMagic(%d) = (%d, %d, true), want false", d, m, sh)
			}
			continue
		}
		if !ok {
			continue
		}
		if hi, _ := bits.Mul64(m, math.MaxUint32); hi != 0 {
			t.Fatalf("u32DivMagic(%d): m=%d overflows uint64 on MaxUint32", d, m)
		}
		xs := []uint32{
			0, 1, 2, d - 1, d, d + 1, 2*d - 1, 2 * d, 2*d + 1,
			0x7fffffff, 0x80000000, 0x80000001,
			math.MaxUint32 - d, math.MaxUint32 - d + 1, math.MaxUint32 - 1, math.MaxUint32,
		}
		for k := uint32(0); k < 256; k++ {
			xs = append(xs, k*d+d-1, math.MaxUint32-k)
		}
		for _, x := range xs {
			gotQ := uint32((uint64(x) * m) >> sh)
			wantQ := x / d
			if gotQ != wantQ {
				t.Fatalf("d=%d (m=%d, sh=%d) x=%d: got q=%d, want %d", d, m, sh, x, gotQ, wantQ)
			}
			gotR := x - gotQ*d
			wantR := x % d
			if gotR != wantR {
				t.Fatalf("d=%d (m=%d, sh=%d) x=%d: got r=%d, want %d", d, m, sh, x, gotR, wantR)
			}
		}
	}
}
