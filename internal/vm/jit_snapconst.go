//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The constants' and the captured bindings' family of a snapshot's derived
// methods (jit_snapderive.go): RawMath, of the code alone; StringCell,
// StringContent and BigIntCell,
// the constants the program reads, of the closure's constants, which do
// not change once made (closureCode's consts); and UpvalueTyped, the typed
// array a captured binding holds, of what each binding held when the
// gather copied it. The feedback on the spot answers of the same, live.

// jitBigConstInfo holds the pre-decoded 64-bit value and kind of a
// HeapBigInt constant for background snapshot derivation.
type jitBigConstInfo struct {
	bits uint64
	kind int
}

// jitConstSrc is what a constant's answers are derived from: the program,
// its register code and the closure's constants, made once and never
// written (closureCode's consts, whose slice the closure's code made at
// its first run replaces, not changes, as it grows: regExtend).
type jitConstSrc struct {
	p      *ir.Program
	rc     *bytecode.RegCode
	consts []Value
	r      *Runtime
	strs   map[String]string
	bigs   map[BigInt]jitBigConstInfo
	ok     bool
	// templates are the objects of the closure's tagged templates, all made
	// (templateObjects).
	templates *[]Object
}

// constSrc is f's, live.
func (f *jitRegFeedback) constSrc() jitConstSrc {
	c := jitConstSrc{p: f.p, rc: f.rc, r: f.fb.r}
	if cl := f.fb.cl; cl != nil {
		c.consts, c.ok = cl.consts, true
		c.templates = f.fb.r.templateObjects(cl)
	}
	return c
}

// allocCell returns a fresh Value cell owned by k, carved from slabs of 16
// to avoid per-constant heap allocations while keeping each cell distinct
// from the closure's constant slice.
func (k *jitFeedback) allocCell(v Value) *Value {
	if len(k.cellSlab) == cap(k.cellSlab) {
		k.cellSlab = make([]Value, 0, 16)
	}
	k.cellSlab = append(k.cellSlab, v)
	cell := &k.cellSlab[len(k.cellSlab)-1]
	k.cells = append(k.cells, cell)
	return cell
}

// constant is the constant of op the program's instruction pc reads, as
// the register instruction it is lowered of loads it.
func (c *jitConstSrc) constant(pc int, op ir.Op) (Value, bool) {
	if pc < 0 || pc >= len(c.p.Code) || int(c.p.Origin[pc]) >= len(c.rc.Code) || c.p.Code[pc].Op != op || !c.ok {
		return Value(0), false
	}
	w := c.rc.Code[c.p.Origin[pc]]
	if w.Op() == bytecode.RLoadEmpty {
		return Str(emptyString), op == ir.StringConst
	}
	k := c.p.Code[pc].Key
	if w.Op() != bytecode.RLoadConst && w.Op() != bytecode.RSwitch && w.Op() != bytecode.RNewArrayK || int(k) >= len(c.consts) {
		return Value(0), false
	}
	v := c.consts[k]
	if op == ir.StringConst && !v.IsString() || op == ir.BigIntConst && !v.IsBigInt() {
		return Value(0), false
	}
	return v, true
}

// jitStringCellOf is StringCell's answer at pc of c, a string's or a
// tagged template's object's, the cell appended to
// k's, the feedback that keeps what the code holds.
func jitStringCellOf(c *jitConstSrc, pc int, k *jitFeedback) (cell uintptr, word uint64, ok bool) {
	if pc >= 0 && pc < len(c.p.Code) && c.p.Code[pc].Op == ir.TemplateObject {
		i := int(c.p.Code[pc].Key)
		if c.templates == nil || i >= len(*c.templates) {
			return 0, 0, false
		}
		v := Obj((*c.templates)[i])
		return uintptr(unsafe.Pointer(k.allocCell(v))), uint64(v), true
	}
	v, ok := c.constant(pc, ir.StringConst)
	if !ok {
		return 0, 0, false
	}
	return uintptr(unsafe.Pointer(k.allocCell(v))), uint64(v), true
}

// jitStringContentOf is StringContent's answer at pc of c.
func jitStringContentOf(c *jitConstSrc, pc int) (string, bool) {
	v, ok := c.constant(pc, ir.StringConst)
	if !ok {
		return "", false
	}
	s := v.String()
	if s == emptyString {
		return "", true
	}
	if c.r != nil {
		if c.r.heap.Header(heap.Ref(s)).Kind != heap.KindConsString {
			return c.r.strGo(s), true
		}
		return "", false
	}
	str, ok := c.strs[s]
	return str, ok
}

