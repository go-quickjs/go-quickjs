package vm

import "testing"

// A string has no property of its own at an index past its end, so the
// read goes on up String.prototype's chain (stringPast): a value or a
// getter there answers it, the getter's this the string itself in strict
// code, and so does a proxy put in the chain. Keys that are no array index
// go there as they always did, and a String object's own are its
// characters alone. Each answer is Node's.
const stringPastSrc = `
	var S = String.prototype, O = Object.prototype;
	function at(s, i) { return s[i] }
	function hot(s, i) { var v; for (var n = 0; n < 40; n++) v = at(s, i); return v }
	function having(o, k, d, f) {
		d.configurable = true;
		Object.defineProperty(o, k, d);
		try { return f() } catch (e) { return e.name } finally { delete o[k] }
	}
	function run() {
		var out = [];
		function put(...a) { out.push(a.join()) }
		put(hot("abc", 3), hot("abc", 7), hot("", 0), hot("日本", 2), hot("abc", 4294967294));
		having(O, 7, {value: "o"}, () => {
			put(hot("abc", 7), hot("abc", 2), hot("abcdefgh", 7), hot("日本", 7), hot("é1", 7), hot("abc", 8));
			put("abc"?.[7], "abc"["7"], Object("abc")[7], Reflect.get(Object("abc"), 7), 5[7]);
			put(7 in Object("abc"), 2 in Object("abc"), 3 in Object("abc"),
				Object.hasOwn("abc", 7), Object.hasOwn(Object("abc"), 2));
			var {7: a, 1: b, length: c} = "abc";
			put(a, b, c);
			having(S, 7, {value: "s"}, () => put(hot("abc", 7), 5[7]));
		});
		put(having(S, 7, {get() { "use strict"; return typeof this + this }}, () => hot("abc", 7)));
		put(having(S, 7, {get() { return typeof this + this.length }}, () => hot("abc", 7)));
		put(having(O, 7, {get() { throw new RangeError }}, () => hot("abc", 7)));
		put(having(O, 7, {set(v) {}}, () => String(hot("abc", 7))));
		put(having(S, 7, {value() { "use strict"; return this + "!" }}, () => "abc"[7]()));
		put(having(S, "-1", {value: "n"}, () => [hot("abc", -1), hot("abc", 1.5), hot("abc", -0)]));
		put(having(O, "1.5", {value: "f"}, () => [hot("abc", 1.5), hot("abc", -1)]));
		put(having(O, "2147483647", {value: "m"}, () => [hot("abc", 2147483647), hot("abc", 2147483646)]));
		put(having(O, "4294967295", {value: "b"}, () => [hot("abc", 4294967295), hot("abc", 4294967294)]));
		var seen = [];
		Object.setPrototypeOf(S, new Proxy(O, {get(t, k, v) {
			if (k !== "3") return Reflect.get(t, k, v);
			seen.push(typeof v);
			return "p";
		}}));
		var p = at("abc", 3), q = at("abc", 2);
		Object.setPrototypeOf(S, O);
		put(p, q, seen, hot("abc", 3));
		return out.join("|");
	}
`

const stringPastWant = ",,,,|o,c,h,o,o,|o,o,o,o,o|true,true,false,false,true|o,b,3|s,o|" +
	"stringabc|object3|RangeError|undefined|abc!|n,,a|f,|m,|b,|p,c,string,"

func TestStringReadPastEnd(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{false, true} {
		if _, got := regGoTableRuntime(t, stringPastSrc+"run()", native); got != stringPastWant {
			t.Errorf("native %v:\ngot  %s\nwant %s", native, got, stringPastWant)
		}
	}
}
