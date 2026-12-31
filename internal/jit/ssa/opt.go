package ssa

import (
	"math"
	"math/bits"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// Optimize runs the passes until nothing changes:
//   - trivial phis (every argument the same value, or the phi itself) become
//     that value;
//   - a guard that cannot fail goes: unboxing a boxed number or a numeric
//     constant, truthiness of a boxed boolean, an initialization check of a
//     box or of a constant that is not the uninitialized marker;
//   - ToInt32 of an integer converted to a number is that integer, and a
//     double Not is its operand;
//   - a pure numeric operation on constants is folded, by the same apply the
//     evaluator uses;
//   - within a block, a guard repeating an earlier one on the same value is
//     the earlier one;
//   - values nothing uses are deleted. A guard that can fail is never
//     deleted: it is an effect;
//   - a property operation whose object's shape a dominating one checked,
//     or each predecessor of a merge did, nothing on the paths between
//     them changing that shape, checks nothing; a property, an element or
//     a length read again, nothing between that may write it, is the
//     value read before, or the value a store stored (knownFacts);
//   - a pure operation of the same operands as one that dominates it is
//     that one (knownFacts' numbering, gvn.go).
func Optimize(f *Func) {
	optimize(f)
	if verifyLiveness || f.ws != nil && f.ws.CheckLearned {
		checkLearned(f)
	}
}

// optimize is Optimize's passes.
func optimize(f *Func) {
	// Shadows, and the stores' checks of them, are made at the end, for
	// the phis that are left, and again if they were made already.
	if f.shadowed {
		clearStoreChecks(f)
		clearShadows(f)
	}
	f.originsKept = false
	f.scr().intNo = f.scr().intNo[:0]
	// Tables are by value ID, not maps: a compile at run time pays for every
	// pass (BenchmarkJITCompile in internal/vm).
	subst := f.scr().subst
	// A guard repeats another that dominates it, as V8's redundancy
	// elimination has it: the blocks are in reverse post-order, each after
	// its dominator (Func.Blocks).
	dom := dominators(f)
	// The guards met, of each operand in the order met, by op: chains
	// through a list the Func's scratch keeps, from tables by operand ID.
	sc := f.scr()
	var first, last []int32
	guards := sc.guards[:0]
	// repeated is the first guard of op and a's that dominates b and is
	// not replaced, or nil; meet adds v as one. A guard asks what its
	// constant and index say too -- which object (OpSameObject), which type
	// (OpTypeIs) -- so the guard it repeats asks the same, v's.
	repeated := func(op Op, a *Value, b *Block, v *Value) *Value {
		for i := first[a.ID]; i != 0; i = guards[i-1].next {
			if g := &guards[i-1]; g.op == op && subst[g.v.ID] == nil && dom.dominates(g.v.Block, b) &&
				(op == OpCheckInit || g.v.Const == v.Const && g.v.Index == v.Index && g.v.Type == v.Type) {
				return g.v
			}
		}
		return nil
	}
	meet := func(op Op, a, v *Value) {
		guards = append(guards, guardSeen{v: v, op: op})
		n := int32(len(guards))
		if last[a.ID] != 0 {
			guards[last[a.ID]-1].next = n
		} else {
			first[a.ID] = n
		}
		last[a.ID] = n
	}
	// Escape analysis once the rounds are done, which leave it the
	// operations as simple as they get, then the rounds again for what it
	// leaves: a property's value read where it was stored, its box's
	// unboxing.
	f.checkPass("the build")
	f.checkBindings("the build", nil)
	escaped := false
	substDirty := true
rounds:
	for round := 0; round < 32; round++ {
		// Phis are unboxed first, so that the boxes and unboxings it makes
		// cancel in this round's walk, not the next's: most functions are
		// then done in two rounds, the second finding nothing.
		unboxed := unboxPhis(f)
		if unboxBigPhis(f) {
			unboxed = true
		}
		// Then the phis of doubles that only carry int32s (ints.go), so
		// that the walk folds their conversions' ToInt32s this round.
		if intPhis(f) {
			unboxed = true
		}
		if len(first) < f.nextID {
			first, last = idTable(sc.first, f.nextID), idTable(sc.last, f.nextID)
			sc.first, sc.last = first, last
		} else {
			first, last = first[:f.nextID], last[:f.nextID]
		}
		guards = guards[:0]
		if substDirty || len(subst) < f.nextID {
			subst = idTable(subst, f.nextID)
		} else {
			subst = subst[:f.nextID]
		}
		replaced, replacedTagged := false, false
		find := func(v *Value) *Value {
			for v.ID < len(subst) && subst[v.ID] != nil {
				v = subst[v.ID]
			}
			return v
		}
		changed, rewritten := unboxed, false
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if replaced {
					if subst[v.ID] != nil {
						continue
					}
					for i, a := range v.Args {
						if a.ID < len(subst) && subst[a.ID] != nil {
							v.Args[i] = find(a)
						}
					}
				}
				op := v.Op
				if w := simplify(f, v); w != nil {
					subst[v.ID], replaced = w, true
					if v.Type == Tagged {
						replacedTagged = true
					}
					changed = true
					continue
				}
				// Rewritten in place, as simplify rewrites a value: another
				// op, whose operands may be left unused.
				rewritten = rewritten || v.Op != op
				// A value a dominating guard found initialized -- or an object, a
				// number or an array, which an uninitialized binding is not --
				// is initialized still: its check is none.
				if len(v.Args) == 1 {
					switch v.Op {
					case OpCheckInit, OpObjectOf, OpUnboxF64, OpArrayOf, OpIndexedOf:
						if v.Op == OpCheckInit {
							if w := repeated(OpCheckInit, v.Args[0], b, v); w != nil {
								subst[v.ID], replaced = w, true
								if v.Type == Tagged {
									replacedTagged = true
								}
								changed = true
								continue
							}
						}
						meet(OpCheckInit, v.Args[0], v)
					}
					// A guard of one operand repeats another of the same op and
					// operand; one of more operands is never merged, since the
					// key names only the first.
					if v.Op.isGuard() && v.Op != OpCheckInit && !v.Op.readsMemory() {
						if w := repeated(v.Op, v.Args[0], b, v); w != nil {
							subst[v.ID], replaced = w, true
							if v.Type == Tagged {
								replacedTagged = true
							}
							changed = true
							continue
						}
						meet(v.Op, v.Args[0], v)
					}
				}
			}
		}
		for _, g := range guards {
			id := g.v.Args[0].ID
			first[id], last[id] = 0, 0
		}
		substDirty = replaced
		if replaced {
			rewriteChain(f, subst, replacedTagged)
		}
		// The truncated arithmetic and the comparisons of exact integers
		// (ints.go), after the walk, which has folded their operands -- a
		// constant unboxed, a conversion of an int32 phi -- so that they
		// are this round's, not the next's.
		// A comparison of an int32 phi's conversion with its bound checked
		// an int32 (int32Bounds), which truncInts then makes an int32 one,
		// this round: nothing for another to simplify.
		int32Bounds(f)
		if truncInts(f) {
			changed = true
		}
		// Another round is for what this one's replacements may simplify
		// further: a phi its back edge's operand, replaced after the phi
		// was met, may now make trivial. Taking dead values away, and a
		// value rewritten in place -- a constant folded, met by its users
		// later in the walk, or a guard that cannot fail, which nothing
		// uses -- simplify nothing more: a value's simplification asks
		// only what its operands are, and a phi's only which, so a round
		// that only did those is the last. A round that did none of them
		// -- most functions' last, which finds the rounds done -- leaves
		// nothing the sweep before did not take: the sweep is the first
		// round's, for what the build or escape analysis left dead, and
		// any round's that replaced or rewrote a value.
		if changed || rewritten || round == 0 {
			removeDead(f)
		}
		f.rounds = round + 1
		f.checkPass("a round of simplification")
		if !changed {
			break
		}
	}
	if !escaped {
		escaped = true
		var ok bool
		ok, dom = scalarReplace(f, dom)
		if dom == nil {
			dom = dominators(f)
		}
		if ok {
			f.checkPass("escape analysis")
			goto rounds
		}
	}
	// A merge of a short-circuit test threaded to its targets
	// (threadBooleans) once the rounds have made its operands as simple
	// as they get -- a boolean boxed and tested again folded, a phi of
	// constants made one -- and its uses exact; the rounds go again over
	// what it threads, until it threads nothing more.
	if threadBooleans(f) {
		dom = dominators(f)
		f.checkPass("boolean branch threading")
		goto rounds
	}
	// The int32 marks intPhis and int32Bounds did not take, before value
	// numbering, which marks would keep apart (dropSpecInt32).
	dropSpecInt32(f)
	// What the code knows across its blocks, once the rounds and escape
	// analysis have left the operations as simple as they get, and before
	// anything keeps a value read from a cell: a value found again is
	// kept where it is used, as any is.
	// knownFacts takes the replacements' table the rounds are done with,
	// and leaves it in the scratch.
	sc.subst = subst
	if knownFacts(f, dom) {
		removeDead(f)
	}
	f.checkPass("the facts' walk")
	subst = sc.subst
	// A loop counter's step its loop's conditions keep within the int32s
	// exits nowhere, once the facts have made the bounds the conditions
	// compare one value each (inductionSteps).
	if inductionSteps(f, dom) {
		f.checkPass("inductionSteps")
	}
	// The loops' invariant pure values computed before them, once the
	// facts have found what the loops read again, over the loops the
	// facts' walk found: nothing since has changed the blocks.
	if carryBindingNumbers(f, dom, &sc.facts.loops) {
		removeDead(f)
	}
	licm(f, dom, &sc.facts.loops)
	entryGuards(f, dom, &sc.facts.loops)
	numberEqualities(f)
	f.checkPass("numberEqualities")
	sinkBranchControls(f)
	f.checkPass("sinkBranchControls")
	sinkLoopBoxes(f)
	f.checkPass("sinkLoopBoxes")
	if rematerializeUpvalues(f) {
		removeDead(f)
	}
	f.checkPass("rematerializeUpvalues")
	stringBuilders(f)
	f.checkPass("stringBuilders")
	returnInitStates(f)
	embedStrings(f)
	f.checkPass("embedStrings")
	shadowMerges(f)
	f.checkPass("shadowMerges")
	if kept, live := keepAcrossStores(f); kept && live != nil {
		// The phis' shadows mended (keepAcrossStores), and what was live
		// across the stores live still.
		storeChecksAt(f, live)
		if verifyLiveness {
			checkShadows(f)
			checkStoreChecks(f, true)
		}
	} else if kept {
		// The phis' shadows again, for the origins the keeps changed;
		// those made before, now unused, go.
		clearShadows(f)
		removeDead(f)
		shadowMerges(f)
		storeChecks(f)
	} else {
		storeChecksAt(f, live)
		if verifyLiveness {
			checkStoreChecks(f, false)
		}
	}
	clear(guards)
	sc.guards = guards[:0]
	clear(subst)
	sc.subst = subst[:0]
	f.shadowed, f.originsKept = true, true
	f.checkPass("keepAcrossStores")
	fuseKeepRefs(f)
	boxLoopObjects(f, dom, &sc.facts.loops)
	if verifyLiveness {
		checkKeeps(f)
		checkCallStates(f)
		checkOperands(f)
		checkUnmade(f)
		checkSlotStores(f)
	}
	recount(f)
	compactValues(f)
	f.checkPass("fuseKeepRefs")
}

