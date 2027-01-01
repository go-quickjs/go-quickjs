// Rootcheck lists the references of package vm that its Go code holds in
// Go's own heap over a call in which the engine's heap may be collected,
// where no root names them. The test of this package holds the list empty; a
// line's "// gcroot: reason" is the only exception.
//
// With -outside it lists those of the packages that use package vm.
//
//	go run ./internal/cmd/rootcheck [-tags quickjs_jit] [-words=false] [-why name] [-outside dir,...]
//	go run ./internal/cmd/rootcheck -args|-barriers|-names|-shares|-views|-elems|-layouts|-unread [-tags quickjs_jit]
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	dir := flag.String("dir", filepath.Join("internal", "vm"), "the package's directory")
	tags := flag.String("tags", "", "build tags")
	outside := flag.String("outside", "", "check the packages in these `directories`, with commas between, which use the package, and not the package itself")
	words := flag.Bool("words", true, "a word of the goroutine's stack is a root")
	why := flag.String("why", "", "print by which calls the function `name` reaches a collection")
	bars := flag.Bool("barriers", false, "list the writes into payloads and records of which no barrier is told, instead")
	shares := flag.Bool("shares", false, "list the writes into what a template's functions share, and the comparisons that take them for one, instead")
	of := flag.String("held", "", "print the calls over which the function `name` holds its parameters")
	views := flag.Bool("views", false, "list where a view of a string's text is kept, instead")
	elems := flag.Bool("elems", false, "list where a slice or a pointer into an object's elements or properties is used after a call that may replace them, instead")
	numbers := flag.Bool("made", false, "list the numbers made of references, which the stack's scan may not know, instead")
	idle := flag.Bool("uncovered", false, "list the functions outside that may have a reference with the runtime not taken, instead")
	frameless := flag.Bool("unread", false, "list what is in a variable alone over a collection that does not read the goroutine's stack, instead")
	above := flag.Bool("above", false, "list what is in a variable alone over an entry of the host's that may be the outermost, instead")
	toHost := flag.Bool("given", false, "list what the packages outside give the host that has no root of its own, instead")
	unplaced := flag.Bool("lost", false, "list the calls of which it is not known what they call, instead")
	inFields := flag.Bool("fields", false, "list the fields and variables outside that hold a reference, instead")
	names := flag.Bool("names", false, "list the writes of names into what the JIT keeps of which nobody is told, instead")
	layouts := flag.Bool("layouts", false, "list where a layout is kept for other objects without asking whether objects share it, instead")
	given := flag.Bool("args", false, "list the writes of a built-in into the arguments it is given, and those into a list that grows, instead")
	offs := flag.Bool("off", false, "list where the packages outside hold collections off while a script may run, instead")
	flag.Parse()
	var out []string
	if *outside != "" {
		out = strings.Split(*outside, ",")
	}
	p, err := loadAll(*dir, *tags, out...)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *idle {
		for _, f := range uncovered(p, vmRules()) {
			fmt.Println(f)
		}
		return
	}
	if *above {
		framed, err := framedCalls(p)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, u := range overOutermost(p, vmRules(), hostEntries, framed) {
			fmt.Println(u)
		}
		return
	}
	if *frameless {
		framed, err := framedCalls(p)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, u := range overUnread(p, vmRules(), framed) {
			if why := keptUnread[u.name]; why != "" {
				fmt.Printf("%s: %s: kept: %s\n", u.at, u.name, why)
				continue
			}
			fmt.Println(u)
		}
		return
	}
	if *offs {
		offs, _ := heldOff(p, vmRules())
		for f, l := range offs {
			for _, at := range l {
				fmt.Println(f, at)
			}
		}
		return
	}
	if *inFields {
		for _, f := range fields(p, vmRules()) {
			fmt.Println(f)
		}
		return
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
	if *names {
		r := vmNameRules()
		found, _ := checkNames(p, r)
		for _, u := range found {
			fmt.Println(nameLine(p, u))
		}
		unknown, unread := nameTypes(p, r)
		for _, l := range unknown {
			fmt.Println("a type with names in it that the rule does not know:", l)
		}
		for _, l := range unread {
			fmt.Println("a field of jitState that no collection reads, or that needs no reason:", l)
		}
		all, blind := namesUntold(p, r)
		for l, at := range blind {
			if nameTwice[l] == "" {
				fmt.Printf("%s: %s: the rule finds nothing without this\n", at, l)
			}
		}
		fmt.Println(all, "calls tell")
		return
	}
	if *bars {
		found, _ := checkBarriers(p, vmBarrierRules())
		for _, u := range found {
			fmt.Println(u.String(p))
		}
		return
	}
	if *layouts {
		found, _ := checkLayouts(p, vmLayoutRules())
		for _, f := range found {
			fmt.Println(f.String(p))
		}
		return
	}
	if *given {
		c := newArgChecker(p)
		found, all := c.checkArgs("NativeFunc")
		for _, w := range found {
			fmt.Println(w.String(p))
		}
		fmt.Println("of", all, "built-ins")
		found, all = c.checkGathered("heldList.values")
		for _, w := range found {
			fmt.Println(w.String(p))
		}
		fmt.Println("of", all, "functions that give a list that grows")
		return
	}
	if *views {
		found, _ := checkViews(p, vmViewRules())
		for _, f := range found {
			fmt.Println(f.String(p))
		}
		return
	}
	if *elems {
		found, _, c := checkStorage(p, vmStorageRules())
		for _, f := range found {
			fmt.Println(f.String(c))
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
	g, done := linked(p, r)
	l, n := g.lostCalls(), 0
	unset, hooks := g.unset()
	done()
	for _, f := range g.fns {
		n += len(f.calls)
	}
	// Each is taken for the host's code, so that it hides nothing.
	fmt.Fprintln(os.Stderr, len(l), "of", n, "calls of which it is not known what they call (-lost);", hooks, "of what nothing sets but a file that is not in the build")
	if *unplaced {
		for _, l := range append(l, unset...) {
			fmt.Println(l)
		}
		return
	}
	if *toHost {
		for _, g := range givenHosts(p, r, "main") {
			fmt.Println(g)
		}
		return
	}
	if *why != "" {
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
	for _, l := range bareUses(p, vmBare()) {
		fmt.Println(l)
	}
}

func set(names ...string) map[string]bool {
	m := map[string]bool{}
	for _, n := range names {
		m[n] = true
	}
	return m
}

// hostCode are the fields of package vm's that have code of the host's, which may call the
// runtime again: a collection may come as such a call ends (EntryGuard.exit). Those the
// public package gives code of its own, which calls the host's, are found by that.
var hostCode = set("Serialize", "Transfer", "Revive", "run")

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
			"jsonLayout",
			// What the packages outside have: a Value has a root of its own
			// (wrapValue, which alone makes one that names something), and so has
			// each reference of a HostPromise and a HostWork, what a ctxLeave
			// restores, and an Error's value, which is that of what was thrown.
			"quickjs.Value", "HostPromise", "HostWork", "quickjs.ctxLeave", "quickjs.Error",
			// The WebAssembly namespace, and the values an inspector's client was
			// given, are payloads the collector traces (TracePayload).
			"wasmjs.installation", "wasmjs.api", "inspector.session",
			// Code the debugger stopped, whose frames wait: what was thrown there is
			// held over the pause (debugThrow).
			"DebugPause", "DebugFrame"),
		safe: set("Float", "Int", "Bool",
			// These hold what they give until the built-in returns.
			"inspector.session.properties", "hostaccess.Pinned",
			"Runtime.setPair", "Runtime.openKeys", "Runtime.newTypedSource", "Runtime.newHeldList", "Runtime.IterateValues", "snapshot",
			// A module has the promise of its evaluation, whose payload this is.
			"Runtime.HoldModuleResult",
			// A leaf's arguments, which runs no script.
			"Runtime.jitLeafArgs",
			// A job, which the queue has, and then jobNow until it is over.
			"Runtime.newJob"),
		rootOf: map[string]string{"quickjs.Value": "root"},
		// The three or four values of a built-in's calls of its callback; the
		// last is the receiver.
		lists: set("elementArgs", "reduceArgs"),
		parts: set("iterState", "forInState", "zipState", "zipIter", "genRare", "disposeWalk", "disposeCapability", "usingScope"),
		through: set("Obj", "Str", "Sym", "Value.Object", "Value.String", "Value.HeapValue", "arg", "Grow", "Runtime.viewArrayLike",
			// A generator object's payload.
			"Runtime.generatorOf"),
		pins: set("Heap.PinValue", "Heap.PinRef", "Heap.PinRecord", "Heap.PinAtom", "Heap.PinAtoms", "Runtime.pinKeys",
			"Runtime.hold", "Runtime.holdComplete", "Runtime.holdValues", "Runtime.holdPayload", "Runtime.holdThrown",
			"Runtime.pinKey", "Runtime.HoldValue", "Runtime.HoldValues", "Runtime.HoldKeys", "Runtime.HoldUntil", "Handle.Set", "Runtime.objSetData", "Runtime.newObjWith", "Runtime.newStateWith", "Runtime.newShapedWith"),
		closes: set("Runtime.closeIterator", "Runtime.closeZip"),
		sinks: set("Runtime.callObject", "Runtime.callDirect", "Runtime.runReg", "Runtime.nativeRun", "Runtime.nativeLoop", "nativeEnter",
			"Runtime.safepointGC", "Runtime.PollGoGC", "Runtime.DrainJobs", "heap.Heap.Safepoint", "heap.Heap.SafepointAfter", "heap.Heap.CollectMajor", "heap.Heap.CollectMinor"),
		cut: set(
			// It keeps the call it is given on the argument stack; who calls has it
			// lead to a call that may collect whatever the callee is.
			"Runtime.checkInterruptCall",
			// A host's context or error is asked with collections held off, and what comes
			// after that does nothing, or panics (hostAnswered).
			"Runtime.ctxEnded", "Runtime.errText",
			// What is made without a frame runs no script (leafChecks).
			"leafStrRepeat", "leafStrPad",
			// A pool is of generators whose parameters bind without running any.
			"Runtime.jitFillGens",
			// The caches' check of the tests' builds.
			"Runtime.verifyPropCache",
			// It does something only where a panic or the goroutine's exit left a call into the
			// runtime, whose functions, and what they held or gave, are gone.
			"Runtime.hostLeave",
			// It closes the runtime after a panic, which goes on.
			"quickjs.Runtime.closeBroken"),
	}
}
