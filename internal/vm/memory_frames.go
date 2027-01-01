package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// letGoOfDeadRegisters clears, in the frames of the functions under way, the
// registers none of them can read again: a variable not read any more, an
// argument its callee is done with, what a temporary was last. Each keeps what
// it held until the function writes it again or returns, which the program
// does not see but in its memory: under a limit, a script whose functions wait
// for one another, each done with something large, was stopped though what it
// could still use fit. So the measure asks for this before it finds a script
// over its limit.
//
// A frame of native code is left as it is, its values by the maps its code has
// of them (walkActiveStack), and so is one whose registers something but its
// code reads: typed code's, a debugger's, one whose locals a direct eval or
// the runtime reads by name (LocalReg), and one that has its arguments as
// passed. The innermost frame is too where no call it made shows: its pc is
// written as an instruction calls out, not at each.
//
// The registers below a call's window that hold its record (RFrameRecRegs) are
// gone through too: nothing is written there where Go's handlers make the call,
// and what the function had in them before stays. A record's words are addresses,
// which have no reference's tag.
//
// What a suspended generator or async function is done with goes as the
// measure's walk comes to it (letGoSuspended).
//
// It reports whether it cleared any.
func (r *Runtime) letGoOfDeadRegisters() (cleared bool) {
	if r.debug != nil {
		return false
	}
	native, ok := r.jitWindows()
	if !ok {
		return false
	}
	type window struct {
		wb, pc, below int
		// shown says f.arguments reads the parameters (legacyArguments).
		shown bool
	}
	// The frames of each code, whose liveness is worked out once for all.
	frames := map[*bytecode.RegCode][]window{}
	above := r.stackTop
	for i := r.frameDepth - 1; i >= 0; i-- {
		f := r.frameAt(i)
		if f.cl == nil || f.cl.reg == nil {
			continue
		}
		c := f.cl.reg
		wb := f.base - int(c.locals)
		// What a frame called from is its callee's from the callee's
		// window up.
		below := above
		above = min(above, wb)
		rc := c.rc
		if i == r.frameDepth-1 || f.pc == 0 || int(f.pc) > len(rc.Code) || !registersItsCodes(f.cl.fn, rc) ||
			f.cl.regTyped != nil && r.typedFrame(i) || native(f, wb) {
			continue
		}
		pc := int(f.pc) - 1
		switch w := regAt(c.code, pc); w.Op() {
		case bytecode.RCallW, bytecode.RCallWT, bytecode.RCallMW, bytecode.RCallMWT, bytecode.RNewW,
			bytecode.RCallSpread:
			// The window of the call under way, a built-in's arguments
			// where it is one.
			below = min(below, wb+int(w.A()))
		}
		frames[rc] = append(frames[rc], window{wb: wb, pc: pc, below: min(below, wb+rc.NumRegs), shown: r.nodeQuirks && !f.cl.fn.Strict})
	}
	for rc, ws := range frames {
		var pcs []int
		at := map[int]int{}
		for _, w := range ws {
			if _, ok := at[w.pc]; !ok {
				at[w.pc] = len(pcs)
				pcs = append(pcs, w.pc)
			}
		}
		live := rc.LiveRegs(pcs)
		if live == nil {
			continue
		}
		for _, w := range ws {
			set := live[at[w.pc]]
			from := 0
			if w.shown {
				from = 2 + rc.Params
			}
			for k := w.wb + from; k < w.below; k++ {
				reg := k - w.wb
				if set[reg/64]&(1<<(reg%64)) == 0 && heap.Value(r.stack[k]).IsHeapRef() {
					r.stack[k] = Undefined
					cleared = true
				}
			}
		}
	}
	return cleared
}

// registersItsCodes reports whether nothing but its code reads the registers
// of a frame of fn's, whose register code is rc.
func registersItsCodes(fn *bytecode.Function, rc *bytecode.RegCode) bool {
	return !rc.Typed && rc.LocalReg == nil && !rc.UsesArguments && !rc.ForwardsArguments && !rc.KeepsArgs && fn.Debug == nil
}

// suspendedAt is a place generators are suspended at.
type suspendedAt struct {
	rc *bytecode.RegCode
	pc uint32
}

// letGoSuspended clears, in the registers g keeps while it is suspended, those
// it cannot read again once it goes on, as letGoOfDeadRegisters does a
// frame's. A suspension keeps them all as they are.
func (m *memoryMeter) letGoSuspended(g *generator) {
	if !g.reg || g.state != genSuspendedYield || g.pc == 0 || g.cl == nil || g.cl.reg == nil || m.rt.debug != nil {
		return
	}
	c := g.cl.reg
	rc := c.rc
	if int(g.pc) > len(rc.Code) || !registersItsCodes(g.cl.fn, rc) {
		return
	}
	at := suspendedAt{rc, g.pc}
	live, ok := m.suspended[at]
	if !ok {
		if sets := rc.LiveRegs([]int{int(g.pc) - 1}); sets != nil {
			live = sets[0]
		}
		m.suspended[at] = live
	}
	if live == nil {
		return
	}
	from := int(c.genFrom)
	for reg := max(from, 2); reg < rc.NumRegs && reg-from < len(g.vals); reg++ {
		if live[reg/64]&(1<<(reg%64)) == 0 && heap.Value(g.vals[reg-from]).IsHeapRef() {
			g.vals[reg-from] = Undefined
		}
	}
}