// returnInitStates specializes the exit of a property's initialization
// check at a return. On that edge its value is the uninitialized sentinel.
// The state can name the constant and needs neither the tag nor its source.
func returnInitStates(f *Func) {
	work := f.NumValues() + len(f.Blocks)
	for _, b := range f.Blocks {
		n := len(b.Values)
		if b.Kind != BlockReturn || n < 3 {
			continue
		}
		cell, x, check := b.Values[n-3], b.Values[n-2], b.Values[n-1]
		if cell.Op != OpPropCell || x != b.Control || x.Op != OpLoadCell || x.Args[0] != cell ||
			check.Op != OpCheckInit || check.Args[0] != x || check.State == nil {
			continue
		}
		s := check.State
		var sentinel *Value
		for i, v := range s.All() {
			if work == 0 {
				return
			}
			work--
			if v != x {
				continue
			}
			if sentinel == nil {
				sentinel = f.newValue(b, OpConst, Tagged)
				sentinel.Const = ir.Value{Kind: ir.Uninitialized}
				copy(b.Values[n-2:], b.Values[n-3:n])
				b.Values[n-3] = sentinel
				check.State = f.newState(*s)
				f.openEdit()
			}
			f.setSlot(check.State, i, sentinel)
		}
	}
}

// compactValues numbers the values f has left 0 to n-1, in the order of
// their IDs, so that the backend's tables by value ID, and its liveness'
// sets, are as long as the values there are rather than every ID the
// build and the passes made; the order is the one the backend's ties are
// broken by, which it keeps. The origins kept (OriginMap) are numbered so
// too, and a value newer than them gets none, as before.
//
// A value's new ID is its rank among the IDs left, read from a bit of
// each ID left and, for each word of them, how many are in the words
// below it (scratch's compact): two words for each 64 IDs, which hold no
// pointer.
func compactValues(f *Func) {
	n := 0
	for _, b := range f.Blocks {
		n += len(b.Values)
	}
	if n == f.nextID {
		return
	}
	sc := f.scr()
	words := (f.nextID + 63) / 64
	sc.compact = idTable(sc.compact, 2*words)
	live, below := sc.compact[:words], sc.compact[words:]
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			live[v.ID>>6] |= 1 << (v.ID & 63)
		}
	}
	k := 0
	for w, word := range live {
		below[w] = uint64(k)
		k += bits.OnesCount64(word)
	}
	// The origins, in the order of the IDs: each written at its rank, at
	// most its ID, so that a table long enough is written in place.
	old := f.origins.of
	of := old
	if cap(of) < n {
		of = f.ints(n)
	}
	of = of[:n]
	k = 0
	for w, word := range live {
		for ; word != 0; word &= word - 1 {
			id := w<<6 | bits.TrailingZeros64(word)
			o := originAbsent
			if id < len(old) {
				o = old[id]
			}
			of[k] = o
			k++
		}
	}
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			w, bit := v.ID>>6, uint(v.ID&63)
			v.ID = int(below[w]) + bits.OnesCount64(live[w]&(1<<bit-1))
		}
	}
	f.nextID, f.origins.of = n, of
}

// idTable returns t cleared and n long, reusing its storage.
func idTable[T any](t []T, n int) []T {
	if cap(t) < n {
		return make([]T, n)
	}
	t = t[:n]
	clear(t)
	return t
}

// simplify returns a value v can be replaced by, or nil. It may instead
// rewrite v in place (into a constant, or into a guard that cannot fail,
// which removeDead then deletes).
func simplify(f *Func, v *Value) *Value {
	arg := func(i int) *Value { return v.Args[i] }
	switch v.Op {
	case OpPhi:
		var same *Value
		for _, a := range v.Args {
			if a == v || a == same {
				continue
			}
			if same != nil {
				return nil
			}
			same = a
		}
		return same
	case OpElemStore:
		// A number stored as one, over an element that is a number. Its
		// checks are made after (storeChecks), as an element write's:
		// what it leaves to Go may write over a reference's cell.
		// Keep StoreFresh: a loop defines its result's elements even
		// past a setter on the prototype.
		// Nor one at a site whose numbers have gone over other values
		// (StoreOver), which stays a store over any element.
		if x := arg(2); x.Op == OpBoxF64 && v.Index != StoreOver {
			array, key := arg(0), arg(1)
			v.Op, v.Args = OpElemWrite, f.refsOf(3)
			v.Args[0], v.Args[1], v.Args[2] = array, key, x.Args[0]
		}
		return nil
	case OpUnboxF64, OpNumberF64:
		switch a := arg(0); {
		case a.Op == OpBoxF64:
			return a.Args[0]
		case a.Op == OpConst && a.Const.Kind == ir.Number:
			v.Op, v.Const, v.Args, v.State = OpConstF64, a.Const, nil, nil
		}
	case OpTruth:
		switch a := arg(0); a.Op {
		case OpBoxBool:
			return a.Args[0]
		case OpBoxF64:
			v.Op, v.Args[0], v.State, v.Aux = OpTruthF64, a.Args[0], nil, 0
		}
	case OpBigUnbox, OpBigUnboxU64, OpBigLow:
		a := arg(0)
		if a.Op == OpKept && a.Args[1].Op == OpBigBox {
			// A BigInt boxed (OpBigBox): its value, kept in its cell --
			// checked to be in the other type's range where it is not of
			// v's (OpBigSign), the low bits of either as they are.
			x := a.Args[1].Args[0]
			switch {
			case x.Type == v.Type:
				return x
			case v.Op == OpBigLow:
				v.Op, v.Index, v.Args, v.State, v.Aux = OpZextW, 64, v.Args[:1], nil, 0
				v.Args[0] = x
			default:
				v.Op = OpBigSign
				v.Args[0] = x
			}
			return nil
		}
		// A constant held in its value (ir.BigIntConst): its bits, where
		// they are of v's type, which they are past the int64 range only
		// as a Uint64, and below 0 only as an Int64.
		if bits, kind, ok := bigConst(a); ok {
			neg := kind == BigConstInt64 && int64(bits) < 0
			if v.Op == OpBigLow || v.Op == OpBigUnbox && kind == BigConstInt64 || v.Op == OpBigUnboxU64 && !neg {
				v.Op, v.Const, v.Args, v.State, v.Aux = OpConstI64, a.Const, nil, nil, 0
			}
		}
	case OpBigSign:
		if a := arg(0); a.Op == OpConstI64 && int64(a.Const.Bits) >= 0 {
			v.Op, v.Const, v.Args, v.State, v.Aux = OpConstI64, a.Const, nil, nil, 0
		}
	case OpBigOfF64:
		// BigInt(c) of a constant integer in the int64 range: its bits --
		// a loop's sum = BigInt(0), which a phi then takes as a Uint64 as
		// well as an Int64 (unboxBigPhis).
		if a := arg(0); a.Op == OpConstF64 {
			if c := math.Float64frombits(a.Const.Bits); c == math.Trunc(c) && c >= -(1<<63) && c < 1<<63 {
				v.Op, v.Const, v.Args, v.State, v.Aux = OpConstI64, ir.Value{Bits: uint64(int64(c))}, nil, nil, 0
			}
		}
	case OpCheckInit:
		a := arg(0)
		if a.Op == OpBoxF64 || a.Op == OpBoxBool || a.Op == OpConst && a.Const.Kind != ir.Uninitialized ||
			a.Op == OpPhi && len(a.Args) == 2 && a.Args[0].Op == OpBoxBool && a.Args[1].Op == OpBoxBool {
			v.Op, v.Args, v.State = OpInvalid, nil, nil
		}
	case OpCheckTrue:
		if a := arg(0); a.Op == OpConst && a.Const == ir.Bool(true) {
			v.Op, v.Args, v.State = OpInvalid, nil, nil
		}
	case OpToInt32:
		if a := arg(0); a.Op == OpI32ToF64 || a.Op == OpU32ToF64 {
			return a.Args[0]
		} else if a.Op == OpBoolToF64 {
			b := a.Args[0]
			v.Op, v.Args = OpBoolToI32, f.refsOf(1)
			v.Args[0] = b
		} else if a.Op == OpConstF64 {
			// A constant's: a shift's count, a mask.
			v.Op, v.Const, v.Args = OpConstI32, ir.Value{Bits: uint64(ir.ToUint32(math.Float64frombits(a.Const.Bits)))}, nil
		}
	case OpCheckI32:
		// An int32's conversion is an int32, never -0: the check never
		// fails, and is the int32. A step intPhis made an int32 operation
		// reads its loop's slot as the box's unbox (int32Of), which
		// folds to the int32 phi's conversion only here; left, it put
		// two conversions and a compare on the loop's chain each turn.
		if a := arg(0); a.Op == OpI32ToF64 {
			return a.Args[0]
		}
	case OpI32ToF64, OpU32ToF64:
		if a := arg(0); a.Op == OpConstI32 {
			r := apply(v.Op, 0, val{i: uint32(a.Const.Bits)}, val{})
			v.Op, v.Const, v.Args = OpConstF64, ir.Value{Kind: ir.Number, Bits: math.Float64bits(r.f)}, nil
		}
	case OpAndI32, OpOrI32, OpXorI32, OpShlI32, OpSarI32, OpShrU32, OpNotI32, OpMulI32, OpAddI32, OpSubI32:
		for _, a := range v.Args {
			if a.Op != OpConstI32 {
				return nil
			}
		}
		var x, y val
		x.i = uint32(arg(0).Const.Bits)
		if len(v.Args) > 1 {
			y.i = uint32(arg(1).Const.Bits)
		}
		r := apply(v.Op, 0, x, y)
		v.Op, v.Const, v.Args = OpConstI32, ir.Value{Bits: uint64(r.i)}, nil
	case OpNot:
		if a := arg(0); a.Op == OpNot {
			return a.Args[0]
		}
	case OpAddF64, OpSubF64, OpMulF64, OpDivF64, OpNegF64, OpSqrtF64, OpAbsF64, OpMaxF64, OpMinF64,
		OpFloorF64, OpCeilF64, OpTruncF64, OpRoundF64, OpSignF64, OpFroundF64:
		for _, a := range v.Args {
			if a.Op != OpConstF64 {
				return leavesOperand(v)
			}
		}
		var x, y val
		x.f = math.Float64frombits(arg(0).Const.Bits)
		if len(v.Args) > 1 {
			y.f = math.Float64frombits(arg(1).Const.Bits)
		}
		r := apply(v.Op, v.Aux, x, y)
		v.Op, v.Const, v.Args = OpConstF64, ir.Value{Kind: ir.Number, Bits: math.Float64bits(r.f)}, nil
	}
	return nil
}

