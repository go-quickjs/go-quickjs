package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestHeapRecordTablesPopulated verifies that Runtime registers shapes,
// realms, closureCode templates, modules, and regCode units into the engine
// heap's five RecordTables and maintains synchronized lookup slices.
func TestHeapRecordTablesPopulated(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	defer func() { r.Close(); r.ReleaseClosed() }()

	if r.Realm.recordID == 0 || r.realmByID(r.Realm.recordID) != r.Realm {
		t.Fatalf("primary realm record not registered: id=%d", r.Realm.recordID)
	}
	if r.Heap().RecordCount(heap.RecordShape) == 0 {
		t.Fatal("expected RecordShape entries after runtime initialization")
	}

	// Evaluate a script with a function and an object literal to populate
	// RecordTemplate, RecordCode, and shared RecordShape entries.
	v, err := r.Run(compileForTest(t, `function mk(a, b) { return { a, b } } mk(1, 2)`))
	if err != nil {
		t.Fatal(err)
	}
	obj := v.Object()
	if obj == 0 || r.objShape(obj) == nil || r.objShape(obj).recordID == 0 {
		t.Fatalf("literal object shape not registered: shape=%v", r.objShape(obj))
	}
	if r.shapeByID(r.objShape(obj).recordID) != r.objShape(obj) {
		t.Fatalf("shapeTable[%d] mismatch", r.objShape(obj).recordID)
	}

	fnVal, err := r.GetProp(Obj(r.global), r.Intern("mk"))
	if err != nil {
		t.Fatal(err)
	}
	cl := r.objFn(fnVal.Object()).closure
	cc := cl.closureCode
	if cc.recordID == 0 || r.templateByID(cc.recordID) != cc {
		t.Fatalf("closureCode template record not registered: id=%d", cc.recordID)
	}
	// The function's code, not cc.reg: a Go collection since the call has the
	// idle clock take that from the template (idleLook), which the
	// function's next run gives back.
	if c := firstReg(cl.fn); cc.codeRecordID == 0 || c == nil || r.codeByID(cc.codeRecordID) != c {
		t.Fatalf("regCode record not registered: codeRecordID=%d", cc.codeRecordID)
	}

	// Register a module and verify RecordModule registration.
	m := r.newModule("rec-test.js", compileForTest(t, `1`))
	if m.recordID == 0 || r.moduleByID(m.recordID) != m {
		t.Fatalf("module record not registered: id=%d", m.recordID)
	}
}

// TestHeapDroppedRealmRecord verifies that an unreferenced secondary Realm is
// marked dead and swept on major GC with its RecordRealm ID reused by a new
// realm, while the active primary Realm stays alive and keeps executing scripts.
func TestHeapDroppedRealmRecord(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	defer func() { r.Close(); r.ReleaseClosed() }()

	primaryID := r.Realm.recordID
	re2 := r.NewRealm()
	id2 := re2.recordID
	if id2 == 0 || id2 == primaryID {
		t.Fatalf("secondary realm id=%d, primary=%d", id2, primaryID)
	}

	// Without any root referencing re2, CollectMajor must kill and reclaim id2.
	r.Heap().CollectMajor()

	if r.Realm.recordDead || r.Realm.recordID != primaryID {
		t.Fatalf("primary realm died during CollectMajor: dead=%v id=%d", r.Realm.recordDead, r.Realm.recordID)
	}
	if !re2.recordDead || re2.recordID != 0 {
		t.Fatalf("dropped realm was not killed: dead=%v id=%d", re2.recordDead, re2.recordID)
	}
	if r.realmByID(id2) != nil {
		t.Fatalf("realmTable[%d] not cleared after KillRecord", id2)
	}

	// A new realm should reuse the freed record ID.
	re3 := r.NewRealm()
	if re3.recordID != id2 {
		t.Fatalf("reused realm ID = %d, want %d", re3.recordID, id2)
	}

	// Primary realm continues executing JavaScript cleanly.
	v, err := r.Run(compileForTest(t, `40 + 2`))
	if err != nil || v.Number() != 42 {
		t.Fatalf("primary realm post-GC eval = (%v, %v), want 42", v, err)
	}
}

