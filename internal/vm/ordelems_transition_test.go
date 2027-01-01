package vm

import (
	"fmt"
	"testing"
)

// A layout's transition to its objects' record is found without asking its
// map of transitions where it is not the layout's first (recordChild): a
// root's first transition is most often by a name, the one a program
// first gave an object of its prototype. Objects of index keys alone that
// JSON.parse makes after an object of a name, and {} given an index after
// a {} given a name, take the root's record transition the objects before
// them took, and the parse places its values in the object's own room
// (objectWithIndices). A sweep makes the transition weak with the map's
// others, and the record taken again past a name taken again has it kept
// again.
func TestRecordTransitionPastTheFirst(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, nativeConfig(native))
			defer r.Close()
			v, err := r.Run(compileForTest(t, `
				JSON.parse('{"x":1}');
				var named = {}; named.x = 1;
				var parsed = JSON.parse('[{"3":1,"1":"x","2":true},{"3":2,"1":"y","2":false}]');
				function indexed(i) { var o = {}; o[i] = i; return o }
				var made = [indexed(0), indexed(5)];
				JSON.stringify(parsed) + JSON.stringify(made)`))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := r.strGo(v.String()), `[{"1":"x","2":true,"3":1},{"1":"y","2":false,"3":2}][{"0":0},{"5":5}]`; got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			parsed, made := r.objElems(globalObject(r, "parsed")), r.objElems(globalObject(r, "made"))
			check := func(what string, a, b Object) *shape {
				t.Helper()
				s := r.objShape(b)
				if r.objShape(a) != s || s.parent == nil {
					t.Fatalf("%s: the objects' layouts differ, or are no root's child", what)
				}
				if root := s.parent; root.next == s || root.recordChild() != s {
					countErrorf(t, "%s: the root's first transition is the record's (%v), or its record transition is not found (%p, want %p)", what, root.next == s, root.recordChild(), s)
				}
				return s
			}
			ps := check("JSON.parse", parsed[0].Object(), parsed[1].Object())
			if o := parsed[1].Object(); !recordInBlock(r, o) {
				countErrorf(t, "JSON.parse's object has its record apart")
			}
			ms := check("{} given an index", made[0].Object(), made[1].Object())
			// Of no object, the record's layouts are taken out of their roots,
			// which live, and made anew for the next.
			proots, mroots := ps.parent, ms.parent
			if _, err := r.Run(compileForTest(t, `parsed = made = 0`)); err != nil {
				t.Fatal(err)
			}
			r.turnCachesAway()
			r.heap.CollectMajor()
			for _, root := range []*shape{proots, mroots} {
				if !root.recordDead && root.recordChild() != nil {
					countErrorf(t, "a collection left a root its record transition")
				}
			}
			if _, err := r.Run(compileForTest(t, `
				JSON.parse('{"x":2}'); var again = {}; again.x = 1;
				parsed = [JSON.parse('{"3":1}'), JSON.parse('{"4":1}')]; made = [indexed(1), indexed(7)]`)); err != nil {
				t.Fatal(err)
			}
			parsed, made = r.objElems(globalObject(r, "parsed")), r.objElems(globalObject(r, "made"))
			check("JSON.parse after a collection", parsed[0].Object(), parsed[1].Object())
			check("{} given an index after a collection", made[0].Object(), made[1].Object())
		})
	}
}
