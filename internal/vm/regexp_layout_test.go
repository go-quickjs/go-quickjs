package vm

import "testing"

// TestRegExpLayoutOfAnotherObject calls the RegExp methods native code
// answers on an object that has a RegExp's prototype and its one property,
// lastIndex, with the same attributes, and so may have its layout, but is
// none: each throws as the interpreter has it.
func TestRegExpLayoutOfAnotherObject(t *testing.T) {
	t.Parallel()
	const src = `
var same = Object.create(RegExp.prototype);
Object.defineProperty(same, "lastIndex", {value: 0, writable: true, enumerable: false, configurable: false});
var exec = RegExp.prototype.exec, test = RegExp.prototype.test;
function answers(re, n) {
	var out = {};
	var ways = [
		() => exec.call(re, "xay"),
		() => test.call(re, "xay"),
		() => "xay".search(re),
		() => "xay".match(re),
		() => "xay".replace(re, "b"),
		() => "xay".split(re),
	];
	for (var i = 0; i < n; i++)
		for (var j = 0; j < ways.length; j++) {
			var r;
			try { r = String(ways[j]()); } catch (e) { r = e.name; }
			out[j + ":" + r] = 1;
		}
	return Object.keys(out).sort().join(" ");
}
answers(/a/, 400) + "|" + answers(same, 400) + "|" + answers(/a/, 400);
`
	const re = "0:a 1:true 2:1 3:a 4:xby 5:x,y"
	const other = "0:TypeError 1:TypeError 2:TypeError 3:TypeError 4:TypeError 5:TypeError"
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), re+"|"+other+"|"+re; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
