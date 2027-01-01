package vm

// What only the package's own tests ask of a runtime's heap and records.

// templateByID looks up a closureCode template by its RecordTemplate ID.
func (r *Runtime) templateByID(id uint32) *closureCode {
	if int(id) >= len(r.templateTable) || r.templateTable[id] == nil {
		return nil
	}
	return r.templateTable[id].closureCode
}

// codeByID looks up a regCode by its RecordCode ID.
func (r *Runtime) codeByID(id uint32) *regCode {
	if int(id) >= len(r.codeTable) || r.codeTable[id] == nil {
		return nil
	}
	return r.codeTable[id].w.Value()
}

// realmByID looks up a Realm by its RecordRealm ID.
func (r *Runtime) realmByID(id uint32) *Realm {
	if int(id) >= len(r.realmTable) {
		return nil
	}
	return r.realmTable[id]
}

// moduleByID looks up a Module by its RecordModule ID.
func (r *Runtime) moduleByID(id uint32) *Module {
	if int(id) >= len(r.moduleTable) {
		return nil
	}
	return r.moduleTable[id]
}

func (r *Runtime) bigIntDigits(b BigInt) int {
	_, w := r.bigIntParts(b)
	return len(w)
}

func (r *Runtime) bigIntNegative(b BigInt) bool {
	neg, _ := r.bigIntParts(b)
	return neg
}

// AbnormalClosed reports whether a panic or runtime.Goexit unwound a call into
// the runtime (Unwound).
func (r *Runtime) AbnormalClosed() bool { return r.unwound != nil }

func (r *Runtime) recWordOf(o Object) (b uint64, vals []Value, ok bool) {
	ref, _ := r.recordRefOf(o)
	if !r.isRecordWordRef(ref) {
		return 0, nil, false
	}
	return r.heap.RecordWordHeader(ref).Mask, r.recordWordVals(ref), true
}

func (r *Runtime) recordGet(o Object, i uint32) (Value, bool) {
	return r.recGet(o, i)
}

func substringBounds(b string, i, u, start, end int) (from, to int, ascii, ok bool) {
	if end-u > 8 {
		return substringFar(b, i, u, start, end)
	}
	return substringNear(b, i, u, start, end)
}

func (r *Runtime) truthy(v Value) bool {
	return r.isTruthFast(v)
}
