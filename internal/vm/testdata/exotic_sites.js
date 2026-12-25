// Sites that go by an object's layout, asked of String objects, typed arrays
// and arguments objects, which answer some keys themselves whatever their
// layout, beside functions and plain objects: reads of names and lengths, by
// a name and by a key, object patterns' rests and spreads, private members
// on objects a constructor gives back, stores by a key, and the same keys
// once Object.prototype has them too, writable and not. exotic_sites.want is
// what each answers.
var sym = Symbol("s");
function sloppyArgs(a, b) { return arguments }
function strictArgs(a, b) { "use strict"; return arguments }
var big = {};
for (var i = 0; i < 40; i++) big["b" + i] = i;
// Of each maker, objects of one set of named properties and other indices.
var makers = {
	string: i => new String("abc".slice(0, 1 + i % 3)),
	stringNamed: i => Object.assign(new String("xy" + i % 2), { ka: i, name: "s" + i }),
	bytes: i => new Uint8Array([i, i + 1, i + 2].slice(0, 1 + i % 3)),
	doubles: i => Object.assign(new Float64Array([i + 0.5]), { ka: i, name: "t" + i, [sym]: i }),
	gone: i => { var t = Object.assign(new Uint8Array(3), { ka: i }); t.buffer.transfer(); return t },
	args: i => i % 2 ? sloppyArgs(i, 2, 3) : sloppyArgs(i),
	argsNamed: i => Object.assign(sloppyArgs(i, 2), { ka: i, name: "a" + i }),
	strictArgs: i => Object.assign(strictArgs(i), { ka: i, [sym]: i }),
	argsLess: i => { var o = sloppyArgs(i, 2); delete o.length; delete o[0]; return o },
	stringBig: i => Object.assign(new String("ab"), big, { ka: i }),
	bytesBig: i => Object.assign(new Uint8Array(2), big, { ka: i }),
	argsBig: i => Object.assign(sloppyArgs(i), big, { ka: i }),
	bytesLength: i => Object.defineProperty(new Uint8Array(2), "length", { value: i + 7, writable: true, configurable: true }),
	argsHeir: i => Object.assign(Object.create(sloppyArgs(i, 2)), { kb: i }),
	fn: i => function f(a, b) {},
	fnNamed: i => Object.assign(function (a) {}, { ka: i }),
	fnBare: i => { var f = function g(a) {}; delete f.name; delete f.length; return f },
	array: i => Object.assign([i, i + 1], { ka: i }),
	object: i => ({ ka: i, name: "o" + i, length: i, 1: "one" }),
};
// What show leaves out: what every function or arguments object has, and
// all but the first of big's.
function hidden(k) { return k === "caller" || k === "prototype" || k === Symbol.iterator || typeof k === "string" && /^b[1-9]/.test(k) }
function show(v) {
	if (v === null || typeof v !== "object" && typeof v !== "function") return typeof v === "symbol" ? "symbol" : typeof v === "string" ? "'" + v + "'" : String(v);
	return "{" + Reflect.ownKeys(v).filter(k => !hidden(k)).map(k => {
		var d = Reflect.getOwnPropertyDescriptor(v, k);
		return String(k) + ":" + (d.get || d.set ? "accessor" : typeof d.value === "function" || typeof d.value === "object" ? typeof d.value : String(d.value)) + (d.writable ? "" : "!") + (d.enumerable ? "" : "~");
	}).join(" ") + "}";
}
function attempt(f, o, x, y) { try { return show(f(o, x, y)) } catch (e) { return e.constructor.name } }
// Every function of fns is asked of every maker's objects: of functions and
// plain objects until its sites know them, of each kind alone, n times, and
// of all of them one after another, where each must answer as it did alone.
// A line is a function's and a key's: the makers' answers, in their order.
function ask(fns, keys, n) {
	var out = [];
	for (var name in fns) for (var key of keys) {
		var f = fns[name], line = [];
		for (var i = 0; i < n; i++) for (var m of ["fn", "object", "fnNamed"]) attempt(f, makers[m](i), key, i);
		for (var m in makers) {
			var last = "";
			for (var i = 0; i < n; i++) last = attempt(f, makers[m](i % 6), key, i % 6);
			line.push(last);
		}
		for (var i = 0; i < n; i++) {
			var at = 0;
			for (var m in makers) {
				var v = attempt(f, makers[m](i % 6), key, i % 6);
				if (i === n - 1 && v !== line[at]) line[at] += " but mixed " + m + " " + v;
				at++;
			}
		}
		out.push(name + (key === undefined ? "" : " " + String(key)) + ": " + line.join(" | "));
	}
	return out.join("\n");
}
// Names and lengths, read where a site keeps what functions answer.
var reads = {
	name: o => o.name, length: o => o.length, both: o => { var { name, length } = o; return name + "/" + length },
	at: (o, k) => o[k], has: (o, k) => k in o, own: (o, k) => Object.hasOwn(o, k),
	renamed: o => { var was = o.name; Object.defineProperty(o, "name", { value: "new", configurable: true }); return was + "/" + o.name },
	heir: o => Object.create(o).name,
	functionHeir: o => { var f = function g(a) {}; delete f.name; Object.setPrototypeOf(f, o); return f.name },
};
// Object patterns' rests, and spreads: the layout says nothing of indices.
var rests = {
	named: o => { var { ka, ...r } = o; return r },
	length: o => { var { length, ...r } = o; return r },
	first: o => { var { 0: a, ...r } = o; return r },
	none: o => { var { ...r } = o; return r },
	computed: (o, k) => { var { [k]: a, ...r } = o; return r },
	spread: o => ({ ...o }), spreadAfter: o => ({ ka: "was", ...o, z: 1 }),
};
// Private members, on objects a constructor gives back.
class Given { constructor(o) { return o } }
class Private extends Given {
	#v = 1;
	get #x() { return this.#v }
	set #x(v) { this.#v = v }
	#m() { return this.#v * 2 }
	static read(o) { return o.#x }
	static write(o, k, i) { o.#x = i; return o.#v }
	static add(o) { o.#x += 5; return o.#x++ + o.#x }
	static call(o) { return o.#m() }
	static has(o) { return #x in o && #v in o }
	static kept(o, k, i) { o.kb = i; o.#x = i; return o }
}
var privates = {};
for (let m of ["read", "write", "add", "call", "has", "kept"]) {
	privates[m] = (o, k, i) => Private[m](new Private(o), k, i);
	privates[m + "Absent"] = (o, k, i) => Private[m](o, k, i);
	privates[m + "Heir"] = (o, k, i) => Private[m](Object.create(new Private(o)), k, i);
}
privates.twice = o => new Private(new Private(o));
class OwnString extends String { #n = this.length; get #len() { return this.#n } static len(o) { return o.#len } }
class OwnBytes extends Uint8Array { #n = this.length; get #len() { return this.#n } static len(o) { return o.#len } }
privates.subclasses = (o, k, i) => OwnString.len(new OwnString("abcd".slice(i % 4))) + "/" + OwnBytes.len(new OwnBytes(i)) + "/" + new OwnBytes(i).subarray(1).length;
// Stores by a computed key.
var stores = {
	sloppy: (o, k, i) => { o[k] = i; return o },
	strict: (o, k, i) => { "use strict"; o[k] = i; return o },
	add: (o, k, i) => { o[k] += i; return o },
};
var storeKeys = ["ka", "kb", sym, "name", "length", "0", "1", 1, "7", "1.5", "NaN", "-0", "callee", "x y"];
var readKeys = ["ka", sym, "name", "length", "0", "7", "1.5", "NaN", "-0", "callee"];
// A mapped arguments object's elements are its function's parameters.
function params(n) {
	return storeKeys.map(k => {
		var last;
		for (var i = 0; i < n; i++) last = attempt((o, k, i) => (function (a, b) { arguments[k] = i; return a + "," + b + "," + show(arguments) })(1, 2, 3), null, k, i % 6);
		return "param " + String(k) + ": " + last;
	}).join("\n");
}
// The keys on Object.prototype, writable or not, whose value a read finds
// and which stop a store or do not, but where the object answers the key.
function above(writable, n) {
	var keys = ["kc", "length", "1.5", "NaN", "-0", "callee"];
	for (var k of keys) Object.defineProperty(Object.prototype, k, { value: "up", writable, configurable: true });
	var out = ask({ name: reads.name, length: reads.length }, [undefined], n) + "\n" + ask({ at: reads.at, has: reads.has, sloppy: stores.sloppy, strict: stores.strict }, keys, n);
	for (var k of keys) delete Object.prototype[k];
	return out;
}
function main(what, n) {
	switch (what) {
	case "reads": return ask({ name: reads.name, length: reads.length, both: reads.both, renamed: reads.renamed, heir: reads.heir, functionHeir: reads.functionHeir }, [undefined], n);
	case "keyed": return ask({ at: reads.at, has: reads.has, own: reads.own }, readKeys, n);
	case "rests": return ask({ named: rests.named, length: rests.length, first: rests.first, none: rests.none, spread: rests.spread, spreadAfter: rests.spreadAfter }, [undefined], n) + "\n" + ask({ computed: rests.computed }, ["ka", sym, "name", "length", "0"], n);
	case "privates": return ask(privates, [undefined], n);
	case "above": return above(true, n);
	case "aboveFixed": return above(false, n);
	case "stores": return ask(stores, storeKeys, n) + "\n" + params(n);
	}
}
