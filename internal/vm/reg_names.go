package vm

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// regUpvalCheck is get_upval_check, set_upval_check.
func (r *Runtime) regUpvalCheck(f *frame, w bytecode.RInstr, regs *[1 << 16]Value) error {
	cl, up := f.cl, r.captures(f.callee)
	// As get_upvalue_check and set_upvalue_check: the dead zone
	// outranks constness.
	i := w.BC()
	u := cl.fn.Upvalues[i]
	if r.getUpval(up[i]).IsUninitialized() {
		return r.throwReferenceError("cannot access %q before initialization", u.Name)
	}
	if w.Op() == bytecode.RGetUpvalCheck {
		regs[w.A()] = r.getUpval(up[i])
		return nil
	}
	if !u.Mutable {
		return r.throwTypeError("assignment to constant variable %q", u.Name)
	}
	r.storeUpval(up[i], regs[w.A()])
	return nil
}
