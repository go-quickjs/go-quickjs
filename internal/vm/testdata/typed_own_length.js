// Programs that read the length of a typed array given a property of its
// own named length (TestTypedOwnLength): every read gives the property, and
// what the array's elements and its methods do goes by its elements.
// typedOwnLength() is the results, which testdata/typed_own_length.want has
// of Node:
//
//   node -e "$(cat typed_own_length.js); console.log(typedOwnLength())" > typed_own_length.want

// runs is xs with each run of one value written once, and how long it is.
function runs(xs) {
    const out = [];
    for (let i = 0, j; i < xs.length; i = j) {
        for (j = i; j < xs.length && Object.is(xs[j], xs[i]); j++);
        out.push(j - i > 1 ? String(xs[i]) + "*" + (j - i) : String(xs[i]));
    }
    return out.join(" ");
}

// attempt is what f gives, or the name of what it throws.
function attempt(f) {
    try { return f() } catch (e) { return e.name }
}

// readers make, new each time, a function that reads its argument's length.
const readers = {
    read: () => new Function("o", "return o.length"),
    keyed: () => new Function("o", "k = 'length'", "return o[k]"),
    pattern: () => new Function("o", "const { length } = o; return length"),
    twice: () => new Function("o", "return o.length * 100 + o.length"),
    bound: () => new Function("o", "let n = 0; for (let i = 0; i < o.length; i++) n++; return n"),
    down: () => new Function("o", "let n = 0; for (let i = o.length; i-- > 0;) n++; return n"),
    inlined: () => new Function("const len = o => o.length; return o => len(o) + 0")(),
    method: () => new Function("class C { constructor(o) { this.o = o } get size() { return this.o.length } } return o => new C(o).size")(),
    summed: () => new Function("o", "let s = 0; for (let i = 0; i < o.length; i++) s += o[i] === undefined ? 1000 : o[i]; return s"),
};

// apart runs f while o's prototype is proto.
function apart(o, proto, f) {
    const was = Object.getPrototypeOf(o);
    Object.setPrototypeOf(o, proto);
    f();
    Object.setPrototypeOf(o, was);
}

// givers give a typed array of three elements a length of its own.
const givers = {
    value: o => Object.defineProperty(o, "length", { value: 5, writable: true, configurable: true }),
    fixed: o => Object.defineProperty(o, "length", { value: 5 }),
    getter: o => Object.defineProperty(o, "length", { get() { return 6 }, configurable: true }),
    properties: o => Object.defineProperties(o, { x: { value: 1 }, length: { value: 5, configurable: true } }),
    reflect: o => Reflect.defineProperty(o, "length", { value: 2, configurable: true }),
    receiver: o => Reflect.set({}, "length", 7, o),
    none: o => { "use strict"; return attempt(() => { o.length = 8 }) },
    assign: o => attempt(() => Object.assign(o, { length: 8 })),
    // Where the prototype is no typed array's, whose getter has no setter,
    // an assignment makes one.
    onNull: o => apart(o, null, () => { o.length = 8 }),
    keyedOnPlain: o => apart(o, {}, () => { const k = "length"; o[k] = 8 }),
    assignOnNull: o => apart(o, null, () => Object.assign(o, { length: 8 })),
};

const fresh = () => new Uint8Array([1, 2, 3]);

function readsOf(out) {
    for (const [r, make] of Object.entries(readers)) {
        for (const [g, give] of Object.entries(givers)) {
            const row = [];
            // The array alone, from the first read.
            let f = make(), o = fresh();
            give(o);
            let xs = [];
            for (let i = 0; i < 60; i++) xs.push(f(o));
            row.push(runs(xs));
            // An array the site knew without it, then with it, then
            // without it again.
            f = make(), o = fresh(), xs = [];
            for (let i = 0; i < 60; i++) xs.push(f(o));
            give(o);
            for (let i = 0; i < 60; i++) xs.push(f(o));
            attempt(() => delete o.length);
            for (let i = 0; i < 60; i++) xs.push(f(o));
            row.push(runs(xs));
            // Beside one that has none, an Array and a string.
            f = make(), o = fresh(), xs = [[], [], [], []];
            give(o);
            const with4 = [fresh(), o, [1, 2], "abcd"];
            for (let i = 0; i < 160; i++) xs[i % 4].push(f(with4[i % 4]));
            row.push(xs.map(runs).join("/"));
            out.push(r + " " + g + "\t" + row.join("\t"));
        }
    }
}

