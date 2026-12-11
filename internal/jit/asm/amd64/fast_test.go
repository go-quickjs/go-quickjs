package amd64

import (
	"bytes"
	"testing"
)

// memW writes what mem1 writes of a 64-bit operation with no prefix, for
// every register, base and displacement's form.
func TestMemW(t *testing.T) {
	t.Parallel()
	for _, op := range []byte{0x8B, 0x8D, 0x63, 0x03, 0x89} {
		for reg := byte(0); reg < 16; reg++ {
			for base := Reg(0); base < 16; base++ {
				for _, disp := range []int32{0, 1, -1, 127, -128, 128, -129, 0x7FFFFFFF, -0x80000000, 4096} {
					var x, y Asm
					x.mem1(0, true, op, reg, base, disp, false)
					y.memW(op, reg, base, disp)
					if !bytes.Equal(x.buf, y.buf) {
						t.Fatalf("op %#x reg %d base %d disp %d: memW % x, mem1 % x", op, reg, base, disp, y.buf, x.buf)
					}
				}
			}
		}
	}
}

var testDisps = []int32{0, 1, -1, 127, -128, 128, -129, 0x7FFFFFFF, -0x80000000, 4096}

// idx1 writes what rexX, the opcode and modrmIdx emit, for every register,
// base, index (RSP is none), scale and displacement's form.
func TestIdx1(t *testing.T) {
	t.Parallel()
	for _, w := range []bool{false, true} {
		for reg := byte(0); reg < 16; reg++ {
			for base := Reg(0); base < 16; base++ {
				for index := Reg(0); index < 16; index++ {
					if index == RSP {
						continue
					}
					for _, scale := range []uint8{1, 2, 4, 8} {
						for _, disp := range testDisps {
							var x, y Asm
							x.rexX(w, reg, byte(index), byte(base))
							x.emit(0x8B)
							x.modrmIdx(reg, base, index, scale, disp)
							y.idx1(w, 0x8B, reg, base, index, scale, disp)
							if !bytes.Equal(x.buf, y.buf) {
								t.Fatalf("w %v reg %d base %d index %d scale %d disp %d: idx1 % x, general % x", w, reg, base, index, scale, disp, y.buf, x.buf)
							}
						}
					}
				}
			}
		}
	}
}

// memImm8, JmpMem and MovImm's 32-bit form write what the general
// encoders (rex, emit, modrmMem, imm32) write.
func TestImmForms(t *testing.T) {
	t.Parallel()
	for base := Reg(0); base < 16; base++ {
		for _, disp := range testDisps {
			for _, imm := range []byte{0, 1, 0x80, 0xFF} {
				var x, y Asm
				x.rex(true, 0, byte(base), false)
				x.emit(0x83)
				x.modrmMem(7, base, disp)
				x.emit(imm)
				y.memImm8(0x83, 7, base, disp, imm)
				if !bytes.Equal(x.buf, y.buf) {
					t.Fatalf("memImm8 base %d disp %d imm %d: % x, general % x", base, disp, imm, y.buf, x.buf)
				}
			}
			var x, y Asm
			x.rex(false, 0, byte(base), false)
			x.emit(0xFF)
			x.modrmMem(4, base, disp)
			y.JmpMem(base, disp)
			if !bytes.Equal(x.buf, y.buf) {
				t.Fatalf("JmpMem base %d disp %d: % x, general % x", base, disp, y.buf, x.buf)
			}
		}
		for _, v := range []uint64{0, 1, 0x7F, 0x80000000, 0xFFFFFFFF} {
			var x, y Asm
			x.rex(false, 0, byte(base), false)
			x.emit(0xB8 + byte(base)&7)
			x.imm32(int32(uint32(v)))
			y.MovImm(base, v)
			if !bytes.Equal(x.buf, y.buf) {
				t.Fatalf("MovImm %d, %#x: % x, general % x", base, v, y.buf, x.buf)
			}
		}
	}
}