// leavesOperand is the operand that v, arithmetic on doubles, gives as it is
// whatever it is, the other a constant of the program's -- a constant
// global, say: y - 0, y + -0, y * 1 and y / 1, and y + 0 where y is not -0,
// which it would make 0. It is nil for any other.
func leavesOperand(v *Value) *Value {
	if len(v.Args) != 2 {
		return nil
	}
	y, k := v.Args[0], v.Args[1]
	if k.Op != OpConstF64 && (v.Op == OpAddF64 || v.Op == OpMulF64) {
		y, k = k, y
	}
	if k.Op != OpConstF64 {
		return nil
	}
	const minusZero = 1 << 63
	switch bits := k.Const.Bits; v.Op {
	case OpAddF64:
		if bits == minusZero || bits == 0 && notMinusZero(y) {
			return y
		}
	case OpSubF64:
		if bits == 0 {
			return y
		}
	case OpMulF64, OpDivF64:
		if math.Float64frombits(bits) == 1 {
			return y
		}
	}
	return nil
}

// notMinusZero reports whether the double y is known not to be -0: a
// constant, an integer's conversion, or a sum with one of those, since a
// sum is -0 only of two; or a phi of such, a loop's sum = 0; sum += x + 0.
func notMinusZero(y *Value) bool {
	plain := func(a *Value) bool {
		return a.Op == OpI32ToF64 || a.Op == OpU32ToF64 || a.Op == OpBoolToF64 ||
			a.Op == OpConstF64 && a.Const.Bits != 1<<63
	}
	sum := func(a *Value) bool {
		return plain(a) || a.Op == OpAddF64 && (plain(a.Args[0]) || plain(a.Args[1]))
	}
	if y.Op != OpPhi {
		return sum(y)
	}
	if len(y.Args) > 4 {
		return false
	}
	for _, a := range y.Args {
		if a != y && !sum(a) {
			return false
		}
	}
	return true
}