// Given it inside the loop that reads it, by a call: at the loop's bound,
// and at a read before the call and one after it.
function insideLoops(out) {
    for (const [g, give] of Object.entries(givers)) {
        const bound = new Function("o", "give", "at", `
            let n = 0;
            for (let i = 0; i < o.length; i++) { if (i === at) give(o); n++; if (n > 50) break }
            return n`);
        const around = new Function("o", "give", "at", `
            let s = "";
            for (let i = 0; i < 40; i++) {
                const a = o.length;
                if (i === at) give(o);
                const b = o.length;
                s += a + "" + b;
            }
            return s`);
        const inlined = new Function("give", `
            const len = o => o.length, put = (o, i, at) => { if (i === at) give(o) };
            return (o, at) => {
                let s = "";
                for (let i = 0; i < 40; i++) { const a = len(o); put(o, i, at); s += a + "" + len(o) }
                return s;
            }`)(give);
        for (let i = 0; i < 30; i++) { bound(fresh(), give, -1); around(fresh(), give, -1); inlined(fresh(), -1) }
        const xs = [];
        for (let i = 0; i < 3; i++) xs.push(bound(fresh(), give, i));
        out.push("inside " + g + "\t" + runs(xs) + "\t" +
            [0, 20, 39].map(at => runs([...around(fresh(), give, at)])).join("\t") + "\t" +
            runs([...inlined(fresh(), 20)]));
    }
}

// The elements are the array's own, however long the property says it is.
function elementsOf(out) {
    const kinds = [Int8Array, Uint8Array, Uint8ClampedArray, Int16Array, Uint16Array, Int32Array, Uint32Array,
        Float32Array, Float64Array, BigInt64Array, BigUint64Array];
    for (const K of kinds) {
        const big = K === BigInt64Array || K === BigUint64Array, num = big ? BigInt : Number;
        for (const length of [2, 9]) {
            const read = new Function("o", "let s = ''; for (let i = 0; i < o.length; i++) s += o[i] + ','; return s");
            const write = new Function("o", "v", "for (let i = 0; i < o.length; i++) o[i] = v; return o[0]");
            const at = new Function("o", "i", "return o[i]"), has = new Function("o", "i", "return i in o");
            const bytes = new Function("o", "return o.byteLength + ':' + o.byteOffset + ':' + o.at(-1) + ':' + o.BYTES_PER_ELEMENT");
            const each = new Function("o", "let s = ''; o.forEach(x => { s += x }); return s + o.map(x => x) + o.join('')");
            const buffer = new ArrayBuffer(64), around = new K(buffer);
            const o = new K(buffer, 8, 3);
            for (let i = 0; i < around.length; i++) around[i] = num(i + 1);
            for (let i = 0; i < 40; i++) { read(o); at(o, i % 5); has(o, i % 5); bytes(o); each(o) }
            Object.defineProperty(o, "length", { value: length });
            const xs = [];
            for (let i = 0; i < 40; i++) xs.push(read(o) + bytes(o) + "|" + each(o));
            for (let i = 0; i < 40; i++) xs.push([0, 1, 2, 3, 8, -1].map(i => at(o, i) + "" + has(o, i)).join());
            for (let i = 0; i < 40; i++) xs.push(write(o, num(7)));
            out.push(K.name + " " + length + "\t" + runs(xs) + "\t" + around.join());
        }
    }
}