// jitBigIntCellOf is BigIntCell's answer at pc of c, the cell appended to
// k's.
func jitBigIntCellOf(c *jitConstSrc, pc int, k *jitFeedback) (uintptr, uint64, int, bool) {
	v, ok := c.constant(pc, ir.BigIntConst)
	if !ok {
		return 0, 0, ssa.BigConstHeap, false
	}
	cell := k.allocCell(v)
	if cell.isShortBig() {
		return uintptr(unsafe.Pointer(cell)), uint64(cell.int64Big()), ssa.BigConstInt64, true
	}
	if cell.isHeapBig() {
		if c.r != nil {
			if i, ok := c.r.bigInt64Val(*cell); ok {
				return uintptr(unsafe.Pointer(cell)), uint64(i), ssa.BigConstInt64, true
			}
			if u, ok := c.r.bigUint64Val(*cell); ok {
				return uintptr(unsafe.Pointer(cell)), u, ssa.BigConstUint64, true
			}
		} else if info, ok := c.bigs[cell.heapBigInt()]; ok {
			return uintptr(unsafe.Pointer(cell)), info.bits, info.kind, true
		}
	}
	return uintptr(unsafe.Pointer(cell)), 0, ssa.BigConstHeap, true
}

// jitUpvalueReadAt is the captured binding the program's instruction pc
// of p reads, UpvalueTyped's question, or false.
func jitUpvalueReadAt(p *ir.Program, pc int) (int, bool) {
	if pc < 0 || pc >= len(p.Code) || p.Code[pc].Op != ir.UpvalueRead {
		return 0, false
	}
	return int(p.Code[pc].Key), true
}

// jitUpvalueKind is the kind of the typed array the captured binding k of
// callee, or, of 0, of a function of cl, holds now (jitCaptures), or false.
func (r *Runtime) jitUpvalueKind(cl *closure, callee Object, k int) (uint8, bool) {
	caps := r.jitCaptures(cl, callee)
	if k >= len(caps) || caps[k] == 0 {
		return 0, false
	}
	v := r.getUpval(caps[k])
	if !r.jitTypedArray(v) {
		return 0, false
	}
	return r.jitTypedKind(true, v), true
}

// jitConstData is a snapshot's copy of what the family's answers are made
// of: the closure's constants (their slice, which is never written), and
// the kind of the typed array each captured binding held, plus one, 0 for
// none.
type jitConstData struct {
	gathered bool
	consts   []Value
	strs     map[String]string
	bigs     map[BigInt]jitBigConstInfo
	ok       bool
	upvalues []uint8
	// templates are the closure's tagged templates' objects.
	templates *[]Object
}

func init() {
	jitSnapDerived |= 1<<snapStringCell | 1<<snapStringContent | 1<<snapBigIntCell | 1<<snapUpvalueTyped | 1<<snapRawMath
	jitSnapFuncGatherers = append(jitSnapFuncGatherers, gatherConst)
	jitSnapDerivers[jitDeriveCopies] = append(jitSnapDerivers[jitDeriveCopies], deriveConst)
}

// gatherConst copies, for s, the snapshot of fb, the closure's constants'
// slice and what its captured bindings hold: of the closure, not the
// program.
func gatherConst(s *jitSnapshot, fb *jitRegFeedback) {
	d := &s.d.consts
	*d = jitConstData{gathered: true}
	cl := fb.fb.cl
	if cl == nil {
		return
	}
	r := fb.fb.r
	d.consts, d.ok = cl.consts, true
	for _, v := range cl.consts {
		if v.IsString() {
			str := v.String()
			if str != emptyString && r.heap.Header(heap.Ref(str)).Kind != heap.KindConsString {
				if d.strs == nil {
					d.strs = map[String]string{}
				}
				if _, ok := d.strs[str]; !ok {
					d.strs[str] = r.strGo(str)
				}
			}
		} else if v.isHeapBig() {
			b := v.heapBigInt()
			if _, ok := d.bigs[b]; !ok {
				if i, ok := r.bigInt64Val(v); ok {
					if d.bigs == nil {
						d.bigs = map[BigInt]jitBigConstInfo{}
					}
					d.bigs[b] = jitBigConstInfo{bits: uint64(i), kind: ssa.BigConstInt64}
				} else if u, ok := r.bigUint64Val(v); ok {
					if d.bigs == nil {
						d.bigs = map[BigInt]jitBigConstInfo{}
					}
					d.bigs[b] = jitBigConstInfo{bits: u, kind: ssa.BigConstUint64}
				}
			}
		}
	}
	d.templates = fb.fb.r.templateObjects(cl)
	for k := range cl.fn.Upvalues {
		if kind, ok := r.jitUpvalueKind(cl, fb.fb.callee, k); ok {
			if d.upvalues == nil {
				d.upvalues = make([]uint8, len(cl.fn.Upvalues))
			}
			d.upvalues[k] = kind + 1
		}
	}
}

