package vm

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// vmRawPointerFields documents every struct field in internal/vm whose type
// contains uintptr or unsafe.Pointer, paired with its GC rule, of those in
// docs/engine-heap-design.md ("References outside the heap").
// An entry begins with the rule's name (vmRawPointerRules) and says why the
// field is good by it.
// Any new raw-address or pointer-hiding field added to internal/vm fails
// TestHeapInventory until it is explicitly audited and recorded here, and any
// stale entry whose field has been removed fails the test as well.
var vmRawPointerFields = map[string]string{
	"EntryGuard.prevG":     "none: the goroutine that had the frames before: a number, never followed",
	"runtimeTail.scanG":    "none: the goroutine that has the frames: a number, never followed",
	"runtimeTail.unlisted": "none: where calls of Go code return to, by number: never followed",
	// Core value & object representation
	// (Values, Strings, and Objects now live on Runtime.heap via 32-bit Refs.)
	"typedArrayData.data": "payload: Go slice backing address, refreshed on typedEpoch",
	// Strings & memos
	// Shapes, realms, caches & memory meter
	"shapeTree._":         "none: cache-line alignment padding",
	"jsonState.metOn":     "scoped: cycle-detection address set within JSON.stringify",
	"addrBits.page":       "scoped: cycle-detection address set during memory measurement, a page's number",
	"addrSet.odd":         "scoped: the same, of addresses not at a word",
	"meterPart.at":        "scoped: what a memory measurement has yet to visit; cleared after it, and so is each array the list has outgrown (run)",
	"meterKnown.typ":      "none: the address of a type's description, which nothing follows",
	"meterPlan.size":      "none: a type's size",
	"meterField.at":       "none: a field's offset",
	"Realm.templateCache": "swept: tagged-template site cache keyed by bytecode identity",
	"Runtime._":           "none: cache-line alignment padding",
	"Runtime.cursorAt":    "none: a loop cursor's state, which the cursor keeps; forgotten at each collection (sweepWeakCollections)",
	"Runtime.dateRoom":    "none: scratch space for date formatting",
	// Register & typed code descriptors
	"regCode.code":        "none: immutable bytecode slice base pointer",
	"regCode.aux":         "none: immutable bytecode auxiliary slice base pointer",
	"regTypedCode.floats": "none: immutable typed-code float constants pointer",
	"asmHeap.base":        "none: asm.js ArrayBuffer backing address",
	"asmHeap.len":         "none: asm.js ArrayBuffer byte length",
	"asmHeap.size":        "none: asm.js element byte width",
	// Native interpreter dispatcher & typed contexts (root/none, native code addresses)
	"nativeCtx._":             "none: struct alignment padding",
	"nativeCtx.ip":            "none: bytecode pointer",
	"nativeCtx.regs":          "none: value stack base pointer",
	"nativeCtx.table":         "none: native handler dispatch table",
	"nativeCtx.plainTable":    "none: unprofiled native handler dispatch table",
	"nativeCtx.ic":            "none: inline cache slice data pointer",
	"nativeCtx.goTable":       "none: Go exit handler table",
	"nativeCtx.slowTable":     "none: slow handler table",
	"nativeCtx.callH":         "none: rhCallW handler pointer",
	"nativeCtx.after":         "none: post-call handler pointer",
	"nativeCtx.cntExits":      "none: exit-count table pointer",
	"nativeCtx.enterAt":       "none: native entry code address",
	"nativeCtx.codeBase":      "none: register code base pointer",
	"nativeCtx.ccBase":        "none: closureCode base pointer",
	"nativeCtx.rcOff":         "none: regCode struct offset",
	"nativeCtx.rt":            "none: *Runtime pointer",
	"openIndex.missed":        "none: the address of a frame's list of open upvalues, compared and never followed",
	"nativeCtx.cl":            "root: active closure pointer",
	"nativeCtx.nf":            "none: next frame pointer",
	"nativeCtx.rc":            "none: *regCode pointer",
	"nativeCtx.polyEntries":   "none: propPoly entries pointer",
	"nativeCtx.emptyStr":      "none: immortal, EmptyString Ref",
	"nativeCtx.absentObj":     "root: Runtime.absentObj, visited by traceHeapRoots",
	"nativeCtx.setterNext":    "none: setterNext sentinel",
	"nativeCtx.dictShape":     "none: dictShape sentinel",
	"nativeCtx.typeofs":       "none: immortal, typeof strings base",
	"nativeCtx.funcType":      "none: immortal, typeof function",
	"nativeCtx.proxyType":     "none: immortal, typeof object/function",
	"nativeCtx.typedEpoch":    "none: typed-array buffer epoch pointer",
	"nativeCtx.protoStr":      "root: running realm String.prototype",
	"nativeCtx.protoNum":      "root: running realm Number.prototype",
	"nativeCtx.primProps":     "swept: realm primitive property cache",
	"nativeCtx.has":           "swept: realm hasCache",
	"nativeCtx.hasInst":       "root: running realm hasInstanceFn",
	"nativeCtx.callFn":        "root: running realm callFn",
	"nativeCtx.applyFn":       "root: running realm applyFn",
	"nativeCtx.reflect":       "root: running realm reflectConstructFn",
	"nativeCtx.reflectFn":     "none: native helper address",
	"nativeCtx.applyAt":       "none: native helper address",
	"nativeCtx.closureFn":     "none: native helper address",
	"nativeCtx.litFn":         "none: native helper address",
	"nativeCtx.builtinFn":     "none: native helper address",
	"nativeCtx.iterResFn":     "none: native helper address",
	"nativeCtx.callMissFn":    "none: native helper address",
	"nativeCtx.jitCallFn":     "none: native helper address",
	"nativeCtx.newFn":         "none: native helper address",
	"nativeCtx.superFn":       "none: native helper address",
	"nativeCtx.wb":            "none: write-barrier enabled flag address",
	"nativeCtx.tierAt":        "none: offset of a field in a closure's code",
	"testConfig.storeRef":     "none: write barrier routine address (tests)",
	"jitBreaks.ops":           "none: map key only, the address of a stack slot; tests' check",
	"restLayout.pool":         "none: Go pointer to a pool, whose Refs go at a collection (jitDrainRest)",
	"nativeCtx.storeRef":      "none: write barrier routine address",
	"nativeCtx.epoch":         "none: shape/prototype invalidation epoch address",
	"nativeCtx.countsAt":      "none: feedback counters pointer",
	"nativeCtx.tickAt":        "none: interrupt counter pointer",
	"nativeCtx.blAt":          "none: baseline trigger pointer",
	"nativeCtx.blPollAt":      "none: baseline poll pointer",
	"nativeCtx.blRet":         "none: baseline return address",
	"nativeCtx.blNext":        "none: baseline next address",
	"nativeCtx.blRoutines":    "none: baseline routine entry addresses",
	"nativeCtx.bridge":        "none: JIT bridge pointer",
	"nativeCtx.bridgeIn":      "none: JIT bridge entry address",
	"nativeCtx.jitCtx":        "none: JIT context pointer",
	"nativeCtx.jitL":          "none: JIT leaf-call context pointer",
	"nativeCtx.levelEnd":      "none: native level end address",
	"nativeCtx.fv":            "none: feedback vector pointer",
	"nativeCtx.miss":          "none: miss handler address",
	"nativeCtx.cc":            "none: call cache pointer",
	"nativeCtx.cageBase":      "none: engine-heap cage base address",
	"nativeCtx.rememberObj":   "none: StickyImmix object-barrier trampoline address",
	"nativeCtx.elemBarrier":   "none: StickyImmix element-barrier trampoline address",
	"nativeCtx.heapCursor":    "none: address of Runtime.heap young bump cursor for native allocation",
	"nativeCtx.heapLimit":     "none: address of Runtime.heap young bump limit for native allocation",
	"nativeTypedCtx.heapBase": "none: asm.js heap backing address",
	"nativeTypedCtx.heapLen":  "none: asm.js heap byte length",
	"nativeTable.addr":        "none: generated assembly handler block address",
	// JIT runtime state, bridges, frames, snapshots, parking & weak caches
	"blUse.at":                     "none: baseline code address",
	"jitBridgeEntry.e":             "none: JIT bridge entry address",
	"jitBridgeEntry.nc":            "none: nativeCtx pointer for bridge",
	"jitByCodeKey.env":             "scoped: the environment's number in a key of a map of one call (jitLearnedLive, jitInlinedLive), compared and never followed",
	"jitByCodeKey.fn":              "none: bytecodeFunc identity",
	"jitByCodeKey.pc":              "none: bytecode PC key",
	"jitByCodeKey.realm":           "scoped: the realm's Go address in a key of a map of one call, compared and never followed",
	"jitCallRealm.arrayIter":       "none: Go address of the runtime's arrayIter, in its jitState",
	"jitCallRealm.genIteration":    "none: Go address of genIteration in the Realm, which the realm beside it keeps",
	"jitChainLevel.callerStack":    "none: stack frame pointer",
	"jitChainLevel.callerWindow":   "none: stack window pointer",
	"jitChainLevel.stack":          "none: stack frame pointer",
	"jitChainLevel.window":         "none: stack window pointer",
	"jitCodeFields.jitBLOff":       "none: distance between two dispatch tables, not an address",
	"jitCodeFields.jitBLTypedOff":  "none: distance between two dispatch tables, not an address",
	"jitCodeFields.jitBLEntry":     "none: baseline entry code address",
	"jitCodeFields.jitBLMap":       "none: baseline pc-map pointer",
	"jitCodeFields.jitBLTypedMap":  "none: baseline typed pc-map pointer",
	"jitCallName.at":               "none: address of a call's description, which the code holds",
	"jitCallName.word":             "none: Go pointer to a word of a context",
	"jitCtxStub.next":              "none: JIT bridge stub chain pointer",
	"jitDrive.resume":              "none: native resume address",
	"jitFramePrice.cl":             "none: closure identity for the next compile's inlining estimate, compared and never followed",
	"jitHintSlot._":                "none: alignment padding",
	"jitHintSlot.fn":               "none: bytecodeFunc identity",
	"jitInLeft.resume":             "none: native resume address",
	"jitInLeft.site":               "none: deopt site address",
	"jitLazyAt.jitInL":             "none: lazy frame leaf-call context pointer",
	"jitLazyLevels.rootWin":        "none: root stack window pointer",
	"jitLazyPatch.at":              "none: patch target address",
	"jitLazyPatch.to":              "none: patched value/address",
	"jitLeafCreate.pool":           "none: Go address of a pool of the function's learning (jitEntry's creates), which the compile keeps (jitFeedback's pools)",
	"jitLink.body":                 "none: compiled code body address",
	"jitLink.entry":                "none: compiled code entry address",
	"jitLink.gen":                  "none: generation counter/address",
	"jitParkOp.off":                "none: parked slot byte offset",
	"jitParkOp.size":               "none: parked slot byte size",
	"jitParkSliceHeader.data":      "none: Go pointer, of a slice read where it lies",
	"jitParkSlot.at":               "none: Go pointer to a field of the parked entry or of what it learned",
	"jitParked.seen":               "scoped: parking walk cycle-detection set",
	"jitParked.weaks":              "none: Go pointers and weak pointers to Go memory, let go of as the parking ends",
	"jitRefList.walked":            "none: addresses of the structures one listing of a compile's references has walked, compared and never followed",
	"jitRegEntry.bridgeWord":       "none: JIT bridge word",
	"jitRegEntry.inEntry":          "none: native entry address",
	"jitRegExpRealm.protoPtr":      "none: immutable cage address of RegExp.prototype",
	"jitRegExpScratch.annexType":   "none: Go type descriptor address",
	"jitRegExpScratch.cageBase":    "none: immutable heap cage base address",
	"jitRegExpScratch.charStrings": "none: immutable 256-entry ASCII/Latin-1 char string table",
	"jitRegExpScratch.emptyStr":    "none: immortal, EmptyString Ref",
	"jitRegExpScratch.heapBump":    "none: Go address of heap bump cursor/limit pair",
	"jitRegExpScratch.leafFast":    "none: native routine address",
	"jitRegExpScratch.refillMatch": "none: native helper address",
	"jitRegExpScratch.shapeTable":  "none: Go address of runtime shapeTable slice header",
	"jitRegExpScratch.saveArr":     "scoped: the match's array, of the call under way; visited while a refill runs (traceJITRoots), and emptied by any other collection",
	"jitRegExpScratch.saveBack":    "none: saved return address",
	"jitRegExpScratch.saveCaps":    "none: saved capture slice pointer",
	"jitRegExpScratch.saveCtx":     "none: saved nativeCtx pointer",
	"jitRegExpScratch.saveFast":    "none: saved fast-matcher pointer",
	"jitRegExpScratch.saveGL":      "none: saved groupsLayout pointer",
	"jitRegExpScratch.saveGrp":     "scoped: the match's groups object, as saveArr",
	"jitRegExpScratch.saveRd":      "none: cached Go *regexpData pointer kept alive by saveRec",
	"jitRegExpScratch.saveRec":     "scoped: the call's RegExp, as saveArr",
	"jitRegExpScratch.saveSt":      "none: saved state pointer",
	"jitRegExpScratch.saveStrs":    "scoped: address of the bytes of the call's subject (saveSubj), written by each call before it reads it; no safepoint lies between",
	"jitRegExpScratch.saveSubj":    "scoped: the call's subject, as saveArr",
	"jitRegExpScratch.saveTv":      "scoped: the replacement, an operand of the call under way, written by each call before it reads it; no safepoint lies between, in a refill either",
	"jitRegExpScratch.saveVals":    "none: cached non-moving cage address of saveRec.Vals PropStore",
	"jitRegExpScratch.spansPtr":    "none: capture spans pointer",
	"jitRegJob.self":               "none: background compile job self-address",
	"jitRegLevel.back":             "none: return address",
	"jitRegLevel.stack":            "none: stack frame pointer",
	"jitRegLevel.window":           "none: stack window pointer",
	"jitRegRun.win":                "none: stack window pointer",
	"jitRegTop.region":             "none: stack region address",
	"jitRegTop.window":             "none: stack window pointer",
	"jitScanLevel.back":            "none: return address",
	"jitScanLevel.region":          "none: stack region address",
	"jitScanLevel.window":          "none: stack window pointer",
	"jitShared.global":             "root: the scope the contexts have (abi.Context's Global), visited in each (traceJITContext)",
	"jitShared.globalLex":          "root: the realm's lexical scope, as global (GlobalLex)",
	"jitShared.lexNames":           "none: Go pointer to a field of the Realm",
	"jitShared.realm":              "none: Go pointer to the Realm, compared and never followed",
	"jitShared.stackBase":          "none: value stack base pointer",
	"jitShared.strMethods":         "root: String.prototype, as global (StringMethods)",
	"jitSnapAnsBigIntCell.r0":      "none: Go address of a cell of the compile's (jitFeedback's allocCell), whose value is visited there",
	"jitSnapAnsBigString.r0":       "record: the realm's BigInt.prototype.toString (Realm.jitBigToString), held by the code too",
	"jitSnapAnsCellsPool.r0":       "none: Go address of the pool of the function's learning (jitEntry's cellsPool), which the compile keeps",
	"jitSnapAnsCreatePool.r0":      "none: Go address of a pool, as jitLeafCreate.pool",
	"jitSnapAnsFromCharCode.r0":    "record: the realm's String.fromCharCode (Realm.jitFromCharCode)",
	"jitSnapAnsGenNext.r0":         "record: the realm's %GeneratorPrototype%.next (Realm.genNextFn)",
	"jitSnapAnsHasCache.r0":        "none: Go address of a field of the Runtime",
	"jitSnapAnsHeap.r0":            "none: snapshot answer (asm.js heap base)",
	"jitSnapAnsIndexOf.r0":         "record: one of the realm's searches (Realm.jitSearches), held by the code too",
	"jitSnapAnsKeyAtoms.r0":        "none: snapshot answer (keyAtoms pointer)",
	"jitSnapAnsKeyAtoms.r1":        "none: snapshot answer (keyAtoms count)",
	"jitSnapAnsLeaf.r0":            "job: the callee, of the compile's copy of the call's cache; then the code's, with its holders",
	"jitSnapAnsMapNexts.r0":        "record: the realm's next functions of maps and sets (Realm.jitMapNexts)",
	"jitSnapAnsParseInt.r0":        "record: the realm's parseInt (Realm.jitParseInt), held by the code too",
	"jitSnapAnsStringCell.r0":      "none: Go address of a cell of the compile's, as jitSnapAnsBigIntCell.r0",
	"jitSnapAnsSubstring.r0":       "record: the realm's substring, slice, substr or charAt (Realm.jitSubstring and the fields beside it)",
	"jitSnapAnsTypeofCells.r0":     "none: immortal, snapshot answer (typeof cells address)",
	"jitSnapAnsViaLeaf.r0":         "record: the realm's Function.prototype.call (Realm.callFn), held by the code too",
	"jitSnapAnsViaLeaf.r1":         "job: the leaf called through it (jitCallsData's fns); then the code's, with its holders",
	"jitSnapAnsVirtualRoot.r0":     "none: Go address of a layout that the feedback has (jitVirtualRoot's root), whose record is visited there",
	"jitSnapAnsVirtualRoot.r1":     "job: the prototype the feedback has (jitVirtualRoot's proto); then the code's (keepVirtuals)",
	"jitSnapAnsWalkedCloseCell.r0": "none: Go address of a field of the Realm",
	"jitSnapRoot.leaves":           "job: callees of the compile's copies of call caches and learned leaves (jitCallsData's fns), or the realm's exec and test",
	"jitState.blAt":                "none: baseline code address",
	"jitState.calleeAsked":         "none: callee address for deopt/inquiry",
	"jitState.inCmpAt":             "none: inline compare code address",
	"jitState.inCmpGo":             "none: inline compare Go helper address",
	"jitState.inFail":              "none: inline failure code address",
	"jitState.inGoFast":            "none: inline fast Go helper address",
	"jitState.inNC":                "none: active nativeCtx pointer",
	"jitState.inStagedRoom":        "none: unused room after inStaged",
	"jitState.jitInL":              "none: active leaf-call context pointer",
	"jitState.levelRet":            "none: level return address",
	"jitState.takenFor":            "none: branch-taken target address",
	"stackWalk.expanded":           "none: the JIT's levels' windows, compared alone",
	"jitStretch.inNC":              "none: nativeCtx pointer for stretch",
	"jitStringScratch.cageBase":    "none: immutable heap cage base address",
	"jitStringScratch.emptyStr":    "none: immortal, EmptyString Ref",
	"jitStringScratch.partPtr":     "scoped: addresses of the bytes of the call's operands, written by each call before it reads them; no safepoint lies between",
	"jitStringScratch.refillStub":  "none: native refill stub address",
	"jitStringScratch.saveBack":    "none: saved return address",
	"jitStringScratch.saveCtx":     "none: saved nativeCtx pointer",
	"jitStringScratch.saveSt":      "none: saved state pointer",
	"jitStringScratch.slowAdd":     "none: slow-path helper address",
	"jitStringScratch.slowAppend":  "none: slow-path helper address",
	"jitStringScratch.slowConcat":  "none: slow-path helper address",
	"jitStringScratch.slowIndexOf": "none: slow-path helper address",
	"jitStringScratch.slowJoin":    "none: slow-path helper address",
	"jitTargetsData.copies":        "none: Go address of the runtime's copies, in its jitState",
	"jitUnwind.back":               "none: unwind return address",
	"jitViewLevel.region":          "none: level view stack region pointer",
	"jitViewLevel.window":          "none: level view stack window pointer",
	"jitViewRun.back":              "none: level view return address",
	"jitVirtualRoot.pool":          "none: Go address of a pool, compared and never followed; the compile keeps the pool",
	"jitWalked.stack":              "none: walked stack frame pointer",
	"jitWalked.window":             "none: walked stack window pointer",
	"jitWeakClosure.at":            "none: the closure's Go address, compared and never followed, with the weak pointer beside it",
	"jitWeakClosure.env":           "none: the environment's number, compared and never followed: another environment that has it has a call learn by its code, which the code checks",
	"jitWeakClosure.fn":            "none: bytecodeFunc identity",
	"jitWeakClosure.realm":         "none: the realm's Go address, compared and never followed, as env",
	"jitArrayIter.nextFns":         "record: the realm's %ArrayIteratorPrototype%.next",
	"jitArrayIter.nexts":           "record: the realm's %ArrayIteratorPrototype%, which holds next",
	"jitArrayIter.proto":           "record: the realm's Array.prototype",
	"jitArrayIter.valuesAt":        "record: the realm's Array.prototype, which holds values",
	"jitArrayIter.valuesFn":        "record: the realm's Array.prototype.values",
	// internal/regexp raw pointer/address fields
	"regexp.NativeFast.ASCIICode": "none: compiled ASCII matcher entry code address",
	"regexp.NativeFast.LitPtr":    "none: Go-owned literal bytes pointer (CopyGo)",
	"regexp.NativeFast.ReqLitPtr": "none: Go-owned required literal bytes pointer (CopyGo)",
	"regexp.NativeFast.WideCode":  "none: compiled UTF-16 matcher entry code address",
	"regexp.nativeCtx.caps":       "none: Go capture slice backing pointer",
	"regexp.nativeCtx.counters":   "none: Go loop-counter slice backing pointer",
	"regexp.nativeCtx.end":        "none: subject end address (CopyGo or critical-section BorrowGo)",
	"regexp.nativeCtx.marks":      "none: Go empty-match mark slice backing pointer",
	"regexp.nativeCtx.resume":     "none: native matcher resume code address",
	"regexp.nativeCtx.retAddr":    "none: native matcher return address",
	"regexp.nativeCtx.stackBase":  "none: Go backtrack stack base pointer",
	"regexp.nativeCtx.stackLimit": "none: Go backtrack stack limit pointer",
	"regexp.nativeCtx.subject":    "none: subject start address (CopyGo or critical-section BorrowGo)",
	// wasm/wasmjs raw pointer/address fields
}