// The methods that go by the array's elements, and those of Array's that
// go by the property.
function methodsOf(out) {
    const calls = {
        set: o => { const to = new Uint8Array(10); to.set(o, 1); return to.join() },
        setInto: o => { o.set([4, 5, 6]); return attempt(() => o.set([1, 2, 3, 4])) + o.join() },
        copied: o => new Uint8Array(o).join(),
        subarray: o => o.subarray(1).length + ":" + o.slice(1).length,
        sort: o => o.sort((a, b) => b - a).join() + o.indexOf(1) + o.includes(undefined) + o.fill(9).join(),
        reduce: o => o.reduce((a, b) => a + b) + "|" + o.every(x => x < 9) + o.findLast(() => true),
        arrayJoin: o => Array.prototype.join.call(o),
        arrayMap: o => { let n = 0; Array.prototype.forEach.call(o, () => { n++ }); return n },
        arrayIndexOf: o => Array.prototype.indexOf.call(o, 3) + "|" + Array.prototype.includes.call(o, undefined),
        arraySlice: o => Array.prototype.slice.call(o).length,
        arrayFrom: o => Array.from({ length: o.length }, (_, i) => o[i]).join(),
        concat: o => { o[Symbol.isConcatSpreadable] = true; return [0].concat(o).length },
        json: o => JSON.stringify(o),
        keys: o => Object.keys(o).join() + "|" + Object.getOwnPropertyNames(o).join(),
    };
    for (const [m, call] of Object.entries(calls)) {
        for (const g of ["value", "getter", "reflect"]) {
            const f = new Function("call", "return o => call(o)")(call);
            const xs = [];
            for (let i = 0; i < 40; i++) xs.push(f(fresh()));
            for (let i = 0; i < 40; i++) {
                const o = fresh();
                givers[g](o);
                xs.push(f(o));
            }
            out.push(m + " " + g + "\t" + runs(xs));
        }
    }
}

// The other ways to one, and what may move the array's view after it.
function othersOf(out) {
    const row = (name, plain, o, ...then) => {
        const f = readers.read(), bound = readers.bound(), xs = [];
        const ask = o => { for (let i = 0; i < 40; i++) xs.push(f(o), bound(o)) };
        ask(plain);
        ask(o);
        for (const t of then) { xs.push(String(t(o))); ask(o) }
        ask(plain);
        out.push(name + "\t" + runs(xs));
    };
    class Field extends Uint8Array { length = 7 }
    class Named extends Uint8Array { ["len" + "gth"] = 7; other = 1 }
    row("field", new Uint8Array(3), new Field(3));
    row("computed field", new Uint8Array(3), new Named(3));
    const back = function (o) { return o };
    class Onto extends back { length = 4 }
    row("field onto another", new Uint8Array(3), new Onto(new Uint8Array(3)));
    const cloned = fresh();
    givers.value(cloned);
    row("species", fresh(), cloned.slice());
    let o = fresh();
    o.a = 1, o.b = 2;
    givers.value(o);
    row("among others", fresh(), o, o => { o.length = 11; return o.length }, o => { o.c = 3; delete o.a; return o.length },
        o => { Object.freeze.call(null, []); Object.preventExtensions(o); return Object.isExtensible(o) });
    o = fresh();
    givers.value(o);
    row("again a getter", fresh(), o, o => { givers.getter(o); return o.length }, o => { delete o.length; return o.length },
        o => { givers.reflect(o); return o.length });
    o = fresh();
    givers.value(o);
    row("another prototype", fresh(), o, o => { Object.setPrototypeOf(o, null); return o.length },
        o => { Object.setPrototypeOf(o, Array.prototype); return o.length });
    // A buffer that is resized, and one detached: views are found again.
    const buffer = new ArrayBuffer(4, { maxByteLength: 16 });
    o = new Uint8Array(buffer);
    givers.value(o);
    row("resized", new Uint8Array(buffer), o, () => { buffer.resize(9); return "9" }, () => { buffer.resize(2); return "2" });
    const other = new ArrayBuffer(4), gone = new Uint8Array(other);
    givers.value(gone);
    row("detached", new Uint8Array(other), gone, () => { other.transfer(); return other.byteLength });
    o = new Uint8Array(new SharedArrayBuffer(4));
    givers.value(o);
    row("shared", new Uint8Array(new SharedArrayBuffer(4)), o);
}

function typedOwnLength() {
    const out = [];
    readsOf(out);
    insideLoops(out);
    elementsOf(out);
    methodsOf(out);
    othersOf(out);
    return out.join("\n");
}
