package vm

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// reg_pattern.go's, from a spread call on, in a file of its own after the
// layout lock's pad CS (reg_pattern_s_layoutpad.go), so that what the
// files before it add moves none of it (docs/optimizing.md, "The layout
// lock").

// regCallSpread is call_spread.
func (r *Runtime) regCallSpread(f *frame, rc *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	base := int(w.A())
	callee, this, args := regs[base], regs[base+1], regs[base+2]
	var v Value
	var err error
	if w.X() == bytecode.RCallSpreadIterable {
		elems, dense := r.plainDenseElems(args) // gcroot: the array has them, in its register
		switch {
		case dense && r.meter == nil && w.C() == 0:
			v, err = r.callSpreadArgs(callee, this, args.Object(), elems) // elems: as callArgumentList
		case dense && r.meter == nil:
			// The constructor may write the array while it reads its
			// arguments: it is given a copy.
			v, err = r.construct(callee, slices.Clone(elems))
		default:
			list := r.newArrayFrom(nil)
			sc := r.heap.OpenHandleScope()
			r.heap.PinValue(Obj(list).HeapValue())
			r.heap.PinValue(callee.HeapValue())
			r.heap.PinValue(this.HeapValue())
			err = r.spreadInto(list, args)
			if err == nil {
				if w.C() == 1 {
					v, err = r.construct(callee, r.objElems(list)) // elems: no script has list
				} else {
					v, err = r.call(callee, this, r.objElems(list)) // elems: no script has list
				}
			}
			r.heap.CloseHandleScope(sc)
		}
	} else {
		var callArgs []Value // gcroot: the list has them, in its register
		if args.IsObject() {
			callArgs = r.objElems(args.Object())
		}
		if w.C() == 1 {
			v, err = r.construct(callee, callArgs) // elems: no script has the array made for the call
		} else {
			v, err = r.call(callee, this, callArgs) // elems: no script has the array made for the call
		}
	}
	if err != nil {
		return err
	}
	regs[w.B()] = v
	return nil
}

// regSetProtoOf is set_proto_of.
func (r *Runtime) regSetProtoOf(f *frame, rc *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	if a.IsObject() {
		switch {
		case b.IsObject():
			r.objSetProto(a.Object(), b.Object())
		case b.IsNull():
			r.objSetProto(a.Object(), 0)
		}
	}
	return nil
}