// unboxPhis gives a phi that only ever carries numbers a Float64 phi, so a
// loop's numbers stay unboxed. A candidate's arguments are boxed numbers,
// numeric constants, other candidates, or slots loaded at an entry; a loaded
// slot is unboxed by a guard in its entry block, which exits there if the
// slot is not a number (a speculation, as V8's optimizing tiers make). A candidate
// needs a reason: a use that unboxes it, or a candidate with one that it
// flows into. A phi that only carries a number -- x=i, returned -- gains
// nothing unboxed, and its entry guard would exit every time the slot it is
// loaded from holds anything else, such as the reference x held before the
// loop. The old phi becomes a box of the new one, which other passes then
// cancel.
//
// What reason a candidate needs depends on whether unboxing it speculates.
// One that merges an entry's slot, or merges one that does, has its entry
// guard: only an unboxing that speculates (GuardExit) is its reason. One
// that merges nothing but numbers -- boxes, numeric constants and such
// candidates -- is a number on every path, and unboxing it guards nothing:
// any use that unboxes it is its reason, one that leaves a value not a
// number to Go (HostExit) as well, as V8's representation selection takes
// a phi of Float64 inputs for a Float64 whatever its uses would do with
// another. A loop of a built-in's call (forEachCall) unboxes its index at
// its header, and an inlined callback its accumulator, each leaving to Go
// at the loop's state; both were boxed at every turn, a fifth of the array
// methods' native samples.
//
// One exception: an unboxing that leaves to Go inside a loop is a reason
// for a candidate that merges an entry's slot where every other way brings
// numbers (entryNumbers), until an entry of the function has failed its
// speculation (Func's entryFailed). That is V8-like, not V8's rule: V8 takes
// a key's kind from its site's feedback, which our element sites do not
// record. Without the exception, a value the loop does not change and that
// a call's resumption merges with its slot -- Permute's n1, an element's
// key -- was unboxed at every use on every turn. An object merged this way
// is no candidate where another way brings it; where entries alone bring
// it, a failed guard costs at most one deoptimization at each entry of the
// code that speculated, and the code compiled after it speculates so on
// no entry.
func unboxPhis(f *Func) bool {
	// By value ID: n bounds the IDs of the values there are now; the values
	// this pass makes are numbered from n.
	n := f.nextID
	numeric := func(a *Value) bool {
		return a.Op == OpBoxF64 || a.Op == OpConst && a.Const.Kind == ir.Number
	}
	// loaded is a slot loaded at an entry whose speculation has not
	// failed, or a captured binding read from its cell there or after a
	// call, with the state to exit to (builder.reloadUpvalues).
	loaded := func(a *Value) bool {
		upvalue := a.Op == OpLoadCell && (a.Args[0].Op == OpUpvalueCell || a.Args[0].Op == OpLocalCell)
		return upvalue && a.State != nil || (a.Op == OpLoadSlot || upvalue) && a.Block.PC < 0 && !a.Block.Generic
	}
	// The candidates, in block order, and what guards unbox: evidence is an
	// unboxing that speculates, as arithmetic makes. One that exits to Go (a
	// comparison, a property write, a remainder) marks a site that takes any
	// value, which says nothing of the phi's: counting it had the entry
	// speculate a receiver written to a property is a number, and fail
	// every call.
	phis, guarded, unboxes := f.scr().phis[:0], f.scr().work[:0], f.scr().boxes[:0]
	hasBox := false
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op != OpPhi {
				break
			}
			if v.Type == Tagged && !trivialPhi(v) {
				// A trivial phi is the value it carries, which this round
				// makes it: unboxed, it would speculate on an entry's slot
				// where only one path used it as a number.
				// One of an operand that cannot be unboxed -- not a box, a
				// numeric constant, a tagged phi or a slot loaded at an
				// entry (loaded) -- is no candidate.
				ok := true
				phiBox := false
				for _, a := range v.Args {
					if a.Op == OpBoxF64 {
						phiBox = true
						continue
					}
					if a.Op == OpConst && a.Const.Kind == ir.Number || a.Op == OpPhi && a.Type == Tagged || loaded(a) {
						continue
					}
					ok = false
					break
				}
				if ok {
					phis = append(phis, v)
					if phiBox {
						hasBox = true
					}
				}
			}
		}
	}
	if len(phis) == 0 {
		f.scr().phis = phis[:0]
		return false
	}
	// The values and controls that use each box, by ID -- not the frame
	// states, which make a box at an exit alone (mir's lazy): a phi the
	// boxes of numbers merge, each used by it alone, is unboxed with no
	// other evidence (below).
	var boxUses []int32
	if hasBox {
		boxUses = f.int32List(n)
		for _, b := range f.Blocks {
			if c := b.Control; c != nil && c.Op == OpBoxF64 {
				boxUses[c.ID]++
			}
			for _, v := range b.Values {
				for _, a := range v.Args {
					if a.Op == OpBoxF64 {
						boxUses[a.ID]++
					}
				}
				if v.Op == OpUnboxF64 {
					if ir.ExitKind(v.Aux) == ir.GuardExit {
						guarded = append(guarded, v.Args[0])
					} else {
						unboxes = append(unboxes, v.Args[0])
					}
				}
			}
		}
	} else {
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if v.Op == OpUnboxF64 {
					if ir.ExitKind(v.Aux) == ir.GuardExit {
						guarded = append(guarded, v.Args[0])
					} else {
						unboxes = append(unboxes, v.Args[0])
					}
				}
			}
		}
	}
	// Kept for the next round.
	f.scr().phis, f.scr().work, f.scr().boxes = phis[:0], guarded[:0], unboxes[:0]
	// By ID, from scratch the Func keeps: the candidates (cand, which
	// candUsers reads); and, a byte each, from the workspace if there is
	// one, the filter's flags: a use that unboxes the value speculating
	// (pfUnboxedUse) and one that does not (pfAnyUse), a candidate that
	// speculates (pfSpec) -- an entry's slot among its arguments, or a
	// candidate that does -- and those with a reason of either kind
	// (pfBoxed, pfAnyBoxed). The two tables of values (vals) are taken
	// below once a candidate is left.
	const (
		pfUnboxedUse uint8 = 1 << iota
		pfBoxed
		pfAnyUse
		pfSpec
		pfAnyBoxed
		// pfLoopUse is an unboxing that does not speculate inside a loop,
		// and pfLoopBoxed a candidate it is a reason for, though it merges
		// an entry's slot (entryNumbers).
		pfLoopUse
		pfLoopBoxed
	)
	cand := idTable(f.scr().flags, n)
	f.scr().flags = cand
	pf := f.bytes(n)
	for _, v := range phis {
		cand[v.ID] = true
	}
	for _, a := range guarded {
		pf[a.ID] |= pfUnboxedUse
	}
	for _, a := range unboxes {
		pf[a.ID] |= pfAnyUse
	}
	// loopUse reports whether a candidate is unboxed inside a loop, the
	// loops and the unboxings in them found the first time one is asked
	// for, which few rounds do.
	// Not where an entry of the function failed its speculation before,
	// at any state's PC, this compile's entry or not: no site learned the
	// value is a number, which the entry's guard alone checks, and a
	// failure at one entry says another's slot is no number either.
	loopsFound := false
	loopUse := func(v *Value) bool {
		if !loopsFound {
			loopsFound = true
			if f.entryFailed() {
				return false
			}
			ids := 0
			for _, b := range f.Blocks {
				ids = max(ids, b.ID+1)
			}
			inner, _ := markedLoops(f, ids)
			for _, b := range f.Blocks {
				if !b.LoopHeader && inner[b.ID] == 0 {
					continue
				}
				for _, u := range b.Values {
					if u.Op == OpUnboxF64 && ir.ExitKind(u.Aux) != ir.GuardExit && u.Args[0].ID < n {
						pf[u.Args[0].ID] |= pfLoopUse
					}
				}
			}
		}
		return pf[v.ID]&pfLoopUse != 0
	}
	isCand := func(a *Value) bool { return a.ID < n && cand[a.ID] }
	// entryNumbers reports whether v merges numbers on every way but an
	// entry's: boxes, numeric constants and candidates, and slots loaded at
	// entries still speculated on -- what the code made of a value, and
	// that value as a frame entering mid-loop holds it, which a guard at
	// the entry checks once is a number, the entry made generic should it
	// fail (Block's Generic). A loop's invariant that a call's resumption
	// merges with its slot so (Permute's n1, an element's key) had been
	// unboxed at each use, where only an unboxing that speculates was a
	// reason to unbox a phi that merges an entry's slot. A receiver merged
	// so is not one where another way brings it, an object.
	entryNumbers := func(v *Value) bool {
		for _, a := range v.Args {
			if !numeric(a) && !isCand(a) && (a.Op != OpLoadSlot || a.Block.PC >= 0 || a.Block.Generic) {
				return false
			}
		}
		return true
	}
	// candBoxUses counts, of each box, the uses by the candidates left,
	// found again at each pass of the filter below.
	var candBoxUses []int32
	if hasBox {
		candBoxUses = f.int32List(n)
	}
	// merged reports whether v merges numbers alone -- the boxes of
	// float64s, numeric constants, entry slots a guard unboxes already, at
	// least one box -- each box used by candidates alone, v among them:
	// unboxed, v's box is made once where it is, in place of one on each
	// way to it, which speculates on nothing, and the box goes with the
	// candidates, which take its number. A loop of register code whose
	// test is copied before it (the compile package's loopTest) ends where
	// the copy's test ends too, and a number it carries past its end, a
	// sum stored once the loop is done, was boxed at every turn for that
	// phi; the box is the loop header's phi's too, which unboxed first had
	// left this one to the next round, a round more for every such loop.
	merged := func(v *Value) bool {
		if !hasBox {
			return false
		}
		box := false
		for _, a := range v.Args {
			switch {
			case a.Op == OpBoxF64:
				if a.ID >= n || boxUses[a.ID] != candBoxUses[a.ID] {
					return false
				}
				box = true
			case a.Op == OpConst && a.Const.Kind == ir.Number:
			case loaded(a) && pf[a.ID]&pfUnboxedUse != 0:
				// An entry's slot already unboxed by a guard, which a
				// loop's number carried past its end from the entry's
				// way around it -- a parameter the loop reads -- is.
			default:
				return false
			}
		}
		return box
	}
	// Each candidate's users among the candidates, listed once, the first
	// time a reason that does not speculate is asked for (below): a
	// candidate removed later is a user that is no longer one, which a
	// phi of it, its argument neither a number nor a candidate, speculates
	// for anyway.
	var idx []int32
	var list []*Value
	// Filter until stable: a candidate's arguments must be acceptable, and it
	// needs evidence, directly or through candidates. Removing one candidate
	// can disqualify another, so both filters repeat. The result is the same
	// in any order.
	//
	// The passes look at the candidates left (live, in the phis' order),
	// not at every phi: most of a function's phis are dropped by the first,
	// and Emscripten's functions have hundreds, met again at every round.
	live := f.scr().phiLive[:0]
	for _, v := range phis {
		if cand[v.ID] {
			live = append(live, v)
		}
	}
	defer func() { f.scr().phiLive = live[:0] }()
	for changed := true; changed; {
		changed = false
		for _, v := range live {
			if !cand[v.ID] {
				continue
			}
			for _, a := range v.Args {
				if !numeric(a) && !isCand(a) && !loaded(a) {
					cand[v.ID] = false
					changed = true
					break
				}
			}
		}
		// Evidence flows from a candidate with it to the candidates it
		// merges, by a worklist: a pass over the phis until none grew took
		// a pass for each phi of a chain, and a function of hundreds of
		// calls, a phi of its loop's counter at the entry after each, took
		// hundreds of passes -- RegExp's runBlock11 a fifth of its compile.
		k := 0
		for _, v := range live {
			if cand[v.ID] {
				live[k] = v
				k++
			}
		}
		live = live[:k]
		if len(live) == 0 {
			break
		}
		if hasBox {
			clear(candBoxUses)
			for _, v := range live {
				for _, a := range v.Args {
					if a.Op == OpBoxF64 && a.ID < n {
						candBoxUses[a.ID]++
					}
				}
			}
		}
		// boxed and anyBoxed are of candidates alone, which flow only
		// through candidates; spec flows through each candidate's users as
		// candUsers listed them, of every phi.
		for _, v := range live {
			pf[v.ID] &^= pfBoxed
		}
		stack := guarded[:0]
		for _, v := range live {
			if cand[v.ID] && (pf[v.ID]&pfUnboxedUse != 0 || merged(v)) {
				pf[v.ID] |= pfBoxed
				stack = append(stack, v)
			}
		}
		for len(stack) != 0 {
			v := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, a := range v.Args {
				if isCand(a) && pf[a.ID]&pfBoxed == 0 {
					pf[a.ID] |= pfBoxed
					stack = append(stack, a)
				}
			}
		}
		// A reason that does not speculate -- any use that unboxes -- is
		// asked for only where a candidate without the other has one.
		weak := false
		for _, v := range live {
			weak = weak || cand[v.ID] && pf[v.ID]&pfBoxed == 0 && pf[v.ID]&pfAnyUse != 0
		}
		if weak {
			for _, v := range live {
				pf[v.ID] &^= pfAnyBoxed
			}
			for _, v := range phis {
				pf[v.ID] &^= pfSpec
			}
		}
		// The candidates that speculate: an entry's slot among their
		// arguments, or a candidate that speculates, whose guard unboxing
		// them would need too -- found from each such slot's phi along the
		// candidates' uses of candidates, each candidate's users listed once
		// (candUsers), as a pass over the phis until none grew took a pass
		// for each phi of a chain.
		seeds := false
		for _, v := range live {
			if !weak || !cand[v.ID] {
				continue
			}
			for _, a := range v.Args {
				if !numeric(a) && !isCand(a) {
					pf[v.ID] |= pfSpec
					stack = append(stack, v)
					seeds = true
					break
				}
			}
		}
		if seeds {
			if idx == nil {
				idx, list = candUsers(f, live, cand, n)
			}
			for len(stack) != 0 {
				v := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				for _, u := range list[idx[v.ID]:idx[v.ID+1]] {
					if pf[u.ID]&pfSpec == 0 {
						pf[u.ID] |= pfSpec
						stack = append(stack, u)
					}
				}
			}
		}
		// It flows to the candidates that do not speculate either.
		for _, v := range live {
			if !weak {
				break
			}
			if cand[v.ID] && pf[v.ID]&pfSpec == 0 && pf[v.ID]&(pfAnyUse|pfUnboxedUse) != 0 {
				pf[v.ID] |= pfAnyBoxed
				stack = append(stack, v)
			}
		}
		for len(stack) != 0 {
			v := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, a := range v.Args {
				if isCand(a) && pf[a.ID]&(pfSpec|pfAnyBoxed) == 0 {
					pf[a.ID] |= pfAnyBoxed
					stack = append(stack, a)
				}
			}
		}
		// An unboxing inside a loop is a reason for the candidates whose
		// every way but an entry's brings numbers, through candidates that
		// do too, cycles through a loop's header included. A compile
		// entered only at resumptions may make none of them: Permute's n1
		// is its two entries' slots, merged through the loop's phis. Not
		// asked of one with a reason, whose arguments have it too.
		for _, v := range live {
			pf[v.ID] &^= pfLoopBoxed
		}
		for _, v := range live {
			if cand[v.ID] && pf[v.ID]&(pfBoxed|pfAnyBoxed) == 0 && pf[v.ID]&pfAnyUse != 0 && entryNumbers(v) && loopUse(v) {
				pf[v.ID] |= pfLoopBoxed
				stack = append(stack, v)
			}
		}
		for len(stack) != 0 {
			v := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, a := range v.Args {
				if isCand(a) && pf[a.ID]&pfLoopBoxed == 0 && entryNumbers(a) {
					pf[a.ID] |= pfLoopBoxed
					stack = append(stack, a)
				}
			}
		}
		guarded = stack[:0]
		f.scr().work = guarded
		for _, v := range live {
			if cand[v.ID] && pf[v.ID]&(pfBoxed|pfLoopBoxed) == 0 && (!weak || pf[v.ID]&pfAnyBoxed == 0) {
				cand[v.ID] = false
				changed = true
			}
		}
	}
	// In block order: value numbers, and so register allocation and code,
	// must not vary from one compilation to the next.
	ordered := f.scr().ordered[:0]
	for _, v := range live {
		if cand[v.ID] {
			ordered = append(ordered, v)
		}
	}
	f.scr().ordered = ordered[:0]
	if len(ordered) == 0 {
		return false
	}
	vals := idTable(f.scr().vals, 2*n)
	f.scr().vals = vals
	fp := vals[:n:n]
	for _, v := range ordered {
		fp[v.ID] = f.alloc(Value{Op: OpPhi, Type: Float64, Block: v.Block})
	}
	unboxed := vals[n:]
	for _, v := range ordered {
		p := fp[v.ID]
		p.Args = f.refsOf(len(v.Args))[:0]
		for _, a := range v.Args {
			var x *Value
			switch {
			case a.Op == OpBoxF64:
				x = a.Args[0]
			case a.Op == OpConst:
				// A numeric constant: its number, defined beside it.
				x = unboxed[a.ID]
				if x == nil {
					x = f.alloc(Value{Op: OpConstF64, Type: Float64, Const: a.Const, Block: a.Block})
					insertAfter(f, a, x)
					unboxed[a.ID] = x
				}
			case isCand(a):
				x = fp[a.ID]
			default:
				x = unboxed[a.ID]
				if x == nil && a.Block.PC >= 0 {
					// A captured binding read after a call: unboxed there.
					x = f.alloc(Value{Op: OpUnboxF64, Type: Float64, Args: f.refsOf(1),
						Aux: int(ir.GuardExit), State: a.State, Block: a.Block})
					x.Args[0] = a
					insertAfter(f, a, x)
					unboxed[a.ID] = x
				} else if x == nil {
					e := a.Block
					x = f.alloc(Value{Op: OpUnboxF64, Type: Float64, Args: f.refsOf(1),
						Aux: int(ir.GuardExit), State: e.Header, Block: e})
					x.Args[0] = a
					e.Values = f.appendValue(e.Values, x)
					unboxed[a.ID] = x
				}
			}
			p.Args = append(p.Args, x)
		}
	}
	// Each block's values become its phis, the new numeric ones in place of
	// those they replace, the boxes of those, then the rest, in order:
	// built in buffers the pass reuses. An old phi becomes its box, so
	// whatever used it -- values, frame states, controls -- uses the box.
	front, boxes, rest := f.scr().front, f.scr().boxes, f.scr().rest
	// Only the blocks of the phis unboxed change: ordered is in block
	// order, and phis come first in a block, where every pass puts them.
	var last *Block
	for _, o := range ordered {
		b := o.Block
		if b == last {
			continue
		}
		last = b
		front, boxes, rest = front[:0], boxes[:0], rest[:0]
		for _, v := range b.Values {
			if v.Op != OpPhi {
				rest = append(rest, v)
				continue
			}
			if v.ID >= n || fp[v.ID] == nil {
				front = append(front, v)
				continue
			}
			p := fp[v.ID]
			front = append(front, p)
			*v = Value{ID: v.ID, Op: OpBoxF64, Type: Tagged, Args: v.Args[:1], Block: b, Uses: v.Uses}
			v.Args[0] = p
			boxes = append(boxes, v)
		}
		total := len(front) + len(boxes) + len(rest)
		if cap(b.Values) < total {
			b.Values = f.refsOf(total)
		}
		b.Values = b.Values[:total]
		copy(b.Values, front)
		copy(b.Values[len(front):], boxes)
		copy(b.Values[len(front)+len(boxes):], rest)
	}
	f.scr().front, f.scr().boxes, f.scr().rest = front[:0], boxes[:0], rest[:0]
	return true
}

