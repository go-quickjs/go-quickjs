// A sloppy function's simple parameters may share a name, whatever kind the
// function is; strict code's, a method's, an arrow's and those of a list that
// is not simple may not.
var kinds = ["function f", "function* f", "async function f", "async function* f"];
var evaluate = eval, log = [];
function compiled(src) { try { return typeof evaluate("(" + src + ")"); } catch (e) { return e.name; } }
function errors() {
	var out = [];
	for (var k of kinds) for (var src of [k + "(a, a) {}", k + "(a, b, a, b) {}", k + "(a, a) { 'use strict' }", k + "(a, a = 1) {}", k + "(a, ...a) {}", k + "(a, {a}) {}"]) out.push(src + ": " + compiled(src));
	for (var src of ["{ m(a, a) {} }", "{ async m(a, a) {} }", "{ async* m(a, a) {} }", "(a, a) => a", "async (a, a) => a", "class { async m(a, a) {} }", "async (a) => async function (b, b) {}"]) out.push(src + ": " + compiled(src));
	return out;
}
async function last(a, b, a) { return a + "/" + b + "/" + arguments.length; }
async function mapped(a, a) { a = "w"; var s = [...arguments].join(); arguments[1] = "x"; await 0; s += a; arguments[0] = "y"; return s + a; }
async function captured(a, a) { var f = () => a; await 0; a += 1; return f(); }
async function* generated(a, a) { yield a; a = 5; yield arguments[1]; yield arguments[0]; }
async function names(a, a) { function a() { return "f"; } return typeof a + arguments.length; }
async function all(i) {
	var r = [await last(i, 1, 2), await last(i), await mapped(1, 2), await mapped(1), await captured(1, i), await names(1, 2, 3)];
	for await (var v of generated(1, i)) r.push(v);
	return r.join(" ");
}
all(7).then(async v => { for (var i = 0; i < 40; i++) if (await all(7) != v) v = "round " + i; log.push(v); }).catch(e => log.push(String(e)));
