package arm64

import (
	"bytes"
	"math/bits"
	"math/rand"
	"testing"
)

func TestFastStubs(t *testing.T) {
	t.Parallel()
	const (
		x1  = Reg(1)
		x4  = Reg(4)
		x6  = Reg(6)
		x30 = Reg(30)
	)
	for _, unpooled := range []bool{true, false} {
		var x, y Asm
		x.Unpooled, y.Unpooled = unpooled, unpooled
		x.Reserve(256, 8, 16)
		y.Reserve(256, 8, 16)
		xl1, xl2, xl3 := x.NewLabel(), x.NewLabel(), x.NewLabel()
		yl1, yl2, yl3 := y.NewLabel(), y.NewLabel(), y.NewLabel()

		// Bind l1 behind, keep l2/l3 forward.
		x.Bind(xl1)
		x.Word(nop)
		y.Bind(yl1)
		y.Word(nop)

		// EmitStubLink (bound back, unbound to)
		x.AdrJump(x30, xl1)
		x.B(xl2)
		y.EmitStubLink(x30, yl1, yl2)

		// EmitStubImm (bound back, bound to)
		x.Word(0xD2800000 | uint32(0x123)<<5 | uint32(X0))
		x.AdrJump(x30, xl1)
		x.B(xl1)
		y.EmitStubImm(X0, x30, 0x123, yl1, yl1)

		// EmitStubMiss (unbound to)
		x.Word(0xD2800000 | uint32(0x456)<<5 | uint32(x1))
		x.B(xl3)
		y.EmitStubMiss(x1, 0x456, yl3)

		// EmitRoutine2 (bound l1, unbound l2, unbound to)
		x.AdrJump(x30, xl1)
		x.AdrJump(X0, xl2)
		x.B(xl3)
		y.EmitRoutine2(x30, X0, yl1, yl2, yl3)

		// EmitStubStoreAt (bound back, unbound to) and (unbound back, bound to)
		for _, pair := range [][2]Label{{xl1, xl2}, {xl2, xl1}} {
			x.AddImm(X0, X0, 8, true)
			x.Load(x6, X0, 0)
			x.Cmp(x4, x6, true)
			x.BCond(EQ, pair[0])
			x.MovRR(x1, x4)
			x.AdrJump(x30, pair[0])
			x.B(pair[1])
		}
		y.EmitStubStoreAt(X0, x1, x4, x6, x30, yl1, yl2)
		y.EmitStubStoreAt(X0, x1, x4, x6, x30, yl2, yl1)

		// EmitStoreNumPtr (unbound marking)
		xd, yd := x.NewLabel(), y.NewLabel()
		x.Store(X0, 48, x4)
		x.Cbnz(x6, xl3, false)
		x.Store(X0, 56, x1)
		x.Bind(xd)
		y.EmitStoreNumPtr(X0, x4, x1, x6, 48, yl3, yd)

		// EmitEntry across word < 65536, hi-only, 32-bit, and >32-bit, bound/unbound.
		const ip = Reg(19)
		for _, w := range []uint64{0, 1, 0x1234, 0x12340000, 0x12345678, 0x123456789ABC} {
			for _, pair := range [][2]Label{{xl1, xl1}, {xl1, xl2}, {xl2, xl3}} {
				x.MovImm(ip, w)
				x.AdrJump(x1, pair[0])
				x.B(pair[1])
			}
			for _, pair := range [][2]Label{{yl1, yl1}, {yl1, yl2}, {yl2, yl3}} {
				y.EmitEntry(ip, x1, w, pair[0], pair[1])
			}
		}

		// EmitCCElem across at=0, <4096, shifted 12-bit, <65536, >=65536.
		const ctx = Reg(25)
		for _, at := range []uint64{0, 8, 4088, 4096, 8192, 4104, 65528, 65536, 100000} {
			x.Load(x4, ctx, 48)
			x.Load(x4, x4, 16)
			if at != 0 {
				x.AddImm(x4, x4, int64(at), true)
			}
			y.EmitCCElem(x4, ctx, 48, 16, at)
		}

		// EmitLoader across scaled/unscaled offsets, bound/unbound labels.
		const (
			rgs = Reg(20)
			tag = Reg(24)
		)
		for _, off := range []int32{0, 112, 4096, 40000} {
			for _, pair := range [][2]Label{{xl1, xl1}, {xl1, xl2}, {xl2, xl3}} {
				x.Load(x6, rgs, off)
				x.Cmp(x6, tag, true)
				x.BCond(HS, pair[0])
				x.LoadF(FReg(5), rgs, off)
				x.B(pair[1])
			}
			for _, pair := range [][2]Label{{yl1, yl1}, {yl1, yl2}, {yl2, yl3}} {
				y.EmitLoader(rgs, x6, tag, FReg(5), off, pair[0], pair[1])
			}
		}

		x.Bind(xl2)
		x.Word(nop)
		x.Bind(xl3)
		x.Word(nop)
		y.Bind(yl2)
		y.Word(nop)
		y.Bind(yl3)
		y.Word(nop)

		xb, err := x.Finish()
		if err != nil {
			t.Fatalf("unpooled=%v x.Finish: %v", unpooled, err)
		}
		yb, err := y.Finish()
		if err != nil {
			t.Fatalf("unpooled=%v y.Finish: %v", unpooled, err)
		}
		if !bytes.Equal(xb, yb) {
			t.Fatalf("unpooled=%v mismatch:\ngot  %x\nwant %x", unpooled, yb, xb)
		}
	}
}