// sinkLoopBoxes makes the box of a loop's number, an unboxed phi of its
// header (unboxPhis) or a number its header makes, where it is used, where
// nothing in the loop uses it: unboxPhis leaves it in the header, where the
// old phi was, which made it at every turn for a use after the loop --
// forEach's sum written to its global once the loop is done. A loop whose
// test is at its end, its one block its header, goes out with the number
// its last turn made, not its phi: where nothing comes in but the loop, as
// in code for on-stack replacement entered at the header, the sum had been
// boxed at every turn. A box only frame states name is made at an
// exit alone (mir's lazy), which the one in the header becomes; one inside
// the loop, or a phi's, stays where it is. So does the box of an int32's
// conversion (intPhis) in its header: a sum stored to a global once its
// loop is done had been converted and boxed at every turn.
//
// The same holds of a number made, and boxed, in a block of the loop past
// its header, and not used in the loop: a phi where a turn's ways meet, or
// what the last block makes, where the loop goes out of it -- a loop not
// peeled, whose exit is its last block's alone. A try in a loop makes
// every turn meet its handler's entry past the header: try_catch's sum,
// stored to its global after the loop, was converted and boxed at every
// turn, the loop a half slower than its peeled build, whose exit met the
// copy's there. Such a box's loop is the innermost the builder marked
// that holds its block (markedLoops); the dominator tree's loops have
// none entered past the header.
//
// It sinks the conversions of a loop's int32s so too: one made in the
// loop for a use after it -- a sum returned, or a box sunk there -- had
// been made at every turn, and held a register there. Their boxes in their
// block, which exits make of the int32 (mir's exitValue), are not uses:
// the conversion is then only theirs, which mir makes nowhere. A box's
// copy after the loop takes its conversion's copy there.
func sinkLoopBoxes(f *Func) {
	// Linear in the function, from the workspace's tables: every compile
	// runs this, and a function of hundreds of loop numbers -- Octane's
	// Game Boy emulator's -- had each looked through all its values, the
	// compiles a tenth slower in their optimizations. The boxes and the
	// conversions are found, and their uses looked through, in one pass.
	sc := f.scr()
	ids, loops, past := 0, false, false
	for _, b := range f.Blocks {
		ids = max(ids, b.ID+1)
		loops = loops || b.LoopHeader
	}
	if !loops {
		return
	}
	// The loops of the blocks past their headers, by the builder's marks:
	// a loop entered past its header too -- at a handler's entry, by a
	// call's resume entry -- is no loop of the dominator tree's
	// (loopForest), and a try in a loop makes one.
	inner, parent := markedLoops(f, ids)
	// The candidates, in their blocks' order: a box of a number made in
	// its block, and a conversion of an int32 made in its block (conv).
	boxes := sc.boxes[:0]
	for _, h := range f.Blocks {
		if !h.LoopHeader && inner[h.ID] == 0 {
			continue
		}
		for _, v := range h.Values {
			if a := v.Args; v.Op == OpBoxF64 && len(a) == 1 && (a[0].Block == h && a[0].Type == Float64 || intConv(a[0], h)) || intConv(v, h) {
				boxes = append(boxes, v)
				past = past || !h.LoopHeader
			}
		}
	}
	sc.boxes = boxes[:0]
	if len(boxes) == 0 {
		return
	}
	// holds reports whether loop l, one past its index, holds block id,
	// in it or in a loop inside it.
	holds := func(l, id int) bool {
		for j := inner[id]; j != 0; j = parent[j-1] {
			if j == l {
				return true
			}
		}
		return false
	}
	// Each candidate's index, by value ID, and what uses it: nothing but
	// frame states (0), values outside its loop (1), or a phi or a value
	// inside it (2), where it stays.
	n := f.nextID
	at := f.ints(n)
	for k, v := range boxes {
		at[v.ID] = k + 1
	}
	box := func(a *Value) int {
		if a == nil || a.ID >= n {
			return -1
		}
		return at[a.ID] - 1
	}
	conv := func(k int) bool { return boxes[k].Op == OpI32ToF64 }
	use := f.bytes(len(boxes))
	// skip is a use that does not count: a conversion's box in its block,
	// which only frame states name, or which sinks itself, its copies the
	// conversion's uses where they are.
	skip := func(u *Value) bool {
		k := box(u.Args[0])
		return u.Op == OpBoxF64 && k >= 0 && conv(k) && u.Args[0].Block == u.Block
	}
	// A candidate past its loop's header is used inside the loop where the
	// block of the use is in the candidate's innermost loop (holds); a
	// header's, by the walk below.
	usedIn := func(k int, b *Block) uint8 {
		if x := boxes[k].Block; !x.LoopHeader && holds(inner[x.ID], b.ID) {
			return 2
		}
		return 1
	}
	for _, b := range f.Blocks {
		for _, u := range b.Values {
			if len(u.Args) == 0 || skip(u) {
				continue
			}
			for _, a := range u.Args {
				if k := box(a); k >= 0 && use[k] != 2 {
					if u.Op == OpPhi {
						use[k] = 2
					} else {
						use[k] = usedIn(k, b)
					}
				}
			}
		}
		if k := box(b.Control); k >= 0 && use[k] != 2 {
			use[k] = usedIn(k, b)
		}
	}
	// Each header's loop, where one of its candidates is used: the blocks
	// that reach a back edge to it without passing it, whose uses keep the
	// candidate.
	var in []bool
	var work []*Block
	for k := 0; k < len(boxes); {
		h, end, any := boxes[k].Block, k, false
		for end < len(boxes) && boxes[end].Block == h {
			any = any || use[end] == 1
			end++
		}
		if any && h.LoopHeader {
			if in == nil {
				in, work = f.bools(ids), f.blockList(ids)[:0]
			}
			clear(in)
			in[h.ID] = true
			// The worklist, a block's predecessors pushed at its first
			// visit, may hold more than the blocks: grown in the workspace
			// (appendBlock), not copied out of it.
			for i, p := range h.Preds {
				if h.Backedge[i] {
					work = f.appendBlock(work, p)
				}
			}
			for len(work) != 0 {
				x := work[len(work)-1]
				work = work[:len(work)-1]
				if !in[x.ID] {
					in[x.ID] = true
					for _, p := range x.Preds {
						work = f.appendBlock(work, p)
					}
				}
			}
			for _, b := range f.Blocks {
				if !in[b.ID] {
					continue
				}
				for _, u := range b.Values {
					if len(u.Args) == 0 || skip(u) {
						continue
					}
					for _, a := range u.Args {
						if j := box(a); j >= k && j < end {
							use[j] = 2
						}
					}
				}
				if j := box(b.Control); j >= k && j < end {
					use[j] = 2
				}
			}
		}
		k = end
	}
	// A box that sinks is, where its copies are, a use of its conversion
	// outside the loop.
	sinks := false
	for k, v := range boxes {
		if use[k] == 1 && !conv(k) {
			if c := box(v.Args[0]); c >= 0 && use[c] == 0 {
				use[c] = 1
			}
		}
	}
	for k := range boxes {
		sinks = sinks || use[k] == 1
	}
	if !sinks {
		return
	}
	// One copy in each block that uses it, before its first use there, or
	// last, where the block ends at it -- a return of it; a box's copy
	// takes its conversion's copy, made before it, where that sinks too.
	made, touched := f.refsOf(len(boxes)), f.ints(len(boxes))[:0]
	for _, b := range f.Blocks {
		for _, k := range touched {
			made[k] = nil
		}
		touched = touched[:0]
		var copyIn func(k int, before *Value) *Value
		copyIn = func(k int, before *Value) *Value {
			if w := made[k]; w != nil {
				return w
			}
			v := boxes[k]
			w := f.alloc(Value{Op: v.Op, Type: v.Type, Args: f.refsOf(1), Block: b})
			a := v.Args[0]
			if c := box(a); c >= 0 && !conv(k) && use[c] == 1 {
				a = copyIn(c, before)
			}
			w.Args[0] = a
			a.Uses++
			if before != nil {
				insertBefore(f, before, w)
			} else {
				b.Values = f.appendValue(b.Values, w)
			}
			made[k] = w
			touched = append(touched, k)
			return w
		}
		for i := 0; i < len(b.Values); i++ {
			u := b.Values[i]
			if len(u.Args) == 0 || skip(u) {
				continue
			}
			for x, a := range u.Args {
				if k := box(a); k >= 0 && use[k] == 1 {
					w := made[k]
					if w == nil {
						l := len(b.Values)
						w = copyIn(k, u)
						i += len(b.Values) - l
					}
					u.Args[x] = w
					a.Uses--
					w.Uses++
				}
			}
		}
		if k := box(b.Control); k >= 0 && use[k] == 1 {
			w := copyIn(k, nil)
			b.Control = w
			boxes[k].Uses--
			w.Uses++
		}
	}
}

