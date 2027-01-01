package nativegen

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// variant is a native dispatcher of an architecture: a table over the
// handlers, which a runtime picks through the native context's table
// pointer (ctx.table, R13 in the code). plain is the base: every handler,
// the entry and the exit stub, in the handlers' block, and its table. Any
// other variant overrides the handlers that differ, in a block of its own,
// and its table points at those and at plain's for every other operation,
// so that a handler is generated once and the binary holds no copy of a
// shared one.
type variant struct {
	// name says what the variant is for.
	name string
	// sym is the variant's part of its symbols' names, "" for plain's:
	// regNative<sym>Handlers, its own handlers' block; regNative<sym>Table,
	// its table; native<sym>TableAddr, the table's address for Go.
	sym string
	// build is the build constraint of the variant's file; plain's table
	// is in the handlers' file, which every build has. A variant's file is
	// never in the build that reads the layout (layoutTag), which must not
	// need what it generates.
	build string
	// tags are the build tags of the build the variant is made from the
	// layout of: its constraint's.
	tags []string
	// overrides are the operations whose handlers the variant has of its
	// own; an emitter's body for one tells the variant's (nativeGen.v).
	overrides []bytecode.ROp
	// own is, by architecture, the emitter of the variant's own handlers
	// where it has one of its own, in place of the architecture's (arch's
	// emit): handlers that each do the variant's part and go on in
	// plain's handler of their operation, through the table's slot for it
	// (slotPlain), so that plain's emitter knows nothing of them.
	own map[string]func(v *variant) (*block, error)
	// plainOps, where not nil, are the operations whose entries are
	// plain's handlers where the variant has none of its own: every other
	// entry is the exit stub. Nil: every operation's is plain's.
	plainOps []bytecode.ROp
	// typedOps says the variant's own handlers are typed operations,
	// which plain's order (handlerOps) does not have: typedNativeOps'.
	typedOps bool
	// blSlot says the variant's table has, last, the baseline table's
	// address (blSlotBL), which its handlers switch R13 to: the feedback
	// variant's.
	blSlot bool
	// owned says the variant is the calls baseline code makes itself
	// (nativeGen's owned): its table has, past its overrides', its blCont
	// routine (slotBLCont).
	owned bool
	// baseline says the variant's file has the baseline tier's table
	// (stencil.go), its block the resume stub, and its table, last, the
	// baseline table's address (blSlotBL): the feedback variant's.
	baseline bool
}

// jitBuild is the JIT's build constraint (internal/vm's jit.go and jit_*.go).
const jitBuild = "quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))"

// variants are the dispatchers, plain first.
//
//   - plain is the only one in builds without the JIT, and the one a
//     runtime that does not run the JIT uses in builds with it.
//   - feedback is the dispatcher of a runtime that runs the JIT, in builds
//     with it alone: its handlers record the JIT's feedback, every other
//     handler plain's. Its calls count the calls made at each call site
//     and its returns the function's runs, for the JIT's call frequencies,
//     its arithmetic and compares of two BigInts leave a site to Go
//     until it is marked as one that met them (feedback.go), and its
//     arithmetic, comparisons and bitwise operators OR the kinds of their
//     operands into the function's operand lattice (lattice.go).
//
// A mode's table -- the debugger's -- would be one more.
//   - typed is the dispatcher of typed register code (typed.go), in every
//     build but the layout's: its own handlers are the raw operations',
//     and its table has plain's handlers of the ordinary operations typed
//     code holds, the exit stub for every other.
var variants = []*variant{
	{name: "plain"},
	{name: "feedback", sym: "Feedback", build: jitBuild + " && !" + layoutTag, tags: []string{"quickjs_jit"},
		overrides: feedbackOps, baseline: true, blSlot: true},
	{name: "typed", sym: "Typed", build: "(amd64 || arm64) && !" + layoutTag, plainOps: bytecode.TypedTableOps(),
		overrides: typedNativeOps, typedOps: true},
	{name: "owned", sym: "Owned", build: jitBuild + " && !" + layoutTag, tags: []string{"quickjs_jit"},
		overrides: ownedOps, owned: true},
}

// ownedOps are the operations baseline code makes by the owned variant's
// handlers: the calls it enters at their callees' entry words, whose
// records return into its code.
var ownedOps = []bytecode.ROp{bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT, bytecode.RNewW}

// slotBLCont is the owned variant's table's slot of its blCont routine,
// past its overrides'.
func slotBLCont() int { return variantSlots + len(ownedOps) }

func init() {
	// Set here: the emitters read the variants (has), which their
	// initializer would then depend on.
	variants[1].own = map[string]func(*variant) (*block, error){"amd64": feedbackAMD64, "arm64": feedbackARM64}
	variants[2].own = map[string]func(*variant) (*block, error){"amd64": typedAMD64, "arm64": typedARM64}
	variants[3].own = map[string]func(*variant) (*block, error){"amd64": ownedAMD64, "arm64": ownedARM64}
}

// plain is the base variant.
var plain = variants[0]

