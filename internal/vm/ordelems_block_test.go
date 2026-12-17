package vm

import (
	"fmt"
	"testing"
	"unsafe"
)

// recordInBlock reports whether o's record of one word has its values in
// the room o's own allocation carries for them (newRecordBlock).
func recordInBlock(o *Object) bool {
	if o.recBlock == 0 || !o.hasRecord() {
		return false
	}
	v := o.recordSlot()
	return recordWord(v) && v.ref == o.recordBlockAt()
}

// A {} site learns its objects' index keys as it learns their names: once
// it has, each object is made with the room for its record in its own
// allocation, which its first index store takes, with no allocation of its
// own; one sample with no record of one word -- the second object, the
// first a site samples -- and the site's objects carry none.
func TestRecordInObjectBlock(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, nativeConfig(native))
			defer r.Close()
			v, err := r.Run(compileForTest(t, propCreateBody+`
				function some(f) { var o = {}; o.x = 1; if (f) for (var i = 0; i < 6; i++) o[i * 2] = i; return o }
				var objs = [];
				for (var j = 0; j < 40; j++) objs.push(mk());
				var mixed = [some(true), some(false)];
				for (var j = 0; j < 40; j++) mixed.push(some(true));
				var bad = [];
				for (var j = 0; j < 40; j++) { var o = objs[j]; for (var k = 0; k < 10; k++) if (o[k] !== k) bad.push(j + ":" + k); }
				bad.join()`))
			if err != nil {
				t.Fatal(err)
			}
			if got := v.String().Go(); got != "" {
				t.Fatalf("values read back wrong: %s", got)
			}
			objs := globalObject(r, "objs").elemsOf()
			for _, k := range []int{8, 39} {
				o := objs[k].Object()
				if !recordInBlock(o) || o.valc != 11 || int(o.recRoom) != int(o.recBlock) || o.recBlock < 10 {
					t.Errorf("object %d: record in its block %v, names' room %d, record's %d of %d", k, recordInBlock(o), o.valc, o.recRoom, o.recBlock)
				}
			}
			if ic := emptySiteOf(t, r, "mk"); emptySiteRecord(ic) != 10 {
				t.Errorf("prop_create's site learned a record of %d, want 10", emptySiteRecord(ic))
			}
			mixed := globalObject(r, "mixed").elemsOf()
			if o := mixed[39].Object(); o.recBlock != 0 || recordInBlock(o) {
				t.Errorf("a site one of whose samples had no record made an object with room %d for one", o.recBlock)
			}
			if ic := emptySiteOf(t, r, "some"); emptySiteRecord(ic) != 0 {
				t.Errorf("the mixed site learned a record of %d, want none", emptySiteRecord(ic))
			}
		})
	}
}

// An object made with its record's room in its own allocation outgrows each
// apart: its names leave the room they had, and its record stays where it
// is; its record past the room it had moves apart, and the room is
// cleared, so that it holds no value the object no longer has.
func TestRecordBlockOutgrown(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, nativeConfig(native))
			defer r.Close()
			if _, err := r.Run(compileForTest(t, `
				function mk() { var o = {}; o.a = 1; for (var i = 0; i < 4; i++) o[i] = "v" + i; return o }
				for (var j = 0; j < 20; j++) mk();
				var names = mk(), more = mk();`)); err != nil {
				t.Fatal(err)
			}
			names, more := globalObject(r, "names"), globalObject(r, "more")
			if !recordInBlock(names) || !recordInBlock(more) {
				t.Fatalf("the learned site's objects have no record in their own allocations")
			}
			at, room := more.recordBlockAt(), int(more.recBlock)
			v, err := r.Run(compileForTest(t, `
				for (var k = 0; k < 30; k++) names["n" + k] = k;
				for (var k = 4; k < 40; k++) more[k] = "v" + k;
				var out = [];
				for (var k = 0; k < 4; k++) out.push(names[k]);
				out.push(names.n29, Object.keys(names).length, more[3], more[39], Object.keys(more).length);
				out.join()`))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := v.String().Go(), "v0,v1,v2,v3,29,35,v3,v39,41"; got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			if !recordInBlock(names) || names.flags&objInlineProps != 0 {
				t.Errorf("names: record in its block %v, names inline %v; want the record kept, the names moved", recordInBlock(names), names.flags&objInlineProps != 0)
			}
			if recordInBlock(more) {
				t.Errorf("more's record is in its block past its room")
			}
			for i, w := range unsafe.Slice((*Value)(at), room) {
				if w != (Value{}) {
					t.Errorf("more's room left %d holds %v", i, w)
					break
				}
			}
		})
	}
}
