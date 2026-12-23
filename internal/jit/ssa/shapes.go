package ssa

// Shapes known.
//
// A property operation of one shape its site knows (Const.Bits) -- with no
// cases or holders of its own, no search of the object's table or of the
// megamorphic cache past it, and no addition -- exits unless its object is
// of that shape: past it, the object is, until something changes a shape.
// Native code changes one only where a write adds a property -- along its
// cache's addition, or a megamorphic one's entry's; Go changes
// them in a call of Go that writes or deletes properties, or runs code (a
// call, a step of a generator, a leaf), not in one that only computes,
// reads or makes something new (shapeSafeGo, by what goCalls says of each);
// a loop's poll, which mir makes at a back edge, runs no script. A search
// of an object's chain, or a read by a key, may give an object a layout of
// its own with the same keys at the same places (LayoutsOwn): it is still
// what the check found, and the one operation that asks more of the layout
// than where a key is, an addition, which names the layout to come, is
// never taken for checked (checksShape): native code compares the object's
// at each (mir's addAlong). An operation of the same shape on
// the same object as one before it, with nothing between them that may
// change that shape, checks nothing (Value's Known): knownFacts
// (facts.go) finds them across the function's blocks. Which object is a
// value's: two values that may be the same object are each checked once.

// checksShape reports whether v exits unless its object is of the shape it
// names, and does nothing else with the shape.
func checksShape(v *Value) bool {
	switch v.Op {
	case OpPropRead, OpPropCell, OpPropWrite:
	default:
		return false
	}
	// A megamorphic write's result is whether it stored (Bool): one that
	// did not, Go stores on a branch of its own, without an exit.
	if v.Const.Bits == 0 || v.Upvalue || v.Global || len(v.Args) == 0 || v.Op == OpPropWrite && v.Type == Bool {
		return false
	}
	if ic := v.IC; ic != nil && (ic.Holders != nil || len(ic.Cases) != 0 || ic.Add != nil || len(ic.Adds) != 0 || ic.Mega || ic.Scan || ic.Try) {
		return false
	}
	return true
}

// readsHolders reports whether v is a read of a property its object's
// prototypes answered (Holders), of one shape and with no other case: it
// exits unless its object is of the shape it names and each holder of the
// shape the read names for it, and then reads the last holder's table at
// Index.
func readsHolders(v *Value) bool {
	if v.Op != OpPropRead && v.Op != OpPropCell || v.Const.Bits == 0 || v.Upvalue || v.Global || len(v.Args) == 0 {
		return false
	}
	ic := v.IC
	return ic != nil && ic.Holders != nil && ic.Holders.Holders[0].Object != 0 && len(ic.Cases) == 0 && ic.Add == nil &&
		len(ic.Adds) == 0 && !ic.Mega && !ic.Scan && !ic.Try
}

// At is the i'th holder of the chain, and whether it has one: Holders' up
// to the first of none, then More, as List lists them.
func (h *HolderChain) At(i int) (Holder, bool) {
	if i < len(h.Holders) {
		return h.Holders[i], h.Holders[i].Object != 0
	}
	if j := i - len(h.Holders); j < len(h.More) {
		return h.More[j], true
	}
	return Holder{}, false
}

// pushOrPop reports whether v is an inlined Array.prototype.push or pop call
// (not generic, no Go op): it mutates only dense array elements and length,
// never any object's shape or named properties.
func pushOrPop(v *Value) bool {
	if v.Op != OpCall {
		return false
	}
	sites := v.Calls()
	if len(sites) == 0 {
		return false
	}
	for _, s := range sites {
		if s.Go != 0 || !(s.Push || s.Pop) || s.Generic {
			return false
		}
	}
	return true
}

// changesShapes reports whether v may change any object's shape.
func changesShapes(v *Value) bool {
	switch v.Op {
	case OpPropWrite:
		return v.IC != nil && (v.IC.Add != nil || len(v.IC.Adds) != 0)
	case OpCall:
		if pushOrPop(v) {
			return false
		}
		sites := v.Calls()
		if len(sites) == 0 {
			return true
		}
		for _, s := range sites {
			if !shapeSafeGo(s.Go) {
				return true
			}
		}
	}
	return false
}

// shapeSafeGo reports whether a call of Go of op changes no layout but to
// give an object its own (LayoutsOwn), and runs no code.
func shapeSafeGo(op GoOp) bool {
	l := goEffectOf(op).layouts
	return l == LayoutsKept || l == LayoutsOwn
}
