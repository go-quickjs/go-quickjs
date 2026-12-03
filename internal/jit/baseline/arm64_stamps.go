//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import (
	"sync"
	"sync/atomic"

	a64 "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// A stamped template's hot code is one of the compiler's own sequences
// (a seg method, of assembler calls alone) recorded once for the process
// and copied at each use, its operands added into the fields they change
// (asm/arm64's Stamp): the same words the calls emit, which
// TestStampsAsEmitted holds them to, without encoding them anew. A compile
// emits the sequence itself where its operands are past the stamp's forms,
// where its code has pools (Unpooled), and in a debugging run.

// stampSlot is a sequence's stamp, recorded at its first use, for the
// layout it was recorded with.
type stampSlot struct {
	mu  sync.Mutex
	rec atomic.Pointer[stampRec]
}

// stampRec is a stamp and the layout it was recorded with; s nil where
// the sequence could not be stamped.
type stampRec struct {
	l *Layout
	s *a64.Stamp
}

// stampOf is slot's stamp of seg, recorded with zero operands and n
// labels at its first use, or nil where none is to be used.
func (c *Compiler) stampOf(slot *stampSlot, seg func(*Compiler, []int64, []Label), nops, n int) *a64.Stamp {
	if !c.a.Unpooled || DebugX != 0 || c.noStamps {
		return nil
	}
	r := slot.rec.Load()
	if r == nil {
		r = c.recordStamp(slot, seg, nops, n)
	}
	if r.l != c.l {
		return nil
	}
	return r.s
}

// recordStamp records slot's stamp (stampOf).
func (c *Compiler) recordStamp(slot *stampSlot, seg func(*Compiler, []int64, []Label), nops, n int) *stampRec {
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if r := slot.rec.Load(); r != nil {
		return r
	}
	sc := &Compiler{l: c.l}
	s, err := a64.NewStamp(&sc.a, make([]int64, nops), n, func(ops []int64, labels []Label) { seg(sc, ops, labels) })
	r := &stampRec{l: c.l}
	if err == nil {
		r.s = s
	}
	slot.rec.Store(r)
	return r
}

// slotForm reports whether register r's slot is at an offset of the
// stamps' forms: its two words' within a scaled 12-bit offset.
func slotForm(r uint16) bool { return slotOff(r)+8 < 8*4096 }

// getPropStamp is getProp's own-property sequence (segGetPropOwn).
var getPropStamp stampSlot

// segGetPropOwn is get_prop's hot code for an own property, operands A,
// B and C, labels miss, proto, holder, marking and done: the object
// register B holds (object), the site's entry (icEntry), its shape
// compared and the slot's address (readSlot's own case), the value
// loaded and stored to A (storeValue).
func (c *Compiler) segGetPropOwn(ops []int64, labels []Label) {
	a := &c.a
	l := c.l
	A, B, C := uint16(ops[0]), uint16(ops[1]), int(ops[2])
	miss, proto, holder, marking, done := labels[0], labels[1], labels[2], labels[3], labels[4]
	c.object(B, miss)
	c.icEntry(C)
	c.shapeCmp(x4, x3, x1, l.CacheOwnShape)
	a.BCond(a64.NE, proto)
	a.Bind(holder)
	a.LoadS32(x4, x1, l.CacheIdx)
	c.valp(x4, x3, x4)
	a.Load(x5, x4, 0)
	a.Load(x4, x4, 8)
	c.storeNumPtrHot(A, marking, done)
}

// getPropOwn is getProp's own-property case, where site C's entry holds
// one and its operands are of the stamp's forms (segGetPropOwn), the
// stamp copied or the sequence emitted; it reports false where it is not.
func (c *Compiler) getPropOwn(A, B uint16, C int, miss Label) bool {
	l := c.l
	if c.t.ICKind != nil && c.t.ICKind(C) != ICOwn || !slotForm(A) || !slotForm(B) || int64(C)*int64(l.CacheSize) >= 4096 {
		return false
	}
	if c.t.SiteKey != nil && l.SharedSize != 0 {
		if _, mega := c.t.SiteKey(C); mega {
			return false
		}
	}
	a := &c.a
	proto, holder, marking, done := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	ops := [3]int64{int64(A), int64(B), int64(C)}
	labels := [5]Label{miss, proto, holder, marking, done}
	if s := c.stampOf(&getPropStamp, (*Compiler).segGetPropOwn, len(ops), len(labels)); s != nil {
		a.Stamp(s, ops[:], labels[:])
	} else {
		c.segGetPropOwn(ops[:], labels[:])
	}
	// readSlot's cold piece and storeNumPtr's stub, in their order.
	c.laterK(coldItem{f: ckRoutine2, l: labs(proto, holder, miss, c.protoRoutine())})
	c.cache.drop(A)
	c.stub(stub{kind: stubImm, at: int32(marking), back: int32(done), to: int32(c.slotStoreRoutine()), imm: uint64(slotOff(A) + 8)})
	return true
}
