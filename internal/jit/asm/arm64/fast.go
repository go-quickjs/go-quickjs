package arm64

// Fused cold-stub emitters: each emits the words of a sequence of the
// assembler's calls with one check of the buffer's and the fixups' room,
// a label bound behind written at once. They take their fast path in
// Unpooled code (EmitCCElem also in pooled code where no pool falls due
// within it), where the room is, and fall back to the calls themselves
// elsewhere. A bound label past a branch's near reach, which Unpooled
// code does not have (the compile's estimate, archPastReach), is a fixup
// on the fast path where the calls would have made a far branch: Finish
// reports it out of range, and the function is compiled again with
// pools.

// emitAdrFast writes ADR dst, l into buf[bi] when Unpooled and bound within
// nearReach, else appends a fixAdrJump fixup. Caller verified cap(buf) and
// cap(fixups) have room and a.Unpooled && a.narrow == 0.
func (a *Asm) emitAdrFast(dst Reg, l Label, bi int) uint32 {
	w := uint32(0x10000000) | uint32(dst)
	if to := int(a.labels[l]); to >= 0 {
		if d := to - bi; d >= -nearReach {
			return w | (uint32(d)&(1<<19-1))<<5
		}
	}
	fi := len(a.fixups)
	a.fixups = a.fixups[:fi+1]
	a.fixups[fi] = fixup{int32(bi), int32(l), fixAdrJump}
	return w
}

// emitBFast writes B l into buf[bi] when Unpooled and bound within nearReach,
// else appends a fixB fixup.
func (a *Asm) emitBFast(l Label, bi int) uint32 {
	if to := int(a.labels[l]); to >= 0 {
		if d := to - bi; d >= -nearReach {
			return 0x14000000 | uint32(d)&(1<<26-1)
		}
	}
	fi := len(a.fixups)
	a.fixups = a.fixups[:fi+1]
	a.fixups[fi] = fixup{int32(bi), int32(l), fixB}
	return 0x14000000
}

// EmitStubLink emits AdrJump(lnk, back) followed by B(to).
func (a *Asm) EmitStubLink(lnk Reg, back, to Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && a.Branches == nil && cap(a.buf)-bi >= 2 && cap(a.fixups)-len(a.fixups) >= 2 {
		w0 := a.emitAdrFast(lnk, back, bi)
		w1 := a.emitBFast(to, bi+1)
		b := a.buf[:bi+2]
		b[bi], b[bi+1] = w0, w1
		a.buf = b
		return
	}
	a.AdrJump(lnk, back)
	a.B(to)
}

// EmitStubImm emits MOVZ dst, #imm, AdrJump(lnk, back), and B(to).
func (a *Asm) EmitStubImm(dst, lnk Reg, imm uint16, back, to Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && a.Branches == nil && cap(a.buf)-bi >= 3 && cap(a.fixups)-len(a.fixups) >= 2 {
		w0 := 0xD2800000 | uint32(imm)<<5 | uint32(dst)
		w1 := a.emitAdrFast(lnk, back, bi+1)
		w2 := a.emitBFast(to, bi+2)
		b := a.buf[:bi+3]
		b[bi], b[bi+1], b[bi+2] = w0, w1, w2
		a.buf = b
		return
	}
	a.Word(0xD2800000 | uint32(imm)<<5 | uint32(dst))
	a.AdrJump(lnk, back)
	a.B(to)
}

// EmitStubMiss emits MOVZ dst, #imm followed by B(to).
func (a *Asm) EmitStubMiss(dst Reg, imm uint16, to Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && a.Branches == nil && cap(a.buf)-bi >= 2 && cap(a.fixups)-len(a.fixups) >= 1 {
		w0 := 0xD2800000 | uint32(imm)<<5 | uint32(dst)
		w1 := a.emitBFast(to, bi+1)
		b := a.buf[:bi+2]
		b[bi], b[bi+1] = w0, w1
		a.buf = b
		return
	}
	a.Word(0xD2800000 | uint32(imm)<<5 | uint32(dst))
	a.B(to)
}

// EmitRoutine2 emits AdrJump(lnk, l1), AdrJump(r2, l2), and B(to).
func (a *Asm) EmitRoutine2(lnk, r2 Reg, l1, l2, to Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && a.Branches == nil && cap(a.buf)-bi >= 3 && cap(a.fixups)-len(a.fixups) >= 3 {
		w0 := a.emitAdrFast(lnk, l1, bi)
		w1 := a.emitAdrFast(r2, l2, bi+1)
		w2 := a.emitBFast(to, bi+2)
		b := a.buf[:bi+3]
		b[bi], b[bi+1], b[bi+2] = w0, w1, w2
		a.buf = b
		return
	}
	a.AdrJump(lnk, l1)
	a.AdrJump(r2, l2)
	a.B(to)
}