// has reports whether v's own block has op's handler: plain's has every
// handler, another variant's its overrides.
func (v *variant) has(op bytecode.ROp) bool {
	return v == plain || slices.Contains(v.overrides, op)
}

// A variant's table has, after the operations' entries, slots for what
// its own handlers jump to in plain's block, which a jump from one block
// to another cannot reach by a displacement the block's bytes hold: the
// exit stub and the exit to nativeRun (exitRet). A jump to another of
// plain's handlers goes through that operation's own entry; and past
// these, one slot for each of its overrides, plain's handler of that
// operation, which its own handler of it may go on in (slotPlain).
const (
	slotExit = 256 + iota
	slotExitRet
	variantSlots
)

// slotPlain is the slot of v's table that holds plain's handler of op,
// one of v's overrides.
func (v *variant) slotPlain(op bytecode.ROp) int {
	i := slices.Index(v.overrides, op)
	if i < 0 {
		panic("nativegen: " + op.String() + " is not one of " + v.name + "'s overrides")
	}
	return variantSlots + i
}

// tableSize is the size in bytes of v's table.
func (v *variant) tableSize() int {
	if v == plain {
		return 8 * (256 + len(megaEntryOps))
	}
	n := variantSlots + len(v.overrides)
	if v.blSlot {
		n++
	}
	if v.owned {
		n++
	}
	return 8 * n
}

// Slot is a table entry: an offset in the variant's own block, or in
// plain's; or, where Sym is set, that symbol's address, a table's.
type Slot struct {
	Own bool
	Off int
	Sym string
	// In, where set, is the block the offset is in, by its symbol, in
	// place of the variant's or plain's: a table of one variant's file
	// that holds another's handlers.
	In string
}

// table is v's table, plain's block p and v's own b.
func (v *variant) table(p, b *block) []Slot {
	if v == plain {
		t := make([]Slot, 256)
		for op := range t {
			t[op] = Slot{Off: p.entry(bytecode.ROp(op))}
		}
		return t
	}
	t := make([]Slot, variantSlots, variantSlots+len(v.overrides))
	for op := range 256 {
		if o, ok := b.at[bytecode.ROp(op)]; ok && (v.typedOps || v.owned || p.entry(bytecode.ROp(op)) != p.exit) {
			t[op] = Slot{Own: true, Off: o}
		} else if v.plainOps != nil && !slices.Contains(v.plainOps, bytecode.ROp(op)) {
			t[op] = Slot{Off: p.exit}
		} else {
			t[op] = Slot{Off: p.entry(bytecode.ROp(op))}
		}
	}
	t[slotExit] = Slot{Off: p.exit}
	t[slotExitRet] = Slot{Off: p.exitRet}
	for _, op := range v.overrides {
		t = append(t, Slot{Off: p.entry(op)})
	}
	if v.blSlot {
		t = append(t, Slot{Sym: "regNativeBaselineTable"})
	}
	if v.owned {
		t = append(t, Slot{Own: true, Off: b.blCont})
	}
	return t
}

// typedVariant is the typed dispatcher's variant.
func typedVariant() *variant {
	for _, v := range variants {
		if v.typedOps {
			return v
		}
	}
	panic("nativegen: no typed variant")
}

// The typed baseline table (typedBaselineTable): every operation's entry
// the typed resume stub, then the typed table's slots past its
// operations', from typedBLHandlerBase each operation's entry of the
// typed table -- what the baseline code's misses and handler runs jump
// through -- and last the typed table's address, the one a frame goes
// back to where its template's typed baseline code is gone.
func typedBLHandlerBase() int { return typedVariant().tableSize() / 8 }

func typedBLSlotInterp() int { return typedBLHandlerBase() + 256 }

// typedBaselineTable is the typed baseline table of tt, the typed
// variant's table, resume its entries' resume stub.
func typedBaselineTable(tt []Slot, resume Slot) []Slot {
	bt := make([]Slot, 0, typedBLSlotInterp()+1)
	for range 256 {
		bt = append(bt, resume)
	}
	bt = append(bt, tt[256:]...)
	bt = append(bt, tt[:256]...)
	bt = append(bt, Slot{Sym: "regNativeTypedTable"})
	return bt
}

// baselineTable is the baseline table (stencil.go) of t, the feedback
// variant's table, its operations' entries resume, interp the table a
// frame whose template's baseline code is gone goes back to: the feedback
// one.
func baselineTable(t []Slot, resume Slot, interpTable string) []Slot {
	bt := make([]Slot, 0, blSlotInterp()+1)
	for range 256 {
		bt = append(bt, resume)
	}
	bt = append(bt, t[256:]...)
	bt = append(bt, t[:256]...)
	bt = append(bt, Slot{Sym: interpTable})
	return bt
}

// HasJIT reports whether a build for goos and goarch with the quickjs_jit
// tag has the JIT, and so the feedback dispatcher.
func HasJIT(goos, goarch string) bool {
	return holds(jitBuild, goarch, goos, []string{"quickjs_jit"})
}
