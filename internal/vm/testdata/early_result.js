// Programs that check when an assignment's value reaches its binding: not
// before the expression is done, whatever code it runs and wherever it
// throws (TestEarlyResult). Every expression that can run code is given
// every way to be stored, and the binding is read by the code it runs, by a
// catch and a finally of the function, and by a closure after.
// earlyResults() is the results, which testdata/early_result.want has of
// Node:
//
//   node -e "$(cat early_result.js); setTimeout(() => console.log(earlyResults()))" > early_result.want

// show is v in a few characters, running none of v's code.
function show(v) {
    switch (typeof v) {
    case "string": return JSON.stringify(v);
    case "undefined": return "u";
    case "function": return "f";
    case "object": return v === null ? "null" : Array.isArray(v) ? "[" + v.map(show).join() + "]" : "o";
    }
    return Object.is(v, -0) ? "-0" : String(v);
}

// values are the expressions: see() runs code, C is an object whose
// conversion does, O one whose members a, s and k's are accessors that do,
// I an iterable whose steps do.
const values = [
    "see()", "(see(), 5)", "(5, see())", "see(l)", "O.a", "O[k]", "O[C]", "O?.a", "O?.[k]", "O.m()", "O[(see(), 'b')]", "-C", "+C", "~C", "!O.a", "typeof O.a",
    "void see()", "delete O[C]", "C + 1", "1 + C", "C + 'a'", "'a' + C + 'b'", "C * 2", "2 - C", "C | 0", "C & 1", "C >>> 1", "C ** 2", "C < 1", "1 >= C", "C == 1", "C in O",
    "1 instanceof Y", "l + see()", "l + C", "C + l", "l * C", "l++ + see()", "(l = 3) + see()", "[l, see(), l]", "see() && 5", "1 && see()", "0 || see()", "null ?? see()",
    "(1 && l) + see()", "see() ? 1 : 2", "1 ? see() : 2", "0 ? 1 : see()", "[1, see()]", "[...I]", "[see(), ...I, l]", "({ a: see(), b: l })", "({ [C]: 1 })", "({ ...O })",
    "({ get a() { return 1 }, b: see() })", "`${C}`", "`${l}`", "`a${C}b`", "`${1}${C}${see()}`", "`${C}${l}`", "`${l}${C}${l}`", "f`${see()}`", "f`${l}${see()}`", "new Y(see())", "new Y(l, see()).b",
    "f(l, see())", "f(...I)", "f(...[l], see())", "Math.max(C, 2)", "class { static a = see() }", "class { static [C] = 1 }", "class { [C]() {} }", "class extends (see(), Object) {}", "class A { static { see() } }",
    "m = see()", "m = C + 1", "[m] = I", "[m = see()] = []", "({ a: m } = O)", "({ [C]: m = l } = {})", "O.s = 5", "O.s = l", "O[k] = 5", "O[k] = l + 1", "O[C] = 5", "N[k] = 5", "N.s = 5", "N[0] = 5",
    "O[k] = O[k] = 5", "O[k] = m + 5", "O[k] = `${m}`", "O.b = see()", "O[(see(), 'b')] = 5", "(O[k] = 5) + 1", "O.s += 1", "O[k] += 1", "O.s ||= 5", "O[k] ??= see()", "O.t &&= 5", "O.s++", "++O[k]", "--O.s",
    "gs = 5", "gs", "gs += 1", "undeclared", "(m, undeclared)", "+/a/.exec(C)", "eval('see()')", "(() => see())()", "import(C).catch(() => 0) && 5", "BigInt(1) + (see(), 1n)", "SUSPEND", "1 + SUSPEND", "f(l, SUSPEND)",
    "P.get()", "P.set()", "P.add()", "P.sup()",
];