func logicalImmRef(v uint64, wide bool) (uint32, bool) {
	if !wide {
		v = uint64(uint32(v)) | v<<32
	}
	if v == 0 || v == ^uint64(0) {
		return 0, false
	}
	size := uint(64)
	for size > 2 {
		half := size / 2
		mask := uint64(1)<<half - 1
		if v&mask != v>>half&mask {
			break
		}
		size = half
	}
	mask := ^uint64(0)
	if size < 64 {
		mask = uint64(1)<<size - 1
	}
	e := v & mask
	ones := uint(bits.OnesCount64(e))
	run := uint64(1)<<ones - 1
	for r := uint(0); r < size; r++ {
		rot := e
		if r > 0 {
			rot = (e>>r | e<<(size-r)) & mask
		}
		if rot != run {
			continue
		}
		n := uint32(0)
		if size == 64 {
			n = 1
		}
		immr := uint32((size - r) % size)
		imms := uint32((^(size-1)<<1 | (ones - 1)) & 0x3F)
		return n<<12 | immr<<6 | imms, true
	}
	return 0, false
}

func TestLogicalImmExhaustive(t *testing.T) {
	t.Parallel()
	check := func(v uint64, wide bool) {
		got, gok := LogicalImm(v, wide)
		want, wok := logicalImmRef(v, wide)
		if gok != wok || got != want {
			t.Fatalf("LogicalImm(%#x, %v) = (%#x, %v), want (%#x, %v)", v, wide, got, gok, want, wok)
		}
	}
	// All 16-bit patterns and their negations/replications, plus every valid
	// arm64 bitmask immediate across all element sizes 2..64.
	for i := uint64(0); i < 65536; i++ {
		check(i, false)
		check(i, true)
		check(^i, false)
		check(^i, true)
	}
	for _, size := range []uint{2, 4, 8, 16, 32, 64} {
		mask := ^uint64(0) >> (64 - size)
		for ones := uint(1); ones < size; ones++ {
			run := uint64(1)<<ones - 1
			for r := uint(0); r < size; r++ {
				e := run
				if r > 0 {
					e = (run<<r | run>>(size-r)) & mask
				}
				var v uint64
				for shift := uint(0); shift < 64; shift += size {
					v |= e << shift
				}
				check(v, true)
				if size <= 32 {
					check(v, false)
				}
				check(v^1, true)
				check(v^1, false)
			}
		}
	}
	rng := rand.New(rand.NewSource(42))
	for range 50000 {
		v := rng.Uint64()
		check(v, true)
		check(v, false)
	}
}
