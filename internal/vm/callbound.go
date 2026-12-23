package vm

// callBound is callObject's call of a bound function: the bound arguments
// put before the ones given, the bound this in place of the one given, a
// level of Go recursion entered -- and the target then called the way
// callDirect calls, which runs a compiled function directly, rather than
// through callObject again. The arguments are put together on the
// runtime's argument stack, where a callee may not keep them, rather than
// in a list made for the call.
func (r *Runtime) callBound(fd *funcData, args []Value) (Value, error) {
	// Each bound function in a chain is a level of Go recursion with no
	// frame of its own, so it is counted, or a long enough chain would take
	// the call past the Go stack.
	if err := r.nest(); err != nil {
		return Undefined, err
	}
	x := fd.extra
	if len(x.rare.boundArgs) == 0 {
		v, err := r.callDirect(Obj(x.rare.boundTarget), x.rare.boundThis, args)
		r.unnest()
		return v, err
	}
	i := len(r.argStack)
	r.argStack = append(r.argStack, x.rare.boundArgs...)
	r.argStack = append(r.argStack, args...)
	n := len(r.argStack)
	v, err := r.callDirect(Obj(x.rare.boundTarget), x.rare.boundThis, r.argStack[i:n:n])
	clear(r.argStack[i:n])
	r.argStack = r.argStack[:i]
	r.unnest()
	return v, err
}

// constructBound is constructWithTarget of a bound function o, fd its data:
// the bound arguments put before the ones given, as callBound puts them, and
// the target constructed with, which is new.target too where o is. Neither's
// properties are read here: what the target's own construction reads is the
// first a script sees.
func (r *Runtime) constructBound(o *Object, fd *funcData, args []Value, newTarget Value) (Value, error) {
	if err := r.nest(); err != nil {
		return Undefined, err
	}
	x := fd.extra
	target := Obj(x.rare.boundTarget)
	if newTarget.IsObject() && newTarget.Object() == o {
		newTarget = target
	}
	if len(x.rare.boundArgs) == 0 {
		v, err := r.constructWithTarget(target, args, newTarget)
		r.unnest()
		return v, err
	}
	i := len(r.argStack)
	r.argStack = append(r.argStack, x.rare.boundArgs...)
	r.argStack = append(r.argStack, args...)
	n := len(r.argStack)
	v, err := r.constructWithTarget(target, r.argStack[i:n:n], newTarget)
	clear(r.argStack[i:n])
	r.argStack = r.argStack[:i]
	r.unnest()
	return v, err
}
