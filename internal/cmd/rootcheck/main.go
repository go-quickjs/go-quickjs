// Rootcheck lists the references of package vm that its Go code holds in
// Go's own heap over a call in which the engine's heap may be collected,
// where no root names them. The test of this package holds the list empty; a
// line's "// gcroot: reason" is the only exception.
//
// With -outside it lists those of the packages that use package vm.
//
// It ends with 1 where it has findings, unless -list says that the list alone is
// wanted, and with 2 where it could not look. What is to be read and no finding --
// the count of the calls of which it does not know what they call, -lost, -why, -held,
// -fields and -uncovered -- leaves it at 0. It reads one build and makes one list: what
// a change is held to is this package's test, of every build with QUICKJS_ROOTCHECK=all.
//
//	go run ./internal/cmd/rootcheck [-tags quickjs_jit] [-words=false] [-why name] [-outside dir,...] [-list]
//	go run ./internal/cmd/rootcheck -args|-barriers|-names|-shares|-views|-elems|-stores|-layouts|-scopes|-unread [-tags quickjs_jit] [-list]
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// listings are the modes whose lines are to be read and are no findings.
var listings = set("why", "held", "lost", "uncovered", "fields")

// ofOutside are the modes that ask of the packages -outside names, and find nothing
// without it.
var ofOutside = set("above", "off", "given", "uncovered", "fields")

// A report is what a run writes: its findings, which it counts, and what is beside them.
type report struct {
	out   io.Writer
	found int
}

// finds writes a finding, a line of it.
func (r *report) finds(line string) {
	r.found++
	fmt.Fprintln(r.out, line)
}

// says writes what is no finding.
func (r *report) says(what ...any) { fmt.Fprintln(r.out, what...) }

