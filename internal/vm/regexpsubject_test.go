package vm

import "testing"

// An ASCII string matched against a pattern -- by each method that takes
// one -- is matched by its bytes and is not given code units, which would be
// twice its bytes for as long as it lived; one that is not ASCII is.
func TestRegExpASCIISubjectKeepsNoUnits(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		var names = ["exec", "test", "match", "matchAll", "search", "split", "replace", "replaceFn", "replace$", "sticky"]
		var subjects = names.map(n => n + " subject " + "x".repeat(40)), wide = "wide é subject"
		var fns = [s => /s(u)b/.exec(s), s => /sub/g.test(s), s => s.match(/\w+/g), s => [...s.matchAll(/b/g)],
			s => s.search(/ject/), s => s.split(/ /), s => s.replace(/s/g, "t"), s => s.replace(/s/g, m => m),
			s => s.replace(/(s)/g, "$1$1"), s => /x+/y.exec(s)]
		subjects.forEach((s, i) => fns[i](s)); /é/.test(wide)`)); err != nil {
		t.Fatal(err)
	}
	get := func(name string) Value { return r.objGetOwn(r.global, r.atoms.intern(name)).value() }
	subjects := get("subjects").Object()
	for i, v := range r.objElems(subjects) {
		if s := v.String(); r.strUnits(s) != nil {
			t.Errorf("subject %d, %q: given code units", i, r.strGo(s))
		}
	}
	if r.strUnits(get("wide").String()) == nil {
		t.Error("a subject not ASCII was matched without its code units")
	}
}