// EmitStubStoreAt emits AddImm(r0, r0, 8, true), Load(r6, r0, 0),
// Cmp(r4, r6, true), BCond(EQ, back), MovRR(r1, r4), AdrJump(lnk, back),
// and B(to).
func (a *Asm) EmitStubStoreAt(r0, r1, r4, r6, lnk Reg, back, to Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && a.Branches == nil && cap(a.buf)-bi >= 7 && cap(a.fixups)-len(a.fixups) >= 3 {
		w0 := uint32(0x91000000) | 8<<10 | uint32(r0)<<5 | uint32(r0)
		w1 := uint32(0xF9400000) | uint32(r0)<<5 | uint32(r6)
		w2 := uint32(0xEB00001F) | uint32(r6)<<16 | uint32(r4)<<5
		w3 := uint32(0x54000000) | uint32(EQ)
		if bto := int(a.labels[back]); bto >= 0 && bto-(bi+3) >= -nearReach {
			w3 |= (uint32(bto-(bi+3)) & (1<<19 - 1)) << 5
		} else {
			fi := len(a.fixups)
			a.fixups = a.fixups[:fi+1]
			a.fixups[fi] = fixup{int32(bi + 3), int32(back), fixCond}
		}
		w4 := uint32(0xAA0003E0) | uint32(r4)<<16 | uint32(r1)
		w5 := a.emitAdrFast(lnk, back, bi+5)
		w6 := a.emitBFast(to, bi+6)
		b := a.buf[:bi+7]
		b[bi], b[bi+1], b[bi+2], b[bi+3], b[bi+4], b[bi+5], b[bi+6] = w0, w1, w2, w3, w4, w5, w6
		a.buf = b
		return
	}
	a.AddImm(r0, r0, 8, true)
	a.Load(r6, r0, 0)
	a.Cmp(r4, r6, true)
	a.BCond(EQ, back)
	a.MovRR(r1, r4)
	a.AdrJump(lnk, back)
	a.B(to)
}

// EmitStoreNumPtr emits Store(base, off, num), Cbnz(wbf, marking, false),
// Store(base, off+8, ptr), and Bind(done) in a single capacity check for
// Unpooled code with a scaled 12-bit offset.
func (a *Asm) EmitStoreNumPtr(base, num, ptr, wbf Reg, off int32, marking, done Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && a.Branches == nil && off >= 0 && off+8 < 8*4096 && off&7 == 0 &&
		cap(a.buf)-bi >= 3 && cap(a.fixups)-len(a.fixups) >= 1 {
		uoff := uint32(off) >> 3
		w0 := uint32(0xF9000000) | uoff<<10 | uint32(base)<<5 | uint32(num)
		w1 := uint32(0x35000000) | uint32(wbf)
		if mto := int(a.labels[marking]); mto >= 0 && mto-(bi+1) >= -nearReach {
			w1 |= (uint32(mto-(bi+1)) & (1<<19 - 1)) << 5
		} else {
			fi := len(a.fixups)
			a.fixups = a.fixups[:fi+1]
			a.fixups[fi] = fixup{int32(bi + 1), int32(marking), fixCond}
		}
		w2 := uint32(0xF9000000) | (uoff+1)<<10 | uint32(base)<<5 | uint32(ptr)
		b := a.buf[:bi+3]
		b[bi], b[bi+1], b[bi+2] = w0, w1, w2
		a.buf = b
		if a.labels[done] >= 0 {
			panic("arm64: label bound twice")
		}
		a.labels[done] = int32(bi + 3)
		return
	}
	a.Store(base, off, num)
	a.Cbnz(wbf, marking, false)
	a.Store(base, off+8, ptr)
	a.Bind(done)
}

// EmitEntry emits what MovImm(ip, word), AdrJump(x1, pcLab), and B(load) do,
// word for word, resolving bound labels eagerly in a single capacity check for
// Unpooled code when word fits in 32 bits.
func (a *Asm) EmitEntry(ip, x1 Reg, word uint64, pcLab, load Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && a.Branches == nil && word < 1<<32 && cap(a.buf)-bi >= 4 && cap(a.fixups)-len(a.fixups) >= 2 {
		if word < 1<<16 {
			w0 := 0xD2800000 | uint32(word)<<5 | uint32(ip)
			w1 := a.emitAdrFast(x1, pcLab, bi+1)
			w2 := a.emitBFast(load, bi+2)
			b := a.buf[:bi+3]
			b[bi], b[bi+1], b[bi+2] = w0, w1, w2
			a.buf = b
			return
		}
		lo, hi := uint32(word)&0xFFFF, uint32(word>>16)
		if lo == 0 {
			w0 := 0xD2800000 | 1<<21 | hi<<5 | uint32(ip)
			w1 := a.emitAdrFast(x1, pcLab, bi+1)
			w2 := a.emitBFast(load, bi+2)
			b := a.buf[:bi+3]
			b[bi], b[bi+1], b[bi+2] = w0, w1, w2
			a.buf = b
			return
		}
		w0 := 0xD2800000 | lo<<5 | uint32(ip)
		w1 := 0xF2800000 | 1<<21 | hi<<5 | uint32(ip)
		w2 := a.emitAdrFast(x1, pcLab, bi+2)
		w3 := a.emitBFast(load, bi+3)
		b := a.buf[:bi+4]
		b[bi], b[bi+1], b[bi+2], b[bi+3] = w0, w1, w2, w3
		a.buf = b
		return
	}
	a.MovImm(ip, word)
	a.AdrJump(x1, pcLab)
	a.B(load)
}

