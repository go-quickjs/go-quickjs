package vm

// apply runs toJSON and then the replacer on one value, in that order.
func (e *jsonEncoder) apply(holder Value, key Atom, v Value) (Value, error) {
	// A BigInt has a toJSON hook like an object does, which is the only way to
	// serialize one at all: without it there is no JSON form and the attempt
	// is an error. A string, like a number or a boolean, is not asked
	// (SerializeJSONProperty): a String.prototype.toJSON is never called.
	if v.IsBigInt() || v.IsObject() && !e.rt.lacksToJSON(v.Object()) {
		tj, err := e.rt.getValueProp(v, atomToJSON)
		if err != nil {
			return Undefined, err
		}
		if isCallable(tj) {
			e.argv[0] = Str(e.rt.keyText(key))
			v, err = e.rt.callDirect(tj, v, e.argv[:1])
			if err != nil {
				return Undefined, err
			}
		}
	}
	if e.hasFn {
		e.argv[0], e.argv[1] = Str(e.rt.keyText(key)), v
		return e.rt.callDirect(e.replacer, holder, e.argv[:2])
	}
	return v, nil
}
