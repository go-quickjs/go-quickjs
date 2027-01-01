// Rootcheck lists the references of package vm that its Go code holds in
// Go's own heap over a call in which the engine's heap may be collected,
// where no root names them. The test of this package holds the list empty; a
// line's "// gcroot: reason" is the only exception.
//
//	go run ./internal/cmd/rootcheck [-tags quickjs_jit] [-words=false] [-why name]
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	dir := flag.String("dir", filepath.Join("internal", "vm"), "the package's directory")
	tags := flag.String("tags", "", "build tags")
	words := flag.Bool("words", true, "a word of the goroutine's stack is a root")
	why := flag.String("why", "", "print by which calls the function `name` reaches a collection")
	bars := flag.Bool("barriers", false, "list the writes into payloads and records of which no barrier is told, instead")
	shares := flag.Bool("shares", false, "list the writes into what a template's functions share, and the comparisons that take them for one, instead")
	of := flag.String("held", "", "print the calls over which the function `name` holds its parameters")
	views := flag.Bool("views", false, "list where a view of a string's text is kept, instead")
	numbers := flag.Bool("made", false, "list the numbers made of references, which the stack's scan may not know, instead")
	flag.Parse()
	p, err := load(*dir, *tags)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *numbers {
		refs := set("Value", "Object", "String", "Symbol", "BigInt", "upvalue", "accessor", "Atom")
		for _, m := range numbersMade(p, refs) {
			fmt.Println(m.String(p))
		}
		fmt.Println("references made by arithmetic or of an address:")
		for _, m := range innerMade(p, refs) {
			fmt.Println(m.String(p), "| key", innerKey(p, m))
		}
		fmt.Println("numbers of records held over a collection:")
		l, all := numbersHeld(p, vmRules())
		for _, h := range l {
			fmt.Println(h.String(p))
		}
		fmt.Println("of", all, "variables")
		return
	}
	if *bars {
		found, _ := checkBarriers(p, vmBarrierRules())
		for _, u := range found {
			fmt.Println(u.String(p))
		}
		return
	}
	if *views {
		found, _ := checkViews(p, vmViewRules())
		for _, f := range found {
			fmt.Println(f.String(p))
		}
		return
	}
	if *shares {
		found, _ := checkShares(p, vmShareRules())
		for _, f := range found {
			fmt.Println(f.String(p))
		}
		return
	}
	r := vmRules()
	r.words = *words
	if *why != "" {
		g := newGraph(p)
		g.link(r.sinks, r.cut)
		for _, f := range g.fns {
			if f.name == *why {
				fmt.Println(path(f))
			}
		}
		return
	}
	if *of != "" {
		for _, l := range heldParams(p, r, *of) {
			fmt.Println(l)
		}
		return
	}
	for _, h := range check(p, r) {
		fmt.Println(h.String(p))
	}
}

func set(names ...string) map[string]bool {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	return m
}

func vmRules() rules {
	return rules{
		refs: set("Value", "Object", "String", "Symbol", "BigInt", "upvalue", "accessor", "Atom"),
		rooted: set("Runtime", "Realm", "shape", "frame", "closure", "regCode", "Module", "jitState", "jitEntry",
			"atomTable", "nativeCtx", "moduleRecord", "funcData", "closureCode",
			// Compiled code: a collection closes what of it names the dead, but
			// what runs, whose references it visits.
			"jitRegEntry",
			// The interpreter's state, of frames and windows the collector reads.
			"regState", "nativeTypedCtx",
			// A callback and its this are arguments of the built-in that
			// calls it, which its frame has.
			"regCallback",
			// Caches: a collection clears what they have of the dead, and
			// the memory stays the cache's.
			"propCache", "regCallCache", "sharedEntry", "primEntry", "keyAtom", "shapeTree", "groupsLayout",
			// A layout's, which the encoder holds.
			"jsonLayout"),
		safe: set("Float", "Int", "Bool",
			// These hold what they give until the built-in returns.
			"Runtime.setPair", "Runtime.openKeys", "Runtime.newTypedSource", "Runtime.newHeldList", "snapshot",
			// A leaf's arguments, which runs no script.
			"Runtime.jitLeafArgs",
			// A job, which the queue has, and then activeJobs until it is over.
			"Runtime.newJob"),
		// The three or four values of a built-in's calls of its callback; the
		// last is the receiver.
		lists:   set("elementArgs", "reduceArgs"),
		parts:   set("iterState", "forInState", "zipState", "zipIter", "genRare", "disposeWalk", "disposeCapability", "usingScope"),
		through: set("Obj", "Str", "Sym", "Value.Object", "Value.String", "Value.HeapValue", "arg", "Grow", "Runtime.viewArrayLike"),
		pins: set("Heap.PinValue", "Heap.PinRef", "Heap.PinRecord", "Heap.PinAtom", "Heap.PinAtoms", "Runtime.pinKeys",
			"Runtime.hold", "Runtime.holdValues", "Runtime.holdPayload", "Runtime.holdThrown",
			"Runtime.pinKey", "Handle.Set", "Runtime.objSetData", "Runtime.newObjWith", "Runtime.newStateWith", "Runtime.newShapedWith"),
		closes: set("Runtime.closeIterator", "Runtime.closeZip"),
		sinks: set("Runtime.callObject", "Runtime.callDirect", "Runtime.runReg", "Runtime.nativeRun", "Runtime.nativeLoop",
			"Runtime.safepointGC", "Runtime.PollGoGC", "Runtime.DrainJobs", "heap.Heap.Safepoint", "heap.Heap.SafepointAfter", "heap.Heap.CollectMajor", "heap.Heap.CollectMinor"),
		cut: set("Runtime.tick", "Runtime.checkInterrupt", "Runtime.checkInterruptPoll", "Runtime.checkInterruptNow", "Runtime.checkInterruptWithin",
			// It keeps the call it is given on the argument stack; who calls has it
			// lead to a call that may collect whatever the callee is.
			"Runtime.checkInterruptCall", "Runtime.callSafepoint",
			"Runtime.measureMemory", "Runtime.describe", "Runtime.checkMemory",
			// Building code runs none.
			"regBuild",
			// What is made without a frame runs no script (leafChecks).
			"Runtime.pureCompare", "Runtime.pureInvoke", "leafStrRepeat", "leafStrPad",
			// A pool is of generators whose parameters bind without running any.
			"Runtime.jitFillGens",
			// What the debugger was sent runs where the script stands, between two
			// instructions; by type alone any func() might be it.
			"Runtime.DebugDrain",
			// The caches' check of the tests' builds.
			"Runtime.verifyPropCache"),
	}
}
