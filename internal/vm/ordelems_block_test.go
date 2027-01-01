package vm

import (
	"fmt"
	"testing"
)

// recordInBlock reports whether o's index record is a compact engine-heap
// KindRecordWord object.
func recordInBlock(r *Runtime, o Object) bool {
	if !r.objHasRecord(o) {
		return false
	}
	ref, _ := r.recordRefOf(o)
	return r.isRecordWordRef(ref)
}

// A {} site learns its objects' index keys as it learns their names: once
// it has, each object's record of one word is made with the room it learned
// and never outgrown, where a first store's has room for sixteen; one sample
// with no record of one word -- the second object, the first a site samples
// -- and the site's objects have a first store's.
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
			if got := r.strGo(v.String()); got != "" {
				t.Fatalf("values read back wrong: %s", got)
			}
			objs := r.objElems(globalObject(r, "objs"))
			for _, k := range []int{8, 39} {
				o := objs[k].Object()
				if i := recordInfoOf(r, o); !i.word || i.room != 10 || r.objValc(o) != 11 {
					countErrorf(t, "object %d: record %+v, names' room %d; want one word's of room 10, and 11", k, i, r.objValc(o))
				}
			}
			if ic := emptySiteOf(t, r, "mk"); siteRecord(ic) != 10 {
				countErrorf(t, "prop_create's site learned a record of %d, want 10", siteRecord(ic))
			}
			if i := recordInfoOf(r, r.objElems(globalObject(r, "mixed"))[39].Object()); !i.word || i.room != recordFirstRoom {
				countErrorf(t, "a site one of whose samples had no record made an object with record %+v, want one word's of room %d", i, recordFirstRoom)
			}
			if ic := emptySiteOf(t, r, "some"); siteRecord(ic) != 0 {
				t.Errorf("the mixed site learned a record of %d, want none", siteRecord(ic))
			}
		})
	}
}

// An object with an index record outgrows its named properties and its index
// record independently while preserving every property and index value.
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
			if !recordInBlock(r, names) || !recordInBlock(r, more) {
				t.Fatalf("the learned site's objects have no word record")
			}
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
			if got, want := r.strGo(v.String()), "v0,v1,v2,v3,29,35,v3,v39,41"; got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			if !recordInBlock(r, names) || r.objFlags(names)&objInlineProps != 0 {
				t.Errorf("names: word record %v, names inline %v; want record kept, names moved", recordInBlock(r, names), r.objFlags(names)&objInlineProps != 0)
			}
			if info := recordInfoOf(r, more); !info.word || info.n != 40 || info.room < 40 {
				t.Errorf("more's record = %+v, want word record of 40", info)
			}
		})
	}
}
