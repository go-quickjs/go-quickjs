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
	cl := globalObject(r, name).fn().closure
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
// samples alone, and what its later objects hold changes only where they
// are made: a site whose samples had a record of three indices makes each
// later object -- one with no index too -- with the room for three in its
// own allocation, which its first index store takes; a site one of whose
// samples had none makes its later objects with none, and their records
// apart; a site whose samples had a record of two makes a later object of
// twelve indices with room for two in its allocation, unused, and its
// record of twelve apart, an allocation of its own. Each answer is the
// specification's, with the native handlers and the Go table.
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
			if got := v.String().Go(); got != siteRecordWant {
				t.Fatalf("got  %s\nwant %s", got, siteRecordWant)
			}
			if n := siteRecord(newObjectSiteOf(t, r, "thenNone")); n != 3 {
				t.Errorf("thenNone's site learned a record of %d, want 3", n)
			}
			a := globalObject(r, "a").elemsOf()
			if o := a[30].Object(); o.hasRecord() || o.recBlock < 3 {
				t.Errorf("thenNone's object of no index: record %v, room %d; want none and room for 3", o.hasRecord(), o.recBlock)
			}
			if o := a[39].Object(); !recordInBlock(o) {
				t.Errorf("thenNone's object given an index has its record apart, room %d", o.recBlock)
			}
			if n := siteRecord(newObjectSiteOf(t, r, "thenSome")); n != 0 {
				t.Errorf("thenSome's site learned a record of %d, want none", n)
			}
			b := globalObject(r, "b").elemsOf()
			if o := b[39].Object(); o.recBlock != 0 || !o.hasRecord() || recordInBlock(o) {
				t.Errorf("thenSome's object: room %d, record %v, in its block %v; want no room and its record apart", o.recBlock, o.hasRecord(), recordInBlock(o))
			}
			if n := siteRecord(newObjectSiteOf(t, r, "grows")); n != 2 {
				t.Errorf("grows's site learned a record of %d, want 2", n)
			}
			c := globalObject(r, "c").elemsOf()
			if o := c[19].Object(); !recordInBlock(o) {
				t.Errorf("grows's object of two indices has its record apart, room %d", o.recBlock)
			}
			if o := c[39].Object(); o.recBlock != 2 || recordInBlock(o) || o.recRoom < 13 {
				t.Errorf("grows's object of thirteen indices: room %d, in its block %v, record's room %d; want 2, apart, 13 or more", o.recBlock, recordInBlock(o), o.recRoom)
			}
		})
	}
}