// intConv reports whether v is the conversion of an int32 made in b, a
// phi of its (intPhis) or a value, in b.
func intConv(v *Value, b *Block) bool {
	return v.Op == OpI32ToF64 && v.Block == b && v.Args[0].Block == b && v.Args[0].Type == Int32
}

// markedLoops are f's loops as the builder marked them (Block's LoopHeader
// and Backedge), f's block IDs below ids: a header and the blocks that
// reach a back edge into it without passing it. inner is, by block ID,
// one past the index of the innermost loop that holds the block, 0 for
// none, and parent, by loop, one past the index of the innermost loop
// around it. The loops are found by the walk sinkLoopBoxes makes for a
// header's, each loop's twice: once for its size, then, smallest first,
// for the blocks no smaller loop holds and the headers of the loops
// inside it.
func markedLoops(f *Func, ids int) (inner, parent []int) {
	heads := f.blockList(len(f.Blocks))[:0]
	head := f.ints(ids)
	for _, b := range f.Blocks {
		if b.LoopHeader && slices.Contains(b.Backedge, true) {
			heads = append(heads, b)
			head[b.ID] = len(heads)
		}
	}
	inner, parent = f.ints(ids), f.ints(len(heads))
	stamp, size, order, rank := f.ints(ids), f.ints(len(heads)), f.ints(len(heads)), f.ints(len(heads))
	work := f.blockList(ids)[:0]
	// walk visits loop k's blocks, the header first, stamped tag; it
	// counts them, or, where sized, claims them for the loop.
	walk := func(k, tag int, sized bool) {
		h := heads[k]
		work = f.appendBlock(work[:0], h)
		for len(work) != 0 {
			x := work[len(work)-1]
			work = work[:len(work)-1]
			if stamp[x.ID] == tag {
				continue
			}
			stamp[x.ID] = tag
			switch {
			case !sized:
				size[k]++
			case inner[x.ID] == 0:
				inner[x.ID] = k + 1
			}
			// A loop walked before this one is inside it: the walks go
			// from the smallest, and a parent is always walked after its
			// loop, so that no chain of parents comes back to a loop -- a
			// walk past an entry may meet a header no larger loop holds.
			if j := head[x.ID] - 1; sized && j >= 0 && j != k && parent[j] == 0 && rank[j] < rank[k] {
				parent[j] = k + 1
			}
			if x == h {
				for i, p := range h.Preds {
					if i < len(h.Backedge) && h.Backedge[i] {
						work = f.appendBlock(work, p)
					}
				}
				continue
			}
			for _, p := range x.Preds {
				work = f.appendBlock(work, p)
			}
		}
	}
	for k := range heads {
		order[k] = k
		walk(k, k+1, false)
	}
	slices.SortStableFunc(order, func(a, b int) int { return size[a] - size[b] })
	for i, k := range order {
		rank[k] = i
	}
	for _, k := range order {
		walk(k, len(heads)+k+1, true)
	}
	return inner, parent
}

// WordConstant returns the operand and primitive constant of a strict
// word comparison, or of a tagged equality that can compare the word alone.
func (v *Value) WordConstant() (*Value, ir.Value, bool) {
	if v.Op == OpEqWord {
		return v.Args[0], v.Const, true
	}
	x, y := v.Args[0], v.Args[1]
	if x.Op == OpConst {
		x, y = y, x
	}
	if y.Op != OpConst || x.Op == OpConst {
		return nil, ir.Value{}, false
	}
	switch y.Const.Kind {
	case ir.Number, ir.Boolean, ir.Null, ir.Undefined, ir.Uninitialized:
		return x, y.Const, true
	}
	return nil, ir.Value{}, false
}

// embedStrings makes each load of a string constant's cell whose string is
// known (ConstString) the string's word, a constant as a number's is: the
// engine's heap moves nothing, and the cell, which the VM keeps as long as the
// code, keeps the string. It is made where it is used, of the code's own
// constants, and takes no register to where it may not be: a comparison with it
// by its bytes, as immediates (mir's strictConst), needs it for a rope alone.
// It runs once the passes that know such a load are done.
func embedStrings(f *Func) {
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op != OpLoadCell || len(v.Args) != 1 {
				continue
			}
			cell := v.Args[0]
			if _, ok := cell.ConstString(); !ok || cell.IC.StrWord == 0 {
				continue
			}
			v.Op, v.Const, v.IC = OpConst, ir.Value{Kind: ir.Word, Bits: cell.IC.StrWord}, cell.IC
			cell.Uses--
			v.Args = nil // the cell stays its shadow: it is a reference still
		}
	}
}

// numberEqualities makes an equality of two numbers (OpEqTagged), each a
// float64's box or a numeric constant, a comparison of the float64s
// (OpCmpF64), as V8's typed lowering makes a strict or loose equality of
// two Numbers a NumberEqual: two numbers are equal, strictly or loosely,
// where they are as float64s -- NaN equal to nothing, +0 to -0. The boxes
// it no longer uses are then made where something else uses them, or at
// an exit alone, rather than for a comparison of their words: Mandelbrot's
// x === size - 1 boxed both operands at every pixel, and the loop's x at
// every turn of the loop inside it, before sinkLoopBoxes moved that box out
// to the comparison. It runs once the rounds are done, which leave the
// boxes and the constants as they get.
func numberEqualities(f *Func) {
	number := func(a *Value) bool {
		return a.Op == OpBoxF64 || a.Op == OpConst && a.Const.Kind == ir.Number
	}
	for _, b := range f.Blocks {
		for i := 0; i < len(b.Values); i++ {
			v := b.Values[i]
			if v.Op != OpEqTagged {
				continue
			}
			if !number(v.Args[0]) || !number(v.Args[1]) {
				// Strict equality against a primitive constant reads only
				// the word. No conversion can leave here.
				if v.Index == 1 {
					if x, k, ok := v.WordConstant(); ok {
						if x == v.Args[0] {
							v.Args[1].Uses--
							v.Args = v.Args[:1]
						} else {
							v.Args[0].Uses--
							v.Args = v.Args[1:]
						}
						v.Op, v.Const, v.State, v.Aux, v.Index = OpEqWord, k, nil, 0, 0
					}
				}
				continue
			}
			args := f.refsOf(2)
			for k, a := range v.Args {
				a.Uses--
				args[k] = a
				if a.Op == OpBoxF64 {
					args[k] = a.Args[0]
				}
			}
			v.Op, v.Args, v.State, v.Aux, v.Index = OpCmpF64, args, nil, int(ir.Eq), 0
			unsigned, ints := intCompare(args[0], args[1])
			if ints {
				v.Op = OpCmpI32
				if unsigned {
					v.Aux |= CmpUnsigned
				}
			}
			for k, a := range args {
				switch {
				case ints && (a.Op == OpI32ToF64 || a.Op == OpU32ToF64):
					args[k] = a.Args[0]
				case ints, a.Op == OpConst:
					c := Value{Op: OpConstF64, Type: Float64, Const: a.Const, Block: b}
					if ints {
						c.Op, c.Type = OpConstI32, Int32
						c.Const = ir.Value{Bits: uint64(ir.ToUint32(math.Float64frombits(a.Const.Bits)))}
					}
					args[k] = f.alloc(c)
					insertBefore(f, v, args[k])
					i++
				}
				args[k].Uses++
			}
		}
	}
}

// b2u8 is 1 for true.
func b2u8(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}

// insertBefore puts v just before a in a's block.
func insertBefore(f *Func, a, v *Value) {
	b := a.Block
	for i, w := range b.Values {
		if w == a {
			b.Values = f.appendValue(b.Values, nil)
			copy(b.Values[i+1:], b.Values[i:])
			b.Values[i] = v
			return
		}
	}
	panic("ssa: insertBefore: value not in its block")
}

