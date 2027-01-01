package vm

// apply runs toJSON and then the replacer on one value, in that order.
func (e *jsonEncoder) apply(holder Value, key Atom, v Value) (Value, error) {
	// A BigInt has a toJSON hook like an object does, which is the only way to
	// serialize one at all: without it there is no JSON form and the attempt
	// is an error. A string, like a number or a boolean, is not asked
	// (SerializeJSONProperty): a String.prototype.toJSON is never called.
	e.met = 0
	asks := v.IsBigInt()
	if v.IsObject() {
		if l := e.rt.lacksToJSON(v.Object()); l == nil {
			asks = true
		} else if !e.hasFn {
			e.met, e.metLayout = v.Object(), l
		}
	}
	if asks {
		tj, err := e.rt.getValueProp(v, atomToJSON)
		if err != nil {
			return Undefined, err
		}
		if e.rt.isCallable(tj) {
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