// run is rootcheck with the arguments args, and returns what it ends with: 0 where it
// finds nothing, 1 where it has findings, but for -list and the modes that are
// listings, and 2 where it could not look.
func run(args []string, out, errs io.Writer) int {
	flags := flag.NewFlagSet("rootcheck", flag.ContinueOnError)
	flags.SetOutput(errs)
	dir := flags.String("dir", filepath.Join("internal", "vm"), "the package's directory")
	tags := flags.String("tags", "", "build tags")
	outside := flags.String("outside", "", "check the packages in these `directories`, with commas between, which use the package, and not the package itself")
	words := flags.Bool("words", true, "a word of the goroutine's stack is a root")
	list := flags.Bool("list", false, "end with 0 whatever is found, for who wants the list alone")
	modes := map[string]bool{}
	for _, m := range []struct{ name, usage string }{
		{"barriers", "list the writes into payloads and records of which no barrier is told, instead"},
		{"shares", "list the writes into what a template's functions share, and the comparisons that take them for one, instead"},
		{"views", "list where a view of a string's text is kept, instead"},
		{"elems", "list where a slice or a pointer into an object's elements or properties is used after a call that may replace them, instead"},
		{"stores", "list where a slice of an object's elements, its properties or a map's entries is written to, here or by a function it is given to, and the collector is not told, instead"},
		{"made", "list the numbers made of references, which the stack's scan may not know, instead"},
		{"uncovered", "list the functions outside that may have a reference with the runtime not taken, instead (to be read: no findings)"},
		{"unread", "list what is in a variable alone over a collection that does not read the goroutine's stack, instead"},
		{"above", "list what is in a variable alone over an entry of the host's that may be the outermost, instead"},
		{"given", "list what the packages outside give the host that has no root of its own, instead"},
		{"lost", "list the calls of which it is not known what they call, instead (to be read: no findings)"},
		{"fields", "list the fields and variables outside that hold a reference, instead (to be read: no findings)"},
		{"names", "list the writes of names into what the JIT keeps of which nobody is told, instead"},
		{"layouts", "list where a layout is kept for other objects without asking whether objects share it, instead"},
		{"args", "list the writes of a built-in into the arguments it is given, and those into a list that grows, instead"},
		{"scopes", "list the built-ins, and what native code and the host call, that may leave something pinned or held as they return, instead"},
		{"off", "list where the packages outside hold collections off while a script may run, instead"},
	} {
		flags.BoolFunc(m.name, m.usage, func(v string) error {
			on, err := strconv.ParseBool(v)
			if delete(modes, m.name); on {
				modes[m.name] = true
			}
			return err
		})
	}
	of := ""
	for _, m := range []struct{ name, usage string }{
		{"why", "print by which calls the function `name` reaches a collection"},
		{"held", "print the calls over which the function `name` holds its parameters"},
	} {
		flags.Func(m.name, m.usage, func(v string) error {
			modes[m.name], of = true, v
			return nil
		})
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fails := func(what ...any) int {
		fmt.Fprintln(errs, append([]any{"rootcheck:"}, what...)...)
		return 2
	}
	if flags.NArg() != 0 {
		return fails("what is", strings.Join(flags.Args(), " "), "to be?")
	}
	if len(modes) > 1 {
		return fails("one of", strings.Join(slices.Sorted(maps.Keys(modes)), ", "), "at a time: each is a list of its own")
	}
	mode := ""
	for m := range modes {
		mode = m
	}
	var around []string
	if *outside != "" {
		around = strings.Split(*outside, ",")
	} else if ofOutside[mode] {
		return fails("-" + mode + " asks of the packages around package vm: name them with -outside")
	}
	p, err := loadAll(*dir, *tags, around...)
	if err != nil {
		return fails(err)
	}
	to := &report{out: out}
	if err := to.list(p, mode, of, *words, errs); err != nil {
		return fails(err)
	}
	if to.found == 0 || *list || listings[mode] {
		return 0
	}
	fmt.Fprintln(errs, "rootcheck:", to.found, "findings")
	return 1
}

// list writes what mode lists of p, "" for the references that Go's own memory holds over
// a collection. of is the function -why and -held ask of, words says whether the
// goroutine's stack is read, and errs is told of the calls of which it is not known what
// they call.
func (to *report) list(p *pkgInfo, mode, of string, words bool, errs io.Writer) error {
	r := vmRules()
	switch mode {
	case "uncovered":
		for _, f := range uncovered(p, r) {
			to.says(f)
		}
		return nil
	case "above", "unread":
		framed, err := framedCalls(p)
		if err != nil {
			return err
		}
		if mode == "above" {
			for _, u := range overOutermost(p, r, hostEntries, framed) {
				to.finds(u.String())
			}
			return nil
		}
		for _, u := range overUnread(p, r, framed) {
			if why := keptUnread[u.name]; why != "" {
				to.says(u.at+":", u.name+":", "kept:", why)
				continue
			}
			to.finds(u.String())
		}
		return nil
	case "off":
		offs, _ := heldOff(p, r)
		for _, f := range slices.Sorted(maps.Keys(offs)) {
			for _, at := range offs[f] {
				to.finds(f + " " + at)
			}
		}
		return nil
	case "fields":
		for _, f := range fields(p, r) {
			to.says(f)
		}
		return nil
	case "made":
		refs := set("Value", "Object", "String", "Symbol", "BigInt", "upvalue", "accessor", "Atom")
		for _, m := range numbersMade(p, refs) {
			to.says(m.String(p))
		}
		to.says("references made by arithmetic or of an address:")
		for _, m := range innerMade(p, refs) {
			to.says(m.String(p), "| key", innerKey(p, m))
		}
		to.says("those of them of which innerFar does not say where in its object they lead:")
		for _, m := range innerUnknown(p, map[string]bool{}) {
			to.finds(m.String(p))
		}
		to.says("numbers of records held over a collection:")
		l, all := numbersHeld(p, r)
		for _, h := range l {
			to.finds(h.String(p))
		}
		to.says("of", all, "variables")
		return nil
	case "names":
		r := vmNameRules()
		found, _ := checkNames(p, r)
		for _, u := range found {
			to.finds(nameLine(p, u))
		}
		unknown, unread := nameTypes(p, r)
		for _, l := range unknown {
			to.finds("a type with names in it that the rule does not know: " + l)
		}
		for _, l := range unread {
			to.finds("a field of jitState that no collection reads, or that needs no reason: " + l)
		}
		all, blind := namesUntold(p, r)
		for _, l := range slices.Sorted(maps.Keys(blind)) {
			if nameTwice[l] == "" {
				to.finds(fmt.Sprintf("%s: %s: the rule finds nothing without this", blind[l], l))
			}
		}
		to.says(all, "calls tell")
		return nil
	case "barriers":
		found, _ := checkBarriers(p, vmBarrierRules())
		for _, u := range found {
			to.finds(u.String(p))
		}
		return nil
	case "layouts":
		found, _ := checkLayouts(p, vmLayoutRules())
		for _, f := range found {
			to.finds(f.String(p))
		}
		return nil
	case "args":
		c := newArgChecker(p)
		found, all := c.checkArgs("NativeFunc")
		for _, w := range found {
			to.finds(w.String(p))
		}
		to.says("of", all, "built-ins")
		found, all = c.checkGathered("heldList.values")
		for _, w := range found {
			to.finds(w.String(p))
		}
		to.says("of", all, "functions that give a list that grows")
		return nil
	case "views":
		found, _ := checkViews(p, vmViewRules())
		for _, f := range found {
			to.finds(f.String(p))
		}
		return nil
	case "elems":
		found, _, c := checkStorage(p, vmStorageRules())
		for _, f := range found {
			to.finds(f.String(c))
		}
		return nil
	case "scopes":
		found, _ := checkScopes(p, vmScopeRules())
		for _, l := range found {
			to.finds(l.String(p))
		}
		return nil
	case "stores":
		_, _, sc := checkStorage(p, vmStorageRules())
		found, _, c := checkStores(p, sc, vmStoreRules())
		for _, f := range found {
			to.finds(f.String(p))
		}
		for n := range c.unknown {
			to.finds(fmt.Sprint("given a slice of storage, and what it does with it is not known: ", n))
		}
		return nil
	case "shares":
		found, _ := checkShares(p, vmShareRules())
		for _, f := range found {
			to.finds(f.String(p))
		}
		return nil
	}
	r.words = words
	g, done := linked(p, r)
	l, n := g.lostCalls(), 0
	unset, hooks := g.unset()
	done()
	known := false
	for _, f := range g.fns {
		n += len(f.calls)
		known = known || f.name == of
	}
	// Each is taken for the host's code, so that it hides nothing.
	fmt.Fprintln(errs, len(l), "of", n, "calls of which it is not known what they call (-lost);", hooks, "of what nothing sets but a file that is not in the build")
	if (mode == "why" || mode == "held") && !known {
		return fmt.Errorf("no function is called %q", of)
	}
	switch mode {
	case "lost":
		for _, l := range append(l, unset...) {
			to.says(l)
		}
	case "given":
		for _, g := range givenHosts(p, r, "main") {
			to.finds(g.String())
		}
	case "why":
		for _, f := range g.fns {
			if f.name == of {
				to.says(path(f))
			}
		}
	case "held":
		for _, l := range heldParams(p, r, of) {
			to.says(l)
		}
	default:
		for _, h := range check(p, r) {
			to.finds(h.String(p))
		}
		for _, l := range bareUses(p, vmBare()) {
			to.finds(l)
		}
	}
	return nil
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