// vmRawPointerRules are the rules an entry of vmRawPointerFields goes by: those
// of docs/engine-heap-design.md ("References outside the heap"), and none, for
// what needs no rule: an address of Go's memory, which Go keeps, a number that
// is not followed, or an immortal of the heap's.
var vmRawPointerRules = []string{"none", "payload", "record", "root", "swept", "cleared", "job", "scoped", "handle"}

// TestHeapInventory verifies docs/engine-heap-design.md's pointer-hiding
// inventory rule across internal/vm, internal/regexp, and wasm/wasmjs: every
// struct field across all non-test Go files (including JIT-tagged files) whose
// type contains uintptr or unsafe.Pointer must be explicitly listed in
// vmRawPointerFields with its collector rule, and every entry must correspond
// to an existing field.
func TestHeapInventory(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	found := make(map[string]string)

	var hasRawPtr func(expr ast.Expr) (string, bool)
	hasRawPtr = func(expr ast.Expr) (string, bool) {
		switch e := expr.(type) {
		case *ast.Ident:
			if e.Name == "uintptr" {
				return "uintptr", true
			}
		case *ast.SelectorExpr:
			if id, ok := e.X.(*ast.Ident); ok && id.Name == "unsafe" && e.Sel.Name == "Pointer" {
				return "unsafe.Pointer", true
			}
		case *ast.StarExpr:
			return hasRawPtr(e.X)
		case *ast.ArrayType:
			return hasRawPtr(e.Elt)
		case *ast.MapType:
			if k, ok := hasRawPtr(e.Key); ok {
				return k, true
			}
			return hasRawPtr(e.Value)
		case *ast.StructType:
			for _, f := range e.Fields.List {
				if k, ok := hasRawPtr(f.Type); ok {
					return k, true
				}
			}
		}
		return "", false
	}

	dirs := []struct {
		dir    string
		prefix string
	}{
		{".", ""},
		{filepath.Join("..", "regexp"), "regexp."},
		{filepath.Join("..", "..", "wasm", "wasmjs"), "wasmjs."},
	}
	for _, d := range dirs {
		entries, err := os.ReadDir(d.dir)
		if err != nil {
			t.Fatalf("os.ReadDir(%s): %v", d.dir, err)
		}
		for _, ent := range entries {
			name := ent.Name()
			if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			full := filepath.Join(d.dir, name)
			f, err := parser.ParseFile(fset, full, nil, 0)
			if err != nil {
				t.Fatalf("ParseFile(%s): %v", full, err)
			}
			for _, decl := range f.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.TYPE {
					continue
				}
				for _, spec := range gd.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					st, ok := ts.Type.(*ast.StructType)
					if !ok {
						continue
					}
					for _, field := range st.Fields.List {
						kind, raw := hasRawPtr(field.Type)
						if !raw {
							continue
						}
						if len(field.Names) == 0 {
							key := d.prefix + ts.Name.Name + ".<embedded>"
							found[key] = kind + " (" + full + ")"
							continue
						}
						for _, fn := range field.Names {
							key := d.prefix + ts.Name.Name + "." + fn.Name
							found[key] = kind + " (" + full + ")"
						}
					}
				}
			}
		}
	}

	var unlisted []string
	for key, info := range found {
		if _, ok := vmRawPointerFields[key]; !ok {
			unlisted = append(unlisted, key+" ["+info+"]")
		}
	}
	sort.Strings(unlisted)
	if len(unlisted) > 0 {
		t.Errorf("found %d undocumented uintptr/unsafe.Pointer struct fields:\n  %s",
			len(unlisted), strings.Join(unlisted, "\n  "))
	}

	for key, rule := range vmRawPointerFields {
		if name, reason, ok := strings.Cut(rule, ": "); !ok || reason == "" || !slices.Contains(vmRawPointerRules, name) {
			t.Errorf("%s: %q does not begin with one of the rules %v and a colon", key, rule, vmRawPointerRules)
		}
	}

	var stale []string
	for key := range vmRawPointerFields {
		if _, ok := found[key]; !ok {
			stale = append(stale, key)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		t.Errorf("found %d stale entries in vmRawPointerFields:\n  %s",
			len(stale), strings.Join(stale, "\n  "))
	}
	t.Logf("verified %d raw pointer/address struct fields across vm/regexp/wasmjs against inventory", len(found))
}
