package vm

import "testing"

// TestReviverSeesWhatItChanged compares JSON.parse's walk with the standard's, written
// in script, under revivers that change what the walk has yet to come to, or has just
// read: the walk reads and writes a property by its place while the object is of the
// layout it had, and must notice when it is not, or when the value there is another.
func TestReviverSeesWhatItChanged(t *testing.T) {
	t.Parallel()
	const src = `
function revive(holder, key, fn) {
	const val = holder[key];
	if (typeof val === "object" && val !== null) {
		const keys = Array.isArray(val) ? Array.from({ length: val.length }, (_, i) => String(i)) : Object.keys(val);
		for (const k of keys) {
			const el = revive(val, k, fn);
			if (el === undefined) Reflect.deleteProperty(val, k);
			else Reflect.defineProperty(val, k, { value: el, writable: true, enumerable: true, configurable: true });
		}
	}
	return Reflect.apply(fn, holder, [key, val]);
}
const texts = [
	'{"a":1,"b":[1,2,{"c":3}],"c":{"a":"x","b":null},"d":4}',
	'{"a":1,"b":2,"a":[3,4],"c":{"b":1,"b":2,"a":3},"b":5}',
	'[[1,2,3],[{"a":1,"b":2,"c":3,"d":4},{"a":5,"b":6,"c":7,"d":8}],"s",1.5]',
	'{"2":1,"a":{"b":0,"1":5,"c":2},"1":[0,1,2],"b":3}',
	'{' + Array.from({ length: 40 }, (_, i) => '"k' + i + '":' + i).join() + ',"b":1,"c":[7,8]}',
	'{"":1,"a":{"":2,"b":{}},"c":[]}',
];
// Each is called with its holder as this, at each key.
const revivers = {
	keep(k, v) { return v },
	double(k, v) { return typeof v === "number" ? v * 2 : v },
	drop(k, v) { return k === "b" || k === "1" ? undefined : v },
	writeAhead(k, v) { if (k === "a" && "c" in this) this.c = [9, { d: 9 }]; return v },
	writeSelf(k, v) { if (k === "b" || k === "0") this[k] = "other"; return v },
	deleteAhead(k, v) { if (k === "a") delete this.c; if (k === "0") delete this[2]; return v },
	deleteSelf(k, v) { delete this[k]; return v },
	add(k, v) { if (k === "a") this.z = 1; return v },
	freeze(k, v) { if (k === "a" || k === "0") Object.freeze(this); return v === 2 ? 22 : v },
	seal(k, v) { if (k === "a" || k === "0") Object.seal(this); return v === 2 ? undefined : v },
	getter(k, v) { if (k === "a" && "b" in this) Object.defineProperty(this, "b", { get() { return "got" }, configurable: true, enumerable: true }); return v },
	hide(k, v) { if (k === "a" && "b" in this) Object.defineProperty(this, "b", { value: 7, enumerable: false }); return v },
	shorten(k, v) { if (k === "0" && Array.isArray(this)) this.length = 1; return v },
	lengthen(k, v) { if (k === "0" && Array.isArray(this)) this[5] = 6; return v },
	accessorElement(k, v) { if (k === "0" && Array.isArray(this) && this.length > 1) Object.defineProperty(this, "1", { get() { return 11 }, configurable: true }); return v },
	proto(k, v) { if (k === "a") Object.setPrototypeOf(this, { c: "up", d: "up" }), delete this.c; return v },
};
const show = (v) => {
	if (typeof v !== "object" || v === null) return typeof v + ":" + String(v);
	return (Array.isArray(v) ? "A" + v.length : "O") + (Object.isExtensible(v) ? "" : "!") + "{" + Reflect.ownKeys(v).map((k) => {
		const d = Object.getOwnPropertyDescriptor(v, k);
		return k + (d.enumerable ? "e" : "") + (d.configurable ? "c" : "") + (d.writable ? "w" : "") + "=" + ("value" in d ? show(d.value) : "get");
	}).join() + "}";
};
const wrong = [];
let n = 0;
for (let round = 0; round < 3; round++) {
	for (const name in revivers) {
		const two = revivers[name], three = function (k, v, context) { return Reflect.apply(two, this, [k, v]) };
		for (const text of texts) {
			for (const fn of [two, three]) {
				const seen = [], want = [];
				const got = show(JSON.parse(text, fn.length === 3 ? function (k, v, c) { seen.push(k, show(v)); return Reflect.apply(fn, this, [k, v, c]) } : function (k, v) { seen.push(k, show(v)); return Reflect.apply(fn, this, [k, v]) }));
				const exp = show(revive({ "": JSON.parse(text) }, "", function (k, v) { want.push(k, show(v)); return Reflect.apply(fn, this, [k, v]) }));
				n++;
				if (got !== exp || seen.join("|") !== want.join("|")) wrong.push(name + "/" + fn.length + " of " + text.slice(0, 60) + ": " + got + ", want " + exp);
			}
		}
	}
}
n + " " + wrong.slice(0, 5).join("\n")`
	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "576 "; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