// candUsers lists, of each candidate among phis (cand, by ID below n), the
// candidates that have it among their arguments, each once: those of the
// value of ID i are list[idx[i]:idx[i+1]], in tables the Func's scratch
// keeps.
func candUsers(f *Func, phis []*Value, cand []bool, n int) (idx []int32, list []*Value) {
	sc := f.scr()
	idx = idTable(sc.phiIdx, n+1)
	listed := func(u *Value, i int) bool {
		a := u.Args[i]
		return a.ID < n && cand[a.ID] && !slices.Contains(u.Args[:i], a)
	}
	for _, u := range phis {
		if !cand[u.ID] {
			continue
		}
		for i, a := range u.Args {
			if listed(u, i) {
				idx[a.ID+1]++
			}
		}
	}
	for i := range n {
		idx[i+1] += idx[i]
	}
	list = idTable(sc.phiUsers, int(idx[n]))
	fill := idTable(sc.phiFill, n)
	for _, u := range phis {
		if !cand[u.ID] {
			continue
		}
		for i, a := range u.Args {
			if listed(u, i) {
				list[idx[a.ID]+fill[a.ID]] = u
				fill[a.ID]++
			}
		}
	}
	sc.phiIdx, sc.phiUsers, sc.phiFill = idx, list, fill
	return idx, list
}

// rematerializeUpvalues replaces each tagged phi of a captured binding
// (Value's Binding) that only merges reads of the binding's cell -- at
// entries, after calls, through other such phis -- with a read of the cell
// where the phi is. Native code's binding is its cell's value throughout:
// it assigns both, and reads the cell again after a call
// (builder.reloadUpvalues). Carried through a loop, such a phi held a
// register and its shadow another, and its loads at every entry
// stayed live; read again, it holds nothing until used, as a slot loaded
// at an entry does in mir. What unboxPhis made a number is no longer a
// tagged phi, and stays as it is.
//
// A phi of a local that copied the binding stays a phi, though all it
// merges are reads of the one cell: the binding may have been assigned
// since the copy, and the cell read where the phi is has the later value.
//
// It reports whether the sweep after it (Optimize's removeDead) runs:
// wherever the function has a tagged phi and reads a captured binding's
// cell, whether or not a phi was rewritten, so that what the rounds
// before left dead goes in every such function alike.
func rematerializeUpvalues(f *Func) bool {
	sc := f.scr()
	phis := sc.phis[:0]
	tagged := false
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op != OpPhi {
				break
			}
			if v.Type != Tagged {
				continue
			}
			tagged = true
			if v.Binding != 0 && !slices.ContainsFunc(v.Args, func(a *Value) bool { return bindingRead(a) != v.Binding }) {
				phis = append(phis, v)
			}
		}
	}
	sc.phis = phis[:0]
	if len(phis) == 0 {
		// Nothing to rewrite. The sweep after (Optimize) still runs where
		// the function has a tagged phi and reads a captured binding's
		// cell, as wherever a phi may be rewritten.
		return tagged && readsUpvalueCell(f)
	}
	// cand, by ID, is a phi's binding, or failed for one that stays, or
	// none.
	const none, failed = 0, -1
	cand := idTable(sc.upvalueCand, f.nextID)
	sc.upvalueCand = cand
	for _, v := range phis {
		cand[v.ID] = v.Binding
	}
	// One a loop header's state names, for a local that is the binding's
	// value, is there before the read would be.
	var prevBlk *Block
	for _, v := range phis {
		b := v.Block
		if b == prevBlk || b.Header == nil || b.PC < 0 {
			continue
		}
		prevBlk = b
		for _, h := range b.Header.All() {
			if h.Op == OpPhi && h.Block == b && h.ID < len(cand) && cand[h.ID] != none {
				cand[h.ID] = failed
			}
		}
	}
	// A phi that merges one that stays does too, until nothing changes.
	for changed := true; changed; {
		changed = false
		w := 0
		for _, v := range phis {
			if cand[v.ID] == failed {
				continue
			}
			if slices.ContainsFunc(v.Args, func(a *Value) bool { return a.Op == OpPhi && cand[a.ID] <= 0 }) {
				cand[v.ID], changed = failed, true
				continue
			}
			phis[w] = v
			w++
		}
		phis = phis[:w]
	}
	if len(phis) == 0 {
		// Swept all the same (Optimize): what the rounds left dead goes
		// wherever a phi may have been rewritten.
		return true
	}
	f.checkBindings("sinkLoopBoxes", phis)
	// Each phi of a cell's loads becomes a load of the cell itself, after
	// the block's phis, its users its own still: a load made beside it,
	// and every use rewritten, had walked every value and state of the
	// function for a few phis. It is numbered, and its uses counted, as
	// that load was -- after its cell, none until recount -- which the
	// passes after it read.
	prevBlk = nil
	for _, p := range phis {
		b := p.Block
		if b == prevBlk || p.ID >= len(cand) || cand[p.ID] <= 0 {
			continue
		}
		prevBlk = b
		var reads []*Value
		at := 0
		for at < len(b.Values) && b.Values[at].Op == OpPhi {
			v := b.Values[at]
			at++
			if v.ID >= len(cand) || cand[v.ID] <= 0 {
				continue
			}
			k := int(cand[v.ID] - 1)
			cell := f.alloc(Value{Op: OpUpvalueCell, Type: Source, Index: k / 2, Aux: k % 2, Block: b})
			v.Op, v.Args, v.Shadow, v.ID, v.Uses, v.Binding = OpLoadCell, f.refsOf(1), cell, f.nextID, 0, 0
			f.nextID++
			v.Args[0] = cell
			reads = f.appendValue(f.appendValue(reads, cell), v)
		}
		if len(reads) == 0 {
			continue
		}
		// The phis left, then the loads, then the rest.
		values := f.refsOf(len(b.Values) + len(reads)/2)[:0]
		for _, v := range b.Values[:at] {
			if v.Op == OpPhi {
				values = append(values, v)
			}
		}
		values = append(values, reads...)
		b.Values = append(values, b.Values[at:]...)
	}
	return true
}

// bindingRead is the binding (Value's Binding) whose cell v reads, or whose
// phi v is, or 0. An inlined callee's captured binding, whose cell the code
// reads anew each time (OpUpvalueCell's Aux 2 and 3), is none.
func bindingRead(v *Value) int32 {
	switch v.Op {
	case OpLoadCell:
		if c := v.Args[0]; c.Op == OpUpvalueCell && c.Aux < 2 {
			return int32(2*c.Index+c.Aux) + 1
		}
	case OpPhi:
		if v.Type == Tagged {
			return v.Binding
		}
	}
	return 0
}

// readsUpvalueCell reports whether f reads a captured binding's cell or a
// captured local's of its own (an OpLoadCell of an OpUpvalueCell of Aux
// 0 or 1).
func readsUpvalueCell(f *Func) bool {
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op == OpLoadCell && v.Args[0].Op == OpUpvalueCell && v.Args[0].Aux < 2 {
				return true
			}
		}
	}
	return false
}

// trivialPhi reports a phi whose arguments are one value, or itself.
func trivialPhi(phi *Value) bool {
	var same *Value
	for _, a := range phi.Args {
		if a == phi || a == same {
			continue
		}
		if same != nil {
			return false
		}
		same = a
	}
	return true
}

// rewriteSlotsChain is rewriteChain's rewrite of the slots of node nd's
// subtree: each value replaced, in place, with the end of its chain in
// subst. A node seen marks is done already; each is marked as it is
// done.
func rewriteSlotsChain(nd *slotNode, seen []bool, subst []*Value) {
	if seen[nd.id] {
		return
	}
	seen[nd.id] = true
	n := len(subst)
	for j, v := range nd.vals {
		if v.ID < n && subst[v.ID] != nil {
			for v.ID < n && subst[v.ID] != nil {
				v = subst[v.ID]
			}
			nd.vals[j] = v
		}
	}
	for _, kid := range nd.kids {
		rewriteSlotsChain(kid, seen, subst)
	}
}

// rewriteChain is rewrite of what subst says, by value ID, each value is
// replaced with, followed to its end: its walk with the look-up in line,
// at every value, operand and slot, where a call of a function's value,
// which cannot be, had been a third of the walk's time.
func rewriteChain(f *Func, subst []*Value, states bool) {
	n := len(subst)
	find := func(v *Value) *Value {
		for v.ID < n && subst[v.ID] != nil {
			v = subst[v.ID]
		}
		return v
	}
	if !states {
		for _, b := range f.Blocks {
			kept := b.Values[:0]
			for _, v := range b.Values {
				if v.ID < n && subst[v.ID] != nil {
					continue
				}
				for i, a := range v.Args {
					if a != nil && a.ID < n && subst[a.ID] != nil {
						v.Args[i] = find(a)
					}
				}
				if v.Op == OpLoadCell || v.Op == OpKept {
					v.Shadow = v.Args[0]
				}
				kept = append(kept, v)
			}
			b.Values = kept
			if b.Control != nil && b.Control.ID < n && subst[b.Control.ID] != nil {
				b.Control = find(b.Control)
			}
		}
		return
	}
	// A node of states' slots is rewritten once, for every state that has
	// it (rewriteSlotsChain).
	seen := f.bools(int(f.nextNode))
	for _, b := range f.Blocks {
		kept := b.Values[:0]
		// The guards of an instruction share its state, rewritten once.
		var last *FrameState
		for _, v := range b.Values {
			if v.ID < n && subst[v.ID] != nil {
				continue
			}
			for i, a := range v.Args {
				if a != nil && a.ID < n && subst[a.ID] != nil {
					v.Args[i] = find(a)
				}
			}
			if v.Op == OpLoadCell || v.Op == OpKept {
				v.Shadow = v.Args[0]
			}
			if v.State != last {
				if v.State != nil && v.State.slots != nil {
					rewriteSlotsChain(v.State.slots, seen, subst)
				}
				last = v.State
			}
			kept = append(kept, v)
		}
		b.Values = kept
		if b.Control != nil && b.Control.ID < n && subst[b.Control.ID] != nil {
			b.Control = find(b.Control)
		}
		if b.State != nil && b.State.slots != nil {
			rewriteSlotsChain(b.State.slots, seen, subst)
		}
		if b.Header != nil && b.Header.slots != nil {
			rewriteSlotsChain(b.Header.slots, seen, subst)
		}
	}
}