// EmitCCElem emits Load(dst, ctx, ctxCC), Load(dst, dst, off), and (if at != 0)
// AddImm(dst, dst, int64(at), true) in a single capacity check when no pool
// falls due during the sequence, for scaled 12-bit offsets and at < 65536 (or
// shifted 12-bit at).
func (a *Asm) EmitCCElem(dst, ctx Reg, ctxCC, off int32, at uint64) {
	bi := len(a.buf)
	if bi+4 < a.limit && ctx != ZR && dst != ZR &&
		uint32(ctxCC)&^uint32(0x7FF8) == 0 && uint32(off)&^uint32(0x7FF8) == 0 &&
		cap(a.buf)-bi >= 4 {
		w0 := 0xF9400000 | uint32(ctxCC)<<7 | uint32(ctx)<<5 | uint32(dst)
		w1 := 0xF9400000 | uint32(off)<<7 | uint32(dst)<<5 | uint32(dst)
		if at == 0 {
			b := a.buf[:bi+2]
			b[bi], b[bi+1] = w0, w1
			a.buf = b
			return
		}
		if at < 4096 {
			w2 := 0x91000000 | uint32(at)<<10 | uint32(dst)<<5 | uint32(dst)
			b := a.buf[:bi+3]
			b[bi], b[bi+1], b[bi+2] = w0, w1, w2
			a.buf = b
			return
		}
		if at&0xFFF == 0 && at < 1<<24 {
			w2 := 0x91400000 | uint32(at>>12)<<10 | uint32(dst)<<5 | uint32(dst)
			b := a.buf[:bi+3]
			b[bi], b[bi+1], b[bi+2] = w0, w1, w2
			a.buf = b
			return
		}
		if at < 65536 {
			w2 := 0xD2800000 | uint32(at)<<5 | uint32(tmp)
			w3 := 0x8B000000 | uint32(tmp)<<16 | uint32(dst)<<5 | uint32(dst)
			b := a.buf[:bi+4]
			b[bi], b[bi+1], b[bi+2], b[bi+3] = w0, w1, w2, w3
			a.buf = b
			return
		}
	}
	a.Load(dst, ctx, ctxCC)
	a.Load(dst, dst, off)
	if at != 0 {
		a.AddImm(dst, dst, int64(at), true)
	}
}

// EmitLoader emits Load(tmp6, rgs, off), Cmp(tmp6, tag, true), BCond(HS, fail),
// LoadF(x, rgs, off), and B(next) in a single capacity check for Unpooled code
// with a scaled 12-bit offset.
func (a *Asm) EmitLoader(rgs, tmp6, tag Reg, x FReg, off int32, fail, next Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && a.Branches == nil && rgs != ZR && uint32(off)&^uint32(0x7FF8) == 0 &&
		cap(a.buf)-bi >= 5 && cap(a.fixups)-len(a.fixups) >= 2 {
		w0 := 0xF9400000 | uint32(off)<<7 | uint32(rgs)<<5 | uint32(tmp6)
		w1 := 0xEB00001F | uint32(tag)<<16 | uint32(tmp6)<<5
		w2 := uint32(0x54000000) | uint32(HS)
		if fto := int(a.labels[fail]); fto >= 0 && fto-(bi+2) >= -nearReach {
			w2 |= (uint32(fto-(bi+2)) & (1<<19 - 1)) << 5
		} else {
			fi := len(a.fixups)
			a.fixups = a.fixups[:fi+1]
			a.fixups[fi] = fixup{int32(bi + 2), int32(fail), fixCond}
		}
		w3 := 0xFD400000 | uint32(off)<<7 | uint32(rgs)<<5 | uint32(x)
		w4 := a.emitBFast(next, bi+4)
		b := a.buf[:bi+5]
		b[bi], b[bi+1], b[bi+2], b[bi+3], b[bi+4] = w0, w1, w2, w3, w4
		a.buf = b
		return
	}
	a.Load(tmp6, rgs, off)
	a.Cmp(tmp6, tag, true)
	a.BCond(HS, fail)
	a.LoadF(x, rgs, off)
	a.B(next)
}