func TestFusedStubs(t *testing.T) {
	t.Parallel()
	for _, off := range []int32{0, 8, 120, 127, 128, 256, 4096} {
		for _, imm := range []uint32{0, 1, 0x12345678, 0xFFFFFFFF} {
			var x, y Asm
			x.Sized, y.Sized = true, true
			x.MovImm(RCX, uint64(imm))
			x.JmpMem(RDI, off)
			y.EmitStubMiss(imm, off)
			if !bytes.Equal(x.buf, y.buf) {
				t.Fatalf("EmitStubMiss off=%d imm=%#x: got %x want %x", off, imm, y.buf, x.buf)
			}
		}
		// EmitStubLink, EmitStubImm, EmitRoutine2, EmitStoreNumPtr
		var x, y Asm
		x.Sized, y.Sized = true, true
		xl1, xl2 := x.NewLabel(), x.NewLabel()
		yl1, yl2 := y.NewLabel(), y.NewLabel()
		x.LeaLabel(R14, xl1)
		x.JmpMem(RDI, off)
		x.MovImm(RAX, 0x1234)
		x.LeaLabel(R14, xl1)
		x.JmpMem(RDI, off)
		x.LeaLabel(R14, xl1)
		x.LeaLabel(RAX, xl2)
		x.JmpMem(RDI, off)
		x.Store(R12, off, R9)
		x.Op(Test, R10, R10, false)
		x.Jcc(CondNE, xl1)
		x.Store(R12, off+8, R8)
		x.Bind(xl2)
		x.Lea(RAX, RAX, 8)
		x.CmpMem(R8, RAX, 0, true)
		x.Jcc(CondE, xl2)
		x.MovRR(RCX, R8)
		x.LeaLabel(R14, xl2)
		x.JmpMem(RDI, off)
		x.Lea(RAX, RAX, 8)
		x.CmpMem(R8, RAX, 0, true)
		x.Jcc(CondE, xl1)
		x.MovRR(RCX, R8)
		x.LeaLabel(R14, xl1)
		x.JmpMem(RDI, off)
		x.Bind(xl1)
		y.EmitStubLink(yl1, off)
		y.EmitStubImm(0x1234, yl1, off)
		y.EmitRoutine2(yl1, yl2, off)
		y.EmitStoreNumPtr(off, yl1, yl2)
		y.EmitStubStoreAt(yl2, off)
		y.EmitStubStoreAt(yl1, off)
		y.Bind(yl1)
		xb, err := x.Finish()
		if err != nil {
			t.Fatal(err)
		}
		yb, err := y.Finish()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(xb, yb) {
			t.Fatalf("fused off=%d:\ngot  %x\nwant %x", off, yb, xb)
		}
	}
	// Test EmitEntry across Sized/unsized, imm=0/nonzero, bound/unbound, short/near.
	for _, sized := range []bool{false, true} {
		for _, imm := range []uint32{0, 1, 0x12345678, 0xFFFFFFFF} {
			var x, y Asm
			x.Sized, y.Sized = sized, sized
			xpc, xnear, xfar, xunb := x.NewLabel(), x.NewLabel(), x.NewLabel(), x.NewLabel()
			ypc, ynear, yfar, yunb := y.NewLabel(), y.NewLabel(), y.NewLabel(), y.NewLabel()
			x.Bind(xfar)
			y.Bind(yfar)
			for range 160 {
				x.Ret()
				y.Ret()
			}
			x.Bind(xpc)
			x.Bind(xnear)
			y.Bind(ypc)
			y.Bind(ynear)
			for _, pair := range [][2]Label{{xpc, xnear}, {xpc, xfar}, {xpc, xunb}, {xunb, xunb}} {
				x.MovImm(RBX, uint64(imm))
				x.LeaLabel(RCX, pair[0])
				x.Jmp(pair[1])
			}
			for _, pair := range [][2]Label{{ypc, ynear}, {ypc, yfar}, {ypc, yunb}, {yunb, yunb}} {
				y.EmitEntry(imm, pair[0], pair[1])
			}
			x.Bind(xunb)
			y.Bind(yunb)
			xbBytes, err := x.Finish()
			if err != nil {
				t.Fatal(err)
			}
			ybBytes, err := y.Finish()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(xbBytes, ybBytes) {
				t.Fatalf("EmitEntry sized=%v imm=%#x:\ngot  %x\nwant %x", sized, imm, ybBytes, xbBytes)
			}
		}
	}
	// Test EmitLoader across Sized/unsized, low/high XMM, disp8/disp32, bound/unbound, ctxOff.
	for _, sized := range []bool{false, true} {
		for _, xr := range []XReg{4, 12} {
			for _, off := range []int32{0, 112, 128, 1024} {
				for _, ctxOff := range []int32{-1, 8, 256} {
					var x, y Asm
					x.Sized, y.Sized = sized, sized
					xfar, xnear, xunb := x.NewLabel(), x.NewLabel(), x.NewLabel()
					yfar, ynear, yunb := y.NewLabel(), y.NewLabel(), y.NewLabel()
					x.Bind(xfar)
					y.Bind(yfar)
					for range 160 {
						x.Ret()
						y.Ret()
					}
					x.Bind(xnear)
					y.Bind(ynear)
					for _, pair := range [][2]Label{{xnear, xnear}, {xfar, xfar}, {xunb, xunb}, {xnear, xunb}} {
						x.CmpMem(R10, R12, off, true)
						x.Jcc(CondBE, pair[0])
						x.LoadSD(xr, R12, off)
						if ctxOff >= 0 {
							x.JmpMem(RDI, ctxOff)
						} else {
							x.Jmp(pair[1])
						}
					}
					for _, pair := range [][2]Label{{ynear, ynear}, {yfar, yfar}, {yunb, yunb}, {ynear, yunb}} {
						y.EmitLoader(xr, off, pair[0], pair[1], ctxOff)
					}
					x.Bind(xunb)
					y.Bind(yunb)
					xbBytes, err := x.Finish()
					if err != nil {
						t.Fatal(err)
					}
					ybBytes, err := y.Finish()
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(xbBytes, ybBytes) {
						t.Fatalf("EmitLoader sized=%v x=%d off=%d ctxOff=%d:\ngot  %x\nwant %x", sized, xr, off, ctxOff, ybBytes, xbBytes)
					}
				}
			}
		}
	}
	// Test EmitArith across low/high XMM registers and all 4 scalar ops.
	for _, op := range []SSE{AddSD, SubSD, MulSD, DivSD} {
		for _, xa := range []XReg{4, 12} {
			for _, xb := range []XReg{5, 13} {
				for _, xc := range []XReg{1, 6, 14} {
					var x, y Asm
					x.SSEOp(MovAPD, 0, xb)
					x.SSEOp(op, 0, xc)
					x.SSEOp(MovAPD, xa, 0)
					y.EmitArith(op, xa, xb, xc)
					xbBytes, err := x.Finish()
					if err != nil {
						t.Fatal(err)
					}
					ybBytes, err := y.Finish()
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(xbBytes, ybBytes) {
						t.Fatalf("EmitArith(%v,%d,%d,%d):\ngot  %x\nwant %x", op, xa, xb, xc, ybBytes, xbBytes)
					}
				}
			}
		}
	}
}

