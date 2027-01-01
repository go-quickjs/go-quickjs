package vm

import "testing"

// KI-101: exec of a global or sticky RegExp whose lastIndex cannot be
// written throws when it writes it, after the match, and leaves the legacy
// statics as they were, as the legacy RegExp features proposal orders it
// (UpdateLegacyRegExpStaticProperties after lastIndex's Set). Node updates
// them first: its RegExp.lastMatch is the failed call's match. This pins
// our answer until the divergence is decided.
func TestRegExpStaticsWhenLastIndexThrows(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const out = [];
		/(x)/.exec("x");
		const re = /(b)/g;
		Object.defineProperty(re, "lastIndex", {writable: false, value: 0});
		try { re.exec("abc") } catch (e) { out.push(e.constructor.name) }
		out.push(RegExp.lastMatch, RegExp.$1);
		const sticky = Object.freeze(/(c)/y);
		try { sticky.test("c") } catch (e) { out.push(e.constructor.name) }
		out.push(RegExp.lastMatch, RegExp.$1);
		out.join()`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "TypeError,x,x,TypeError,x,x"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
