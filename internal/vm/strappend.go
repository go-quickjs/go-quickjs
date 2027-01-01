package vm

// A binding's appends to a string it alone holds: on the engine heap,
// concatenations bump-allocate 24-byte ConsString nodes or flat ASCII/UTF-8
// strings directly in Runtime.heap without Go heap allocations.

const (
	strAppendRopes  = 3
	strTailLongest  = 1024
	nativeAppendMax = 64
)

// strAppend is a + b at an addition the compiler marked, a and b strings.
func strAppend[_ any](r *Runtime, a, b String) (String, error) {
	return r.concat(a, b)
}

// strAppendOp is a + b at an append instruction (RAddAppend / RAppend).
func strAppendOp[_ any](r *Runtime, a, b Value) (Value, error) {
	if a.IsString() && b.IsString() {
		s, err := r.concat(a.String(), b.String())
		if err != nil {
			return Undefined, err
		}
		return Str(s), nil
	}
	return r.add(a, b)
}

// prependString is p + s where s is a binding being prepended to.
func (r *Runtime) prependString(p, s String) (String, error) {
	return r.concat(p, s)
}