// rewrite replaces every use of a value with find's answer for it.
func rewrite(f *Func, find func(*Value) *Value) {
	seen := f.bools(int(f.nextNode))
	state := func(s *FrameState) {
		if s != nil {
			rewriteSlots(s, seen, find)
		}
	}
	for _, b := range f.Blocks {
		kept := b.Values[:0]
		// The guards of an instruction share its state, rewritten once.
		var last *FrameState
		for _, v := range b.Values {
			if find(v) != v {
				continue
			}
			for i, a := range v.Args {
				v.Args[i] = find(a)
			}
			if v.Op == OpLoadCell || v.Op == OpKept {
				v.Shadow = v.Args[0]
			}
			if v.State != last {
				state(v.State)
				last = v.State
			}
			kept = append(kept, v)
		}
		b.Values = kept
		if b.Control != nil {
			b.Control = find(b.Control)
		}
		state(b.State)
		state(b.Header)
	}
}

// keptLive is, by op, whether removeDead keeps a value of it whatever
// uses it: a guard, which may fail, and what has an effect -- a freeze, a
// Math.random(), a loop's mark, a heap's store, a table's or an
// accessor's callee, a cell's store, a for-in's end.
var keptLive = func() (t [1 << 8]bool) {
	for o := range t {
		op := Op(o)
		t[o] = op.isGuard() || op == OpFreeze || op == OpRandomF64 || op == OpLoopMark || op == OpHeapStore || op == OpTableCallee || op == OpAccessorFn ||
			op == OpCellNumStore || op == OpForInDone || op == OpJoinCheck
	}
	return t
}()

// removeDead deletes values nothing live uses. Guards that can fail,
// controls, and the frame states of exits, guards and loop headers are what
// keeps values live.
func removeDead(f *Func) bool {
	live := f.bools(f.nextID)
	work := f.scr().work[:0]
	// A node of states' slots is marked once for every state that shares it
	// (seen[nd.id]), which also deduplicates states sharing the same root.
	seen := f.bools(int(f.nextNode))
	var nstackBuf [16]*slotNode
	nstack := nstackBuf[:0]
	markState := func(s *FrameState) {
		if s == nil || s.slots == nil || seen[s.slots.id] {
			return
		}
		nd := s.slots
		seen[nd.id] = true
		if s.height == 0 {
			for _, x := range nd.vals {
				if x != nil && !live[x.ID] {
					live[x.ID] = true
					work = append(work, x)
				}
			}
			return
		}
		if s.height == 1 {
			for _, kid := range nd.kids {
				if seen[kid.id] {
					continue
				}
				seen[kid.id] = true
				for _, x := range kid.vals {
					if x != nil && !live[x.ID] {
						live[x.ID] = true
						work = append(work, x)
					}
				}
			}
			return
		}
		nstack = append(nstack[:0], nd)
		for len(nstack) > 0 {
			cur := nstack[len(nstack)-1]
			nstack = nstack[:len(nstack)-1]
			if len(cur.kids) == 0 {
				for _, x := range cur.vals {
					if x != nil && !live[x.ID] {
						live[x.ID] = true
						work = append(work, x)
					}
				}
			} else {
				for _, kid := range cur.kids {
					if !seen[kid.id] {
						seen[kid.id] = true
						nstack = append(nstack, kid)
					}
				}
			}
		}
	}
	for _, b := range f.Blocks {
		if c := b.Control; c != nil && !live[c.ID] {
			live[c.ID] = true
			work = append(work, c)
		}
		if b.State != nil {
			markState(b.State)
		}
		if b.Header != nil {
			markState(b.Header)
		}
		for _, v := range b.Values {
			// A Math.random() takes its number from the cache whether or
			// not the number is used, as the interpreter's does: both
			// take from the one cache, in the same order.
			if keptLive[v.Op] && !live[v.ID] {
				// A cell of a shape already checked is just an address.
				// Forwarding its load may have left nothing to read it.
				if v.Op == OpPropCell && v.Known && checksShape(v) {
					continue
				}
				live[v.ID] = true
				work = append(work, v)
			}
		}
	}
	leafOnly := f.maxSlotHeight == 0
	for len(work) > 0 {
		v := work[len(work)-1]
		work = work[:len(work)-1]
		for _, a := range v.Args {
			if a != nil && !live[a.ID] {
				live[a.ID] = true
				work = append(work, a)
			}
		}
		if s := v.State; s != nil && s.slots != nil && !seen[s.slots.id] {
			if leafOnly {
				nd := s.slots
				seen[nd.id] = true
				for _, x := range nd.vals {
					if x != nil && !live[x.ID] {
						live[x.ID] = true
						work = append(work, x)
					}
				}
			} else {
				markState(s)
			}
		}
	}
	f.scr().work = work[:0] // kept for the next round
	removed := false
	for _, b := range f.Blocks {
		vals := b.Values
		i := 0
		for i < len(vals) && live[vals[i].ID] {
			i++
		}
		if i == len(vals) {
			continue
		}
		removed = true
		for j := i + 1; j < len(vals); j++ {
			if v := vals[j]; live[v.ID] {
				vals[i] = v
				i++
			}
		}
		b.Values = vals[:i]
	}
	return removed
}

// recount recomputes every value's use count.
func recount(f *Func) {
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			v.Uses = 0
		}
	}
	// A state's slots are uses once for each value and block naming it:
	// its users are counted (refs, by state ID), the states listed the
	// first time each is met -- the guards of an instruction share its
	// state -- and their slots read once for every state that shares
	// them (slotWeights).
	refs := f.ints(f.nextState)
	states := f.scr().states[:0]
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			for _, a := range v.Args {
				if a != nil {
					a.Uses++
				}
			}
			if s := v.State; s != nil {
				if refs[s.id]++; refs[s.id] == 1 {
					states = append(states, s)
				}
			}
		}
		if c := b.Control; c != nil {
			c.Uses++
		}
		if s := b.State; s != nil {
			if refs[s.id]++; refs[s.id] == 1 {
				states = append(states, s)
			}
		}
		if s := b.Header; s != nil {
			if refs[s.id]++; refs[s.id] == 1 {
				states = append(states, s)
			}
		}
	}
	f.slotWeights(states, refs)
	clear(states)
	f.scr().states = states[:0]
}

// insertAfter places v in a's block right after a.
func insertAfter(f *Func, a, v *Value) {
	b := a.Block
	for i, w := range b.Values {
		if w == a {
			b.Values = f.appendValue(b.Values, nil)
			copy(b.Values[i+2:], b.Values[i+1:])
			b.Values[i+1] = v
			return
		}
	}
	panic("ssa: insertAfter: value not in its block")
}

// domTree is a function's dominator tree: each block's immediate dominator,
// by block ID, -1 for an entry block, whose dominator is the function's
// (virtual) start, -2 for one no entry reaches; and each block's interval
// in a depth-first walk of the tree, its first visit's number and its
// last's (pre, post), which an ancestor's encloses, for dominates to test
// -- linear in the blocks, where a bitset of each block's dominators had
// been quadratic: 65,600 statements' blocks had taken gigabytes.
type domTree struct {
	idom, pre, post []int
}

// dominators computes the dominator tree, by Cooper, Harvey and Kennedy's
// iteration over the blocks in reverse post-order, which their IDs are
// (Func.Blocks). A Func built in a workspace gets the workspace's one
// tree (Workspace's dom), which the next call overwrites: a tree is good
// until then, and every holder of it sees the next one, which is the same
// tree where the blocks have not changed: once the build is done, only
// escape analysis's dropping of entries changes them.
func dominators(f *Func) *domTree {
	var d *domTree
	if f.ws != nil {
		d = &f.ws.dom
		*d = domTree{}
	} else {
		d = new(domTree)
	}
	d.fill(f)
	return d
}

// fill makes d f's dominator tree (dominators).
func (d *domTree) fill(f *Func) {
	n := len(f.Blocks)
	d.idom = f.ints(n)
	for i := range d.idom {
		d.idom[i] = -2
	}
	for _, e := range f.Entries {
		d.idom[e.Block.ID] = -1
	}
	intersect := func(a, b int) int {
		for a != b {
			for a > b {
				a = d.idom[a]
			}
			for b > a {
				b = d.idom[b]
			}
		}
		return a
	}
	for changed := true; changed; {
		changed = false
		for _, b := range f.Blocks {
			if d.idom[b.ID] == -1 {
				continue
			}
			nd := -2
			for _, p := range b.Preds {
				switch {
				case d.idom[p.ID] == -2:
				case nd == -2:
					nd = p.ID
				default:
					nd = intersect(p.ID, nd)
				}
			}
			if nd != d.idom[b.ID] {
				d.idom[b.ID], changed = nd, true
			}
		}
	}
	// The tree's children, each block's first and the next of its
	// siblings, and the walk from each root: an entry's block, or one no
	// entry reaches, which dominates only itself.
	first, next, stack := f.ints(n), f.ints(n), f.ints(n)
	for i := range first {
		first[i] = -1
	}
	for id := n - 1; id >= 0; id-- {
		if up := d.idom[id]; up >= 0 {
			next[id], first[up] = first[up], id
		}
	}
	d.pre, d.post = f.ints(n), f.ints(n)
	clock := 0
	for root := range n {
		if d.idom[root] >= 0 {
			continue
		}
		// An explicit stack: a block is pushed on its first visit and
		// popped once its children are done (first[b] walked to -1).
		sp := 0
		stack[sp], sp = root, 1
		d.pre[root], clock = clock, clock+1
		for sp > 0 {
			b := stack[sp-1]
			if c := first[b]; c >= 0 {
				first[b] = next[c]
				d.pre[c], clock = clock, clock+1
				stack[sp], sp = c, sp+1
				continue
			}
			d.post[b], clock = clock, clock+1
			sp--
		}
	}
}

// DomOrder is the dominator tree's walk, by block ID: each block's place
// in its pre-order and in its post-order, from the entries' blocks -- a
// dominates b where a's pre-order place is at most b's and its post-order
// place at least b's (the backend's spill classes).
func (f *Func) DomOrder() (pre, post []int) {
	var d domTree
	d.fill(f)
	return d.pre, d.post
}

// dominates reports whether every path from an entry to b passes a.
func (d *domTree) dominates(a, b *Block) bool {
	return d.pre[a.ID] <= d.pre[b.ID] && d.post[b.ID] <= d.post[a.ID]
}