// deriveConst puts s's answers of the family's methods, at every PC whose
// op asks each, derived from what its gather copied; the cells, appended
// to its sink.
func deriveConst(s *jitSnapshot) {
	d := &s.d.consts
	if !d.gathered {
		return
	}
	c := jitConstSrc{p: s.p, rc: s.rc, consts: d.consts, strs: d.strs, bigs: d.bigs, ok: d.ok, templates: d.templates}
	sink := s.sinkOf()
	for pc, op := range s.ops {
		asks := jitSnapAsks[op]
		if asks&(1<<snapStringCell) != 0 {
			before := s.begin(sink)
			r0, r1, r2 := jitStringCellOf(&c, pc, sink.keep())
			eff := s.endDerived(sink, before)
			if h := s.d.asked; h != nil {
				h(s, snapStringCell, int64(pc), r2, []any{r0, r1, r2})
			}
			if r2 || eff != 0 {
				s.a.StringCell.reserve(s, snapStringCell)
				s.a.StringCell.put(int64(pc), eff, r2, jitSnapAnsStringCell{r0: r0, r1: r1, r2: r2})
			}
		}
		if asks&(1<<snapStringContent) != 0 {
			r0, r1 := jitStringContentOf(&c, pc)
			if h := s.d.asked; h != nil {
				h(s, snapStringContent, int64(pc), r1, []any{r0, r1})
			}
			if r1 {
				s.a.StringContent.reserve(s, snapStringContent)
				s.a.StringContent.put(int64(pc), 0, r1, jitSnapAnsStringContent{r0: r0, r1: r1})
			}
		}
		if asks&(1<<snapBigIntCell) != 0 {
			before := s.begin(sink)
			r0, r1, r2, r3 := jitBigIntCellOf(&c, pc, sink.keep())
			eff := s.endDerived(sink, before)
			if h := s.d.asked; h != nil {
				h(s, snapBigIntCell, int64(pc), r3, []any{r0, r1, r2, r3})
			}
			if r3 || eff != 0 {
				s.a.BigIntCell.reserve(s, snapBigIntCell)
				s.a.BigIntCell.put(int64(pc), eff, r3, jitSnapAnsBigIntCell{r0: r0, r1: r1, r2: r2, r3: r3})
			}
		}
		if asks&(1<<snapRawMath) != 0 {
			r0, r1 := jitRawMathOf(s.rc, s.p, pc)
			if h := s.d.asked; h != nil {
				h(s, snapRawMath, int64(pc), r1, []any{r0, r1})
			}
			if r1 {
				s.a.RawMath.reserve(s, snapRawMath)
				s.a.RawMath.put(int64(pc), 0, r1, jitSnapAnsRawMath{r0: r0, r1: r1})
			}
		}
		if asks&(1<<snapUpvalueTyped) != 0 {
			var r0 uint8
			r1 := false
			if k, ok := jitUpvalueReadAt(s.p, pc); ok && k < len(d.upvalues) && d.upvalues[k] != 0 {
				r0, r1 = d.upvalues[k]-1, true
			}
			if h := s.d.asked; h != nil {
				h(s, snapUpvalueTyped, int64(pc), r1, []any{r0, r1})
			}
			if r1 {
				s.a.UpvalueTyped.reserve(s, snapUpvalueTyped)
				s.a.UpvalueTyped.put(int64(pc), 0, r1, jitSnapAnsUpvalueTyped{r0: r0, r1: r1})
			}
		}
	}
}
