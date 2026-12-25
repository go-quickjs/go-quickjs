// Functions made of parameters and a body given as strings, by Function and
// the three constructors like it. Each string is what it is alone: none may
// end the list or the body it is put in, and what goes on after such an end
// does not run.
var constructors = {
	Function: Function,
	GeneratorFunction: Object.getPrototypeOf(function* () {}).constructor,
	AsyncFunction: Object.getPrototypeOf(async function () {}).constructor,
	AsyncGeneratorFunction: Object.getPrototypeOf(async function* () {}).constructor,
};
// texts are the arguments of each, the body last.
var texts = [
	// Comments at a text's end end with it, and one may run over a comma.
	["a //", "return a"], ["a", "return a //"], ["a", "return a /* b */"], ["/*a", "b*/c", "return c"], ["a \u2028", "return a"],
	["a <!--", "return a"], ["a", "<!-- x\nreturn a"], ["a", "return a <!-- x"], ["a\n-->", "return a"], ["a", "--> x\nreturn a"], ["a", "\n--> x\nreturn a"], ["-->", ""],
	// Parameters of every form, and what may be in them and in the body.
	[], ["return 7"], ["a", "", "return a"], ["", "a", "return a"], ["a, b", "c", "return a + b"], ["a,", "return a"], ["...a", "return a.length"], ["...a,", ""], ["{a}, [b] = [1]", "return b"], ["a = ')'", "return a"], ["a = function (b) { return b }", "return typeof a"], ["a = (b, c) => { return ')' }", "return typeof a"],
	["a, a", "return a"], ["a, a", "'use strict'"], ["a = 1", "'use strict'"], ["{a}", "'use strict'"], ["a", "'use strict'; return this"], ["eval", "'use strict'"], ["", "return this === globalThis"],
	["", "return new.target"], ["a = new.target", "return a"], ["", "super.x"], ["a = super.x", ""], ["", "super()"], ["a = super()", ""],
	["await", "return 1"], ["a = await 1", ""], ["", "await 1"], ["yield", "return 1"], ["a = yield", ""], ["", "yield 1"], ["a = async () => await 1", ""],
	["", "return #x"], ["", "import.meta"], ["", "break"], ["", "let a; let a"], ["a", "let a"], ["#!x", ""], ["", "#!x"],
	// Texts that end where they are put in.
	["", "}), (globalThis.ran = 1), (function () {"], ["", "}); globalThis.ran = 1; (function () {"], ["", "}, globalThis.ran = 1, function () {"], ["", "}) + (function () {"], ["", "}) || (function () {"], ["", "}) && (function () {"], ["", "}).call(globalThis.ran = 1), (function () {"], ["", "}.x = function () {"], ["", "})(function () {"], ["", "}/x/{"], ["", "}) ? 1 : (function () {"], ["", "\u2028}), (function () {"], ["", "})\n(function () {"], ["", "}) || (() => { globalThis.ran = 1"], ["", "}), class { static {"],
	["", "}"], ["", "{"], ["", "})"], ["", "}), ("], ["", "}) }"], ["", "} /*"], ["", "} //"], ["", "return a /*"], ["", "return `"], ["", "function f() {}} function g() {"], ["", "\\u007d"],
	["a) {}, (globalThis.ran = 1), function (", ""], ["a) { return 7 }, function (", ""], ["a){", "}"], ["a){}), ((b", "return b"], ["a)", ""], ["a", "b) { //", ""], ["(a", ""], ["a =", ""], ["=>", ""],
	["a /*", "*/ return a"], ["a = 1 /*", "*/) {"], ["*/", "/*"], ["a = `", "`) { return a"], ["a = [", "]) {"], ["a = /[", "]/) {"],
];
function made(kind, args) {
	delete globalThis.ran;
	var out;
	try {
		var f = constructors[kind](...args), text = String(f);
		out = typeof f + " " + f.length + " " + f.name + " " + (Object.getPrototypeOf(f) === constructors[kind].prototype);
		var body = args.length ? args[args.length - 1] : "", params = args.slice(0, -1).join(",");
		if (!text.endsWith("function" + (/Gen/.test(kind) ? "*" : "") + " anonymous(" + params + "\n) {\n" + body + "\n}")) out += " with the text " + text;
		if (kind == "Function") out += " " + String(f(3, 4));
	} catch (e) {
		// The messages of texts that end where they are put in are V8's.
		out = e.name + (/Single function|arg string/i.exec(e.message) ? ": " + e.message.replace(/ \([^()]*\)$/, "") : "");
	}
	return out + ("ran" in globalThis ? ", and ran" : "");
}
function functionTexts() {
	var out = [];
	for (var args of texts) {
		var each = Object.keys(constructors).map(kind => made(kind, args));
		out.push(JSON.stringify(args) + ": " + (new Set(each).size == 1 ? each[0] : each.join(" | ")));
	}
	return out.join("\n");
}
