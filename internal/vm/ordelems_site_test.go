package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// siteRecordSrc makes objects at three spread sites whose sources change
// once the sites have settled (literalkeys.go): thenNone's samples have a
// record of three indices and its later objects none, thenSome's the
// reverse, and grows's samples a record of two indices and its later
// objects one of twelve. The last object of each site is then given an
// index, and run shows what each holds.
const siteRecordSrc = `
	var withIdx = {a: 1, 0: "x", 1: "y", 2: "z"}, noIdx = {a: 1, b: 2};
	var small = {a: 1, 0: 0, 1: 1}, large = {a: 1};
	for (var i = 0; i < 12; i++) large[i] = i;
	function thenNone(s) { return {...s} }
	function thenSome(s) { return {...s} }
	function grows(s) { return {...s} }
	function show(o) { var s = ""; for (var k in o) s += k + "=" + o[k] + ","; return s }
	var a = [], b = [], c = [];
	function run() {
		for (var j = 0; j < 40; j++) {
			a.push(thenNone(j < 20 ? withIdx : noIdx));
			b.push(thenSome(j < 20 ? noIdx : withIdx));
			c.push(grows(j < 20 ? small : large));
		}
		a[39][5] = "w"; b[39][7] = "v"; c[39][12] = 12;
		return [show(a[0]), show(a[30]), show(a[39]), show(b[0]), show(b[39]), show(c[19]), show(c[39]), JSON.stringify(c[39])].join("|");
	}
	run();`

// siteRecordWant is run's answer, the specification's.
const siteRecordWant = "0=x,1=y,2=z,a=1,|a=1,b=2,|5=w,a=1,b=2,|a=1,b=2,|0=x,1=y,2=z,7=v,a=1,|" +
	"0=0,1=1,a=1,|0=0,1=1,2=2,3=3,4=4,5=5,6=6,7=7,8=8,9=9,10=10,11=11,12=12,a=1,|" +
	`{"0":0,"1":1,"2":2,"3":3,"4":4,"5":5,"6":6,"7":7,"8":8,"9":9,"10":10,"11":11,"12":12,"a":1}`

// newObjectSiteOf is the cache entry of the first new_object of the
// global function name, its site's record (literalkeys.go).
func newObjectSiteOf(t testing.TB, r *Runtime, name string) *propCache {
	t.Helper()
	cl := r.objFn(globalObject(r, name)).closure
	if rc := cl.fn.RegCompiled(); rc != nil {
		for _, w := range rc.Code {
			if w.Op() == bytecode.RNewObject && int(w.C()) < len(cl.ic) {
				return &cl.ic[w.C()]
			}
		}
	}
	t.Fatalf("%s has no new_object", name)
	return nil
}

// A spread's site learns its objects' record as a {} site does, from its
// samples alone, and what its later objects hold changes only the room their
// records are made with: a later object of a site whose samples had a record
// of three indices has a record of room three from its first index, and none
// before; one of a site one of whose samples had none, a first store's room;
// one given thirteen indices by a site whose samples had two, a record that
// grew. Each answer is the specification's, with the native handlers and the
// Go table.
func TestSiteRecordLearnedFromSamples(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, nativeConfig(native))
			defer r.Close()
			v, err := r.Run(compileForTest(t, siteRecordSrc))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != siteRecordWant {
				t.Fatalf("got  %s\nwant %s", got, siteRecordWant)
			}
			if n := siteRecord(newObjectSiteOf(t, r, "thenNone")); n != 3 {
				t.Errorf("thenNone's site learned a record of %d, want 3", n)
			}
			a := r.objElems(globalObject(r, "a"))
			if o := a[30].Object(); r.objHasRecord(o) {
				t.Errorf("thenNone's object of no index unexpectedly has a record")
			}
			if i := recordInfoOf(r, a[39].Object()); !i.word || i.room != 3 {
				t.Errorf("thenNone's object given an index has record %+v, want one word's of room 3", i)
			}
			if n := siteRecord(newObjectSiteOf(t, r, "thenSome")); n != 0 {
				t.Errorf("thenSome's site learned a record of %d, want none", n)
			}
			b := r.objElems(globalObject(r, "b"))
			if i := recordInfoOf(r, b[39].Object()); !i.word || i.n != 4 || i.room != 3+1+recordFirstRoom {
				// A spread's record has the room of what it copied, and grows.
				t.Errorf("thenSome's object has record %+v, want one word's of room %d", i, 3+1+recordFirstRoom)
			}
			if n := siteRecord(newObjectSiteOf(t, r, "grows")); n != 2 {
				t.Errorf("grows's site learned a record of %d, want 2", n)
			}
			c := r.objElems(globalObject(r, "c"))
			if i := recordInfoOf(r, c[19].Object()); !i.word || i.n != 2 || i.room != 2 {
				t.Errorf("grows's object of two indices has record %+v, want one word's of room 2", i)
			}
			if o := c[39].Object(); !recordInBlock(r, o) || recordInfoOf(r, o).room < 13 {
				t.Errorf("grows's object of thirteen indices: record=%+v, want room >= 13", recordInfoOf(r, o))
			}
		})
	}
}