// TestFusedStubsBound is TestFusedStubs' sequences to labels bound
// before them, near (a jcc's rel8) and past a rel8's reach, in Sized code,
// whose fused emitters write such a label's displacement at once, and in
// code whose jumps Finish sizes: the bytes of the calls they fuse.
func TestFusedStubsBound(t *testing.T) {
	t.Parallel()
	for _, sized := range []bool{false, true} {
		for _, pad := range []int{0, 100, 200} {
			for _, off := range []int32{8, 128} {
				var x, y Asm
				x.Sized, y.Sized = sized, sized
				xl1, xl2 := x.NewLabel(), x.NewLabel()
				yl1, yl2 := y.NewLabel(), y.NewLabel()
				x.Bind(xl1)
				y.Bind(yl1)
				for range pad {
					x.Ret()
					y.Ret()
				}
				x.Bind(xl2)
				y.Bind(yl2)
				for range pad {
					x.Ret()
					y.Ret()
				}
				x.LeaLabel(R14, xl1)
				x.JmpMem(RDI, off)
				x.MovImm(RAX, 0x1234)
				x.LeaLabel(R14, xl2)
				x.JmpMem(RDI, off)
				x.LeaLabel(R14, xl1)
				x.LeaLabel(RAX, xl2)
				x.JmpMem(RDI, off)
				for _, l := range []Label{xl2, xl1} {
					x.Lea(RAX, RAX, 8)
					x.CmpMem(R8, RAX, 0, true)
					x.Jcc(CondE, l)
					x.MovRR(RCX, R8)
					x.LeaLabel(R14, l)
					x.JmpMem(RDI, off)
				}
				y.EmitStubLink(yl1, off)
				y.EmitStubImm(0x1234, yl2, off)
				y.EmitRoutine2(yl1, yl2, off)
				y.EmitStubStoreAt(yl2, off)
				y.EmitStubStoreAt(yl1, off)
				xb, err := x.Finish()
				if err != nil {
					t.Fatal(err)
				}
				yb, err := y.Finish()
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(xb, yb) {
					t.Fatalf("sized=%v pad=%d off=%d:\ngot  %x\nwant %x", sized, pad, off, yb, xb)
				}
			}
		}
	}
}
