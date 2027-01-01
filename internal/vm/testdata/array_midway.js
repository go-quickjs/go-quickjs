// Each line: what an array is after one of its methods, or some stores, wrote into it while
// something was done to it in the middle of the call. brief leaves out the errors' messages,
// which are each engine's own.
var kept, log, done, brief = globalThis.briefErrors;
function show(a) {
	let s = a.length + ":";
	for (let i = 0; i < Math.min(a.length, 6); i++) s += (i ? "," : "") + (i in a ? a[i] : "-");
	return s;
}
// What is done to the array while one of its methods writes into it.
var does = {
	"nothing": a => 0,
	"is emptied": a => { a.length = 0 },
	"is cut": a => { a.length = 2 },
	"grows": a => { for (let i = 0; i < 600; i++) a.push(i) },
	"is copied": a => { kept = a.slice() },
	"is frozen": a => { Object.freeze(a) },
	"is sealed": a => { Object.seal(a) },
	"gets a read-only element": a => { Object.defineProperty(a, 2, {value: 30, writable: false}) },
	"gets an accessor": a => { Object.defineProperty(a, 2, {get() { return 31 }, set(v) { log += " set " + v }, configurable: true}) },
	"gets a hole": a => { delete a[2] },
	"gets another prototype": a => { Object.setPrototypeOf(a, {set 2(v) { log += " never" }, x: 1}); a.y = 2 },
	"gets a far element": a => { a[5000000] = 1 },
};
// When it is done: once, in the middle of the call.
function midway(a, f) { return () => { if (!done) { done = true; f(a) } return 1 } }
// An array that reads and writes its element 1, a hole, through its prototype.
function holed(a, mid) {
	delete a[1];
	Object.setPrototypeOf(a, Object.create(Array.prototype, {1: {get: mid, set(v) { log += " set1 " + v }}}));
	return a;
}
var calls = {
	"fill": (a, mid) => a.fill(7, {valueOf: mid}),
	"copyWithin": (a, mid) => a.copyWithin(0, {valueOf: mid}),
	"copyWithin, a getter": (a, mid) => Array.prototype.copyWithin.call(holed(a, mid), 2, 1),
	"reverse, a getter": (a, mid) => Array.prototype.reverse.call(holed(a, mid)),
	"shift, a getter": (a, mid) => Array.prototype.shift.call(holed(a, mid)),
	"unshift, a getter": (a, mid) => Array.prototype.unshift.call(holed(a, mid), 8),
	"splice, a getter": (a, mid) => Array.prototype.splice.call(holed(a, mid), 0, 1),
	"sort": (a, mid) => a.sort((x, y) => (mid(), y - x)),
	// A subclass whose prototype takes what is written to 1, a hole, and to 2, for which it is
	// asked only where the array has no element there any more.
	"fill of a subclass": (a, mid) => {
		class Sub extends Array { set 1(v) { log += " set1 " + v } set 2(v) { log += " set2 " + v } }
		delete a[1];
		Object.setPrototypeOf(a, Sub.prototype).fill(7, {valueOf: () => mid() - 1});
	},
	"assignments": (a, mid) => { for (let i = 0; i < 4; i++) { if (i == 1) mid(); a[i] = 40 + i } },
	"strict assignments": (a, mid) => { "use strict"; for (let i = 0; i < 4; i++) { if (i == 1) mid(); a[i] = 40 + i } },
	"Reflect.set of each": (a, mid) => { for (let i = 0; i < 4; i++) { if (i == 1) mid(); log += Reflect.set(a, i, 40 + i) ? "" : " no" + i } },
};
var out = [];
for (const c in calls) for (const d in does) {
	const a = Array.of(10, 20, 30, 40, 50); // a literal's would be shared until it is written to
	kept = undefined; log = ""; done = false;
	try { calls[c](a, midway(a, does[d])) } catch (e) { log += " " + (brief ? e.name : e) }
	out.push(c + ", it " + d + ": " + show(a) + log + (kept ? " copy " + show(kept) : ""));
}
out.join("\n")