// stores are the ways to store the value E.
const stores = [
    "l = E", "l = E; m = l", "l = (E)", "m = l = E", "l += E", "l ||= E", "l = l || E", "l = 0, l = E", "[l] = [E]", "[l = E] = []", "({ l } = { l: E })", "{ let l = E; m = l }", "{ const n = () => l; let l = E; m = n }",
    "for (l of [E]) m = 1", "for (l = E; ; ) break", "l = l ? 1 : E", "if (l = E) m = 1", "{ var v = E; m = v }", "f(l = E)", "l = [E]",
];

// kinds are the functions l is a binding of: a local, a parameter, one the
// arguments object aliases, a generator's and an async function's.
const kinds = {
    local: b => `(function() { let l = 0; ${b} })()`,
    parameter: b => `(function(l) { ${b} })(0)`,
    aliased: b => `(function(l) { const all = arguments; ${b.replaceAll("() => l)", "() => all[0])")} })(0)`,
    generator: b => `(() => { const i = (function*() { let l = 0; ${b} })(); let r = i.next(); while (!r.done) r = turn % 2 ? i.next(7) : i.throw(new RangeError); return r.value })()`,
    async: b => `(async function() { let l = 0; ${b} })()`,
};

// A binding is read by the code the value runs only where that is a closure
// of it: said by read, () => l or () => 0.
var turn = 0, seen, read, throws, wait;
function see() {
    seen.push(show(read()));
    if (throws) throw new RangeError;
    return 7;
}
const C = { valueOf: see, toString: see }, I = { *[Symbol.iterator]() { yield 1; yield see() } }, k = "s", N = null, f = (...a) => a[0];
const accessors = { get a() { return see() }, get s() { return see() }, set s(v) { see() }, get t() { return 1 }, set t(v) { see() }, m() { return see() } };
var O;
function Y(a, b) { this.a = a; this.b = b }
Object.defineProperty(Y, Symbol.hasInstance, { value: see });
Object.defineProperty(globalThis, "gs", { configurable: true, get: see, set: see });
const P = new class extends class { get w() { return see() } } {
    get #a() { return see() }
    set #a(v) { see() }
    get() { let l = 0; try { l = this.#a } catch { } return l }
    set() { let l = 0; try { l = this.#a = 5 } catch { } return l }
    add() { let l = 0; try { l = this.#a += 5 } catch { } return l }
    sup() { let l = 0; try { l = super.w } catch { } return l }
};

// One program at a time: an async function's is done before the next begins.
var resultLines = [];
(async () => {
    for (const [i, value] of values.entries()) {
        const line = [];
        resultLines.push([value, line]);
        for (const [j, store] of stores.entries()) for (const way of [0, 1, 2, 3]) {
            const kind = Object.keys(kinds)[(i + j + way) % 5];
            const e = value.replaceAll("SUSPEND", { generator: "(yield)", async: "(await wait())" }[kind] ?? "see()");
            const src = kinds[kind](`let m; read = ${way & 1 ? "() => l" : "() => 0"}; try { ${store.replaceAll("E", () => /^class|,/.test(e) ? `(${e})` : e)} } catch (e) { seen.push(e.name, show(l)) } finally { seen.push(show(l)) }
                const after = () => l; return seen.join() + ";" + show(after()) + ";" + show(typeof m === "function" ? m() : m)`);
            turn++, seen = [], throws = way > 1, read = () => 0;
            wait = () => way > 1 ? Promise.reject(new RangeError) : Promise.resolve(7);
            O = Object.create(null, Object.getOwnPropertyDescriptors(accessors));
            try {
                const r = (0, eval)(src);
                line.push(kind === "async" ? await r : r);
            } catch (e) {
                line.push(e.name);
            }
        }
    }
})();

// earlyResults is a line for each value, its result in each store and way
// in turn, one like the last's said as =.
function earlyResults() {
    return resultLines.map(([value, l]) => value + "\t" + l.map((r, i) => i && r === l[i - 1] ? "=" : r).join("\t")).join("\n");
}