// TestHeapHeldRealmRecord verifies that a secondary Realm referenced by a live
// heap FunctionHeader.Realm survives CollectMajor and is swept once that
// function is no longer rooted.
func TestHeapHeldRealmRecord(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	defer func() { r.Close(); r.ReleaseClosed() }()

	h := r.Heap()
	re2 := r.NewRealm()
	id2 := re2.recordID

	fnRef, err := h.AllocFunction(0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	h.FunctionHeader(fnRef).Realm = id2
	root := h.NewHostRoot(heap.ObjectValue(fnRef))

	h.CollectMajor()
	if re2.recordDead || re2.recordID != id2 {
		t.Fatalf("held realm died while FunctionHeader.Realm rooted it: dead=%v id=%d", re2.recordDead, re2.recordID)
	}

	h.ReleaseHostRoot(root)
	h.CollectMajor()
	if !re2.recordDead || re2.recordID != 0 {
		t.Fatalf("realm was not killed after releasing Function root: dead=%v id=%d", re2.recordDead, re2.recordID)
	}
}

// TestHeapShapeRecordParentAndTransitionSweep verifies that a live heap object
// pins its shape and parent chain across CollectMajor, while an unreferenced
// sibling transition is swept from the parent and marked recordDead.
func TestHeapShapeRecordParentAndTransitionSweep(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	defer func() { r.Close(); r.ReleaseClosed() }()

	h := r.Heap()
	rootShape := r.shapes.root(ClassObject)
	parent := rootShape.child(shapeEdge{key: r.Intern("parentKey"), flags: propDefault})
	keptChild := parent.child(shapeEdge{key: r.Intern("keptChildKey"), flags: propDefault})
	deadChild := parent.child(shapeEdge{key: r.Intern("deadChildKey"), flags: propDefault})

	if parent.recordID == 0 || keptChild.recordID == 0 || deadChild.recordID == 0 {
		t.Fatalf("expected non-zero shape record IDs: parent=%d kept=%d dead=%d",
			parent.recordID, keptChild.recordID, deadChild.recordID)
	}

	// Pin only keptChild via a heap object's ShapeID.
	objRef, err := h.AllocObject(keptChild.recordID, 0)
	if err != nil {
		t.Fatal(err)
	}
	hr := h.NewHostRoot(heap.ObjectValue(objRef))
	defer h.ReleaseHostRoot(hr)

	h.CollectMajor()

	if parent.recordDead || keptChild.recordDead {
		t.Fatalf("pinned shape or its parent died: parentDead=%v keptDead=%v", parent.recordDead, keptChild.recordDead)
	}
	if !deadChild.recordDead || deadChild.recordID != 0 {
		t.Fatalf("unreferenced sibling transition was not killed: dead=%v id=%d", deadChild.recordDead, deadChild.recordID)
	}
	// Parent's transition map must no longer point to the dead sibling.
	deadEdge := shapeEdge{key: r.Intern("deadChildKey"), flags: propDefault}.word()
	if parent.more[deadEdge] != nil {
		t.Fatalf("parent.more still references swept dead sibling")
	}
}

// TestHeapTemplateAndCodeRecordLifecycle verifies that a closureCode template
// and its attached regCode record survive while rooted by a RecordNumber value
// and are both swept once the root is released.
func TestHeapTemplateAndCodeRecordLifecycle(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	defer func() { r.Close(); r.ReleaseClosed() }()

	h := r.Heap()
	v, err := r.Run(compileForTest(t, `(function isolatedFn(x) { return x + 1 })`))
	if err != nil {
		t.Fatal(err)
	}
	// Invoke once so regCode is attached.
	if _, err := r.Call(v, Undefined, []Value{Float(41)}); err != nil {
		t.Fatal(err)
	}
	cc := r.objFn(v.Object()).closure.closureCode
	tid := cc.recordID
	cid := cc.codeRecordID
	if tid == 0 || cid == 0 {
		t.Fatalf("expected non-zero template/code record IDs, got tid=%d cid=%d", tid, cid)
	}
	codeRec := r.codeTable[cid]

	hr := h.NewHostRoot(heap.RecordValue(heap.RecordTemplate, tid))
	h.CollectMajor()
	if cc.recordDead || codeRec.recordDead {
		t.Fatalf("rooted template or code record died: ccDead=%v codeDead=%v", cc.recordDead, codeRec.recordDead)
	}

	h.ReleaseHostRoot(hr)
	h.CollectMajor()
	if !cc.recordDead || !codeRec.recordDead {
		t.Fatalf("unrooted template/code record not swept: ccDead=%v codeDead=%v", cc.recordDead, codeRec.recordDead)
	}
	if r.templateByID(tid) != nil || r.codeByID(cid) != nil {
		t.Fatalf("lookup table slots not cleared after KillRecord")
	}
}

// TestHeapVisitsKeysOnce has a collection visit the keys of a chain of layouts
// as often as there are layouts, not as often as they have keys.
// Its heaps are checked ones: a minor collection of any other is told of no name
// (heap.Visitor.SkipsAtoms).
func TestHeapVisitsKeysOnce(t *testing.T) {
	t.Parallel()
	setTestSwitch(t, func(c *testConfig) {
		checks := heapChecksDefault
		checks.Poison, checks.Leaves = true, false
		c.heapChecks = &checks
	})
	visits := func(layouts int, collect func(*heap.Heap)) int {
		src := strings.Builder{}
		src.WriteString("var kept = []; for (var i = 0; i < 200; i++) { var o = {}; kept.push(o); do { ")
		for i := range layouts {
			fmt.Fprintf(&src, "o.key%d = i; if (i <= %d) break; ", i, i)
		}
		src.WriteString("} while (false) }")
		r := newTestRuntime(t, Config{})
		r.heap.CollectMinor() // leaves the runtime's own layouts old
		if _, err := entryRun(t, r, src.String()); err != nil {
			t.Fatal(err)
		}
		n, visit := 0, r.heap.OnVisitAtom
		r.heap.OnVisitAtom = func(v *heap.Visitor, id uint32) {
			n++
			visit(v, id)
		}
		collect(r.heap)
		r.heap.OnVisitAtom = visit
		return n
	}
	for name, collect := range map[string]func(*heap.Heap){"minor": (*heap.Heap).CollectMinor, "major": (*heap.Heap).CollectMajor} {
		one, many := visits(1, collect), visits(101, collect)
		if n := many - one; n < 100 || n > 1000 {
			// Under GC stress the layouts are old before this one starts.
			countErrorf(t, "a %s collection visits %d more names for 100 more layouts, each of one key more", name, n)
		}
	}
}
