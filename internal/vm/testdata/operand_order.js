// Programs that check when an operand is read: an operand that is a local,
// then an expression that assigns the local before the operator, the call or
// the store uses it (TestOperandOrder). The first part crosses every place
// an operand waits in with every kind of expression that can assign; the
// second is programs of the places left; the third makes expressions at
// random from fixed seeds. operandOrder() is the results, which
// testdata/operand_order.want has of Node:
//
//   node -e "$(cat operand_order.js); setTimeout(() => console.log(operandOrder()))" > operand_order.want

// show is v in a few characters, running none of v's code.
function show(v, depth = 0) {
    switch (typeof v) {
    case "number": return Object.is(v, -0) ? "-0" : String(v);
    case "string": return JSON.stringify(v);
    case "undefined": return "u";
    case "function": return "f";
    case "bigint": return v + "n";
    case "boolean": return v ? "t" : "F";
    }
    if (v === null) return "null";
    if (v instanceof Error) return v.name;
    if (depth > 2) return "~";
    if (Array.isArray(v)) return "[" + v.map(x => show(x, depth + 1)).join() + "]";
    return "{" + Object.getOwnPropertyNames(v).filter(k => k !== "m" && k !== "C").map(k => {
        const d = Object.getOwnPropertyDescriptor(v, k);
        return k + ":" + (d.get || d.set ? "a" : show(d.value, depth + 1));
    }).join() + "}";
}

// What the programs use besides their own bindings. A read of the global gw
// runs poke, which a program sets to a closure of its own.
var poke = () => 0;
Object.defineProperty(globalThis, "gw", { configurable: true, get() { poke(); return 0 }, set(v) { poke() } });
var id = (...a) => a[0], tag = (q, ...v) => v[0], list = (...a) => a.map(x => show(x)).join(" ");

// writers are the expressions that assign V the value N, by their kinds.
const writers = [
    "V = N", "(0, V = N)", "V = V && N", "V &&= N", "(V = 0, V ||= N)", "(V = null, V ??= N)",
    "[V] = [N]", "[V = N] = []", "[[V]] = [[N]]", "[, ...[V]] = [0, N]", "{ V } = { V: N }", "{ V = N } = {}",
    "{ a: V } = { a: N }", "{ [V = N]: poke } = {}, poke = id", "{ a: [V] } = { a: [N] }", "[id[V = N]] = [0]",
    "-(V = N)", "!(V = N)", "void (V = N)", "typeof (V = N)", "delete [V = N][0]", "1 * (V = N)", "(V = N) == 1",
    "0 || (V = N)", "1 && (V = N)", "null ?? (V = N)", "(V = N) ? 0 : 1", "1 ? V = N : 0", "0 ? 0 : V = N",
    "id(V = N)", "(V = N, id)()", "id(...[V = N])", "new Array(V = N, 1)", "new (V = N, Array)()", "new Array(1, ...[V = N])",
    "[V = N]", "[...[V = N]]", "[V = N][0]", "[1][V = N]", "[1]?.[V = N]", "id?.(V = N)", "(V = N, id)?.name",
    "({ a: V = N })", "({ [V = N]: 1 })", "({ ...(V = N) })", "({ [V = N]() {} })", "({ get [V = N]() {} })",
    "`${V = N}`", "`a${1}b${V = N}c`", "tag`${V = N}`", "(V = N, tag)`a`", "'a' + (V = N) + 'b'",
    "class extends (V = N, Object) {}", "class { [V = N]() {} }", "class { static [V = N] = 1 }", "class { static a = V = N }", "class { static { V = N } }",
    "(() => V = N)()", "function() { V = N }()", "({ get a() { V = N } }).a", "+{ valueOf() { V = N } }", "`${{ toString() { V = N; return '' } }}`",
    "[...{ *[Symbol.iterator]() { V = N } }]", "(poke = () => V = N, gw)", "(poke = () => V = N, gw = 1)", "eval('V = N')", "SUSPEND(V = N)", "ALIAS = N",
];

// numbers are the places an operand x waits in that is a number, and
// objects those of an object o, W the expression that assigns it: an
// expression, or a statement that leaves its result in r.
const numbers = [
    "x + (W, 9)", "x - (W, 9)", "x * (W, 9)", "x / (W, 9)", "x % (W, 9)", "x ** (W, 2)", "x & (W, 9)", "x | (W, 8)", "x ^ (W, 9)",
    "x << (W, 1)", "x >> (W, 0)", "x >>> (W, 0)", "(x + (W, 9)) | 0", "(x - (W, 9)) | 0", "x < (W, 3)", "x <= (W, 3)", "x > (W, 3)",
    "x >= (W, 3)", "x == (W, 1)", "x != (W, 1)", "x === (W, 1)", "x !== (W, 1)", "x < (W, 3) ? 1 : 2", "x in (W, [0, 1])",
    "x instanceof (W, Object)", "x + (W, 9) + x", "x + 'a' + (W, 9) + x", "`${x}${(W, 9)}${x}`", "[x, (W, 9), x]", "({ a: x, b: (W, 9), c: x })",
    "[x, , ...[(W, 9)], x]", "id(x, (W, 9))", "list(x, (W, 9), x)", "list(x, ...[(W, 9)], x)", "new Array(x, (W, 9), x)", "tag`${x}${(W, 9)}`",
    "x += (W, 9)", "x *= (W, 9)", "x = x + (W, 9)", "t[x] = (W, 9)", "t[x] += (W, 9)", "t[x] ||= (W, 9)", "t[x + 2] ||= (W, 9)",
    "[t[x]] = [(W, 9)]", "[t[x] = (W, 9)] = []", "{ a: t[x] = (W, 9) } = {}", "{ [x]: t[(W, 0)] } = [6, 7]", "[x++, (W, 9), x--]",
    "(x = 2) + (W, 9)", "(x, x) + (W, 9)", "-x + (W, 9)", "((W, 9), x) + x",
    "if (x < (W, 3)) r = 1", "switch (x) { case (W, 1): r = 1; break; case 5: r = 5 }", "while (x === (W, 1)) r++", "for (const y of [x, (W, 9), x]) r += y",
];
const objects = [
    "o[(W, 'n')]", "o.n + (W, 9)", "o.n = (W, 9)", "o[(W, 'n')] = 9", "o['n'] = (W, 9)", "o[0] = (W, 9)", "o.n += (W, 9)", "o[(W, 'n')] += 9",
    "o[(W, 'n')] *= x", "o.n *= (W, 9)", "o[(W, 'n')]++", "--o[(W, 'n')]", "o[(W, 'z')] ||= 9", "o[(W, 'n')] &&= 9", "o.z ??= (W, 9)",
    "delete o[(W, 'n')]", "delete o?.[(W, 'n')]", "o.m((W, 9))", "o?.m((W, 9))", "o.m?.((W, 9))", "o[(W, 'm')]()", "o.m(...[(W, 9)])",
    "o.m`${(W, 9)}`", "new o.C((W, 9)).a", "o === (W, 9)", "o == (W, 9)", "o instanceof (W, Array)", "[o, (W, 9)]", "({ a: o, b: (W, 9) })",
    "({ ...o, b: (W, 9), c: o })", "[o.n, o[(W, 'z')]] = [7, 8]", "[o[(W, 'n')]] = [7]", "{ a: o[(W, 'n')] } = { a: 7 }", "{ a: o.n = (W, 9) } = {}",
    "id(o, (W, 9))", "o + (W, 9)", "(o.a = o, W, 9)", "o.l[(W, 0)]", "o.l[0] = (W, 9)", "o.n = o = (W, { n: 9 })",
    "for (o[(W, 'n')] of [8, 9]) r++", "for (o[(W, 'n')] in [8, 9]) r++", "for ([o[(W, 'n')], o.z = (W, 9)] of [[8]]) r++",
];

// kinds are the functions the operand is a binding of: a local, a
// parameter, a parameter its arguments object aliases, a local a closure
// shares, one read as an upvalue, and a generator's and an async function's
// local, suspended where the writer says so.
const kinds = {
    local: (d, e) => `(function() { ${d.replace("$", "let")}; ${e} })()`,
    param: (d, e) => `(function(x, o) { ${d.replace("$", "")}; ${e} })()`,
    aliased: (d, e) => `(function(x, o) { const all = arguments; ${d.replace("$", "")}; ${e} })(0, 0)`,
    shared: (d, e) => `(function() { ${d.replace("$", "let")}; const h = () => [x = x, o = o]; h(); ${e} })()`,
    upvalue: (d, e) => `(function() { ${d.replace("$", "let")}; return (() => { ${e} })() })()`,
    generator: (d, e) => `(function() { const i = (function*() { ${d.replace("$", "let")}; ${e} })(); let r; do r = i.next(3); while (!r.done); return r.value })()`,
    async: (d, e) => `(async function() { ${d.replace("$", "let")}; ${e} })()`,
};

// placed is the program of place p, writer w and kind k: its result, then
// what its bindings, and the object o was, are after.
function placed(p, w, k) {
    const object = objects.includes(p);
    if (/^\{/.test(w)) w = w.replace(/^(.*\}) = (\{.*?\})/, "($1 = $2)");
    if (/^function/.test(w)) w = "!" + w;
    w = w.replaceAll("SUSPEND", { generator: "yield ", async: "await " }[k] ?? "");
    w = w.replaceAll("ALIAS", k === "aliased" ? `all[${object ? 1 : 0}]` : "V").replaceAll("N", object ? "{ n: 5, l: [6], m }" : 5).replaceAll(/\bV\b/g, object ? "o" : "x");
    if (w.includes("eval(")) w = w.replace("eval('", "eval('(").replace("')", ")')");
    let e = p.replaceAll("W", () => w.includes(",") || /^class|^\{/.test(w) ? `(${w})` : w);
    if (/^\{/.test(e)) e = `(${e})`;
    return kinds[k]("$ x = 1, o = { n: 1, l: [1], m, C }", `const was = o, t = [3, 4, 5, 0, 0, 0, 0]; let r = 0; ${/^(if|for|while|switch) /.test(p) ? e : `r = ${e}`}; return show(r) + ";" + show(${object ? "o" : "x"}) + ";" + show(${object ? "was" : "t"})`);
}

// others are the bodies of functions of what the places leave out: a
// binding a getter, a setter or an arguments object assigns between two uses
// of it, super's members, private names, with, and disposal. G defines the
// global g of the accessors it is given.
const others = [
    "let x = 1; G({ get() { x = 5; return 1 } }); return x + g",
    "let x = 1; G({ get() { return 0 }, set() { x = 5 } }); return [g = x, x]",
    "'use strict'; let x = 1; G({ get() { return 0 }, set() { x = 5 } }); return [g = x, x]",
    "let x = 1; G({ get() { return 0 }, set() { x = 5 } }); return [g ||= x, x]",
    "let x = 1; G({ get() { x = 5; return 2 }, set() { x = 6 } }); return [g *= x, g++, x]",
    "let p = {}; const o = p; G({ get() { p = {}; return 1 } }); p.a = g; return [o, p]",
    "let p = { get a() { p = { a: 9 }; return 1 }, set a(v) { this.b = v } }; const o = p; p.a *= 2; return [o, p]",
    "let p = { get a() { p = { a: 9 }; return 1 }, set a(v) { this.b = v } }; const o = p, r = p.a++; return [o, p, r]",
    "let k = 'a'; const o = { get a() { k = 'c'; return 1 }, set a(v) { this.b = v } }; o[k] *= 2; return [o, k]",
    "let k = 0; const o = { get 1() { k = 7; return 1 }, set 1(v) { this.b = v } }; o[++k] *= 2; return [o, k]",
    "let k = 'a'; const o = { get a() { k = 'c'; return 0 }, set a(v) { this.b = v } }; o[k] ||= 2; return [o, k]",
    "let x = 1; const o = { set a(v) { x = 5 } }; return (o.a = x) + 0",
    "let x = 1, k = 'a'; const o = { set a(v) { x = 5 } }; return [o[k] = x, x]",
    "let x = 1; const o = { get a() { return 0 }, set a(v) { x = 5 } }; return [o.a ||= x, x]",
    "let o = { get m() { o = { q: 9 }; return function() { return this.q } }, q: 1 }; return o.m()",
    "let i = 0; const a = { get 0() { i = 7; return i } }, r = a[i]; return [r, i]",
    "let y = 5; const x = { valueOf() { y = 0; return 5 } }; return [x == y, y]",
    "let y = 5; return (() => { const x = { valueOf() { y = 0; return 1 } }; return [x < y, y] })()",
    "return (function(a) { return a + (arguments[0] = 5) })(1)",
    "const h = z => { z[0] = 50; return 1 }; return (function(a) { return a + h(arguments) })(1)",
    "let all; return (function(a, o) { all = arguments; o.z += a; return [a, o] })(1, { get z() { all[0] = 50; return 1 }, set z(v) { this.w = v } })",
    "let all; return (function(a, o) { all = arguments; return [o.z = a, a] })(1, { set z(v) { all[0] = 50 } })",
    "return (function(a) { return a.m(arguments[0] = { m() { return 2 } }) })({ m() { return 1 } })",
    "const i = (function*() { let x = 1; return x + (yield (x = 5)) })(); i.next(); return i.next(10).value",
    "let set; const i = (function*() { let x = 1; set = v => x = v; return x + (yield 0) })(); i.next(); set(100); return i.next(10).value",
    "let set; const i = (function*() { let o = {}, p = o; set = v => p = v; p.a = yield 0; return [o, p] })(); i.next(); set({ z: 1 }); return i.next(10).value",
    "class A { set z(v) { this.w = v } get z() { return 1 } } class B extends A { t() { let k = 'z', x = 1; super[k] = (k = 'y', x); return [this.w, super[(x = 2, 'z')] + x, x] } } return new B().t()",
    "class A { get z() { return 4 } set z(v) { this.w = v } } class B extends A { t() { let k = 'z', x = 1; const r = super[k] += (k = 'y', x); return [r, this.w, x + super[(x = 9, 'z')], super[(k = 'z')]++, this.w] } } return new B().t()",
    "class D { #a = 1; static t() { let c = new D, d = c; c.#a = (c = new D, 5); d.#a += (d = null, 1); let e = new D; const f = e; e.#a ||= (e = 0, 3); return [f.#a, c.#a] } } return D.t()",
    "class D { #a; static t() { let x = 1; return x + (#a in (x = 5, new D)) } } return D.t()",
    "class D { #n = 1; get #a() { D.p = null; return this.#n } set #a(v) { this.#n = v } static t() { let p = new D; const q = p; Object.defineProperty(D, 'p', { set() { p = null } }); p.#a *= 3; return [q.#n, p] } } return D.t()",
    "let x = 1; with ({ get y() { x = 5; return 1 } }) return x + y",
    "let x = 1; with ({ get q() { return 0 }, set q(v) { x = 5 } }) return [q = x, x]",
    "const w = {}; with (w) { let x = 3, y = 4; x = x; x = y; return [x, y] }",
    "let x = 1; with ({ x: 7 }) return [x + (x = 5), x]",
    "let v = { n: 1 }; { const d = v; Object.defineProperty(v, Symbol.dispose, { get() { v = { n: 2 }; return () => {} } }); using a = v; return a.n }",
    "let x = 1; return x + eval('x = 5')",
    "let x = 1; return x + typeof import(`${x = 5}`).catch(() => 0) + x",
    "let x = { a: { b: 2 } }; x = x?.a?.b; return x",
    "let i = 0; return i + `${i++}` + i",
    "let x = 1; const o = { toString() { x = 2; return 'o' } }; return [`${o}${x}`, `${x}${o}${x}`]",
    "let x = 1; const o = { toString() { return 'o' + x++ } }; return `a${o}b${1}${x}${o}${x}c`",
    "let x = 1; const o = { toString() { x++; return 'o' } }; return (() => `${o}${x}` + `${x}-${o}-${x}`)()",
    "let x = 1; const o = { toString() { x++; return 'o' } }, y = o; return (() => () => `${o}${y}${x}`)()()",
    "return (function(a, o) { return `${o}${a}` })(1, { toString: () => 'o' }) + (function(a, o) { const all = arguments; o = { toString() { all[0] = 7; return 'o' } }; return `${o}${a}` })(1)",
    "const h = z => ({ toString() { z[0] = 7; return 'o' } }); return (function(a) { return `${h(arguments)}${a}` })(1)",
    "let x = 1; const o = { toString() { eval('x = 2'); return 'o' } }; return `${o}${x}`",
    "let x = 1; const o = { toString() { x = 2; return 'o' } }; with ({ y: 5 }) return `${o}${y}${x}`",
    "let x = 1; const o = { toString() { x = 2; return 'o' } }, p = { o1: 3, o2: 4 }; return [p[`${o}${x}`], p[`${o}${x}`]++, p]",
    "let x = 1; const o = { toString() { x = 2; return 'o' } }; const f = z => z; return f(`${o}${x}`) + tag`${o}${x}` + String.raw`${o}${x}`",
    "const i = (function*() { let x = 1; const o = { toString() { x++; return 'o' } }; return `${o}${x}${yield}${x}${o}${x}` })(); i.next(); return i.next('y').value",
    "let x = 1; const o = { toString() { throw x++ } }; try { return `${o}${x}` } catch (e) { return [e, x] }",
    "let i = 0; if (i < i++) return 'lt'; if (i === ++i) return 'eq'; return i",
];
function G(d) { Object.defineProperty(globalThis, "g", { configurable: true, ...d }) }

// random is a generator of numbers below n, the same for the same seed.
function random(seed) {
    let s = seed >>> 0;
    return n => {
        s = (s + 0x6d2b79f5) >>> 0;
        let t = Math.imul(s ^ (s >>> 15), s | 1);
        t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
        return ((t ^ (t >>> 14)) >>> 0) % n;
    };
}

// mixed is a program of expressions made at random from seed, over the
// numbers a, b and c, the string s, the key k and the objects o and p, some
// of which its closures, accessors and conversions assign.
function mixed(seed) {
    const rnd = random(seed), pick = a => a[rnd(a.length)], some = (...a) => pick(a)();
    const kind = pick(["function", "function", "function", "function*", "async function"]);
    let nested = 0;
    const inside = f => { nested++; const r = f(); nested--; return r };
    const num = () => pick(["a", "b", "c"]), obj = () => pick(["o", "p"]);
    const effect = () => some(() => `${num()} = ${rnd(9)}`, () => `o = { x: ${rnd(9)}, y: [3] }`, () => "p = o", () => `s = "z${rnd(9)}"`, () => `${num()}++`);
    const shares = rnd(5) > 1 ? effect : () => "0";
    const args = d => Array.from({ length: rnd(4) }, () => rnd(7) ? any(d) : `...${array(d)}`).join(", ");
    const array = d => d < 1 ? pick(["[a, b]", "[1, 2]", "[c]"]) : `[${args(d - 1)}]`;
    const converts = () => `({ ${pick(["valueOf", "toString"])}() { ${shares()}; return ${rnd(5)} }, x: 1, y: [1] })`;
    // A key a compound assignment converts once, and V8 twice, has no effect.
    const key = d => d < 1 ? pick(['"x"', '"y"', "k", '"g"', "a"]) : some(() => `(k = ${pick(['"x"', '"g"', "k"])})`, () => `(${any(d - 1)}, ${key(0)})`, () => string(d - 1));
    const string = d => d < 1 ? pick(["s", '"q"', "k"]) : some(
        () => "`${" + any(d - 1) + "}u`", () => "`${" + any(d - 1) + "}${" + any(d - 1) + "}`", () => `(s = ${string(d - 1)})`, () => `(s += ${any(d - 1)})`,
        () => `(${any(d - 1)} + "w" + ${any(d - 1)})`, () => "String(tag`a${" + any(d - 1) + "}b${" + any(d - 1) + "}`)", () => `${string(0)}.concat(${args(d - 1)})`);
    const object = d => d < 1 ? obj() : some(
        obj, converts, () => `(${obj()} = ${object(d - 1)})`, () => `(${number(d - 1)}, ${object(d - 1)})`, () => `({ x: ${any(d - 1)}, y: ${array(d - 1)}, ...${obj()} })`,
        () => `({ [${key(d - 1)}]: ${any(d - 1)}, x: ${number(d - 1)} })`, () => `({ get x() { ${shares()}; return ${rnd(5)} }, set x(v) { ${shares()} } })`);
    const any = d => some(() => number(d), () => number(d), () => number(d), () => string(d), () => object(d), converts, () => array(d));
    const number = d => d < 1 ? pick(["a", "b", "c", "a", "b", "c", "1", "2", "o.x", "gw"]) : some(
        () => `(${number(d - 1)} ${pick(["+", "-", "*", "|", "&", "^", "<<", ">>>", "%", "/", "<", ">=", "==", "!=="])} ${number(d - 1)})`,
        () => `(${any(d - 1)} + ${any(d - 1)})`, () => `(${num()} ${pick(["=", "=", "+=", "*=", "||=", "&&=", "??="])} ${number(d - 1)})`,
        () => `${num()}${pick(["++", "--"])}`, () => `(++${num()})`, () => `(${obj()}.${pick(["x", "g"])} ${pick(["=", "+=", "*=", "||="])} ${number(d - 1)})`,
        () => `(${object(d - 1)}[${key(d - 1)}] ${pick(["=", "+=", "-=", "??="])} ${any(d - 1)})`, () => `${object(d - 1)}[${key(d - 1)}]`, () => `(${object(d - 1)}[${key(d - 1)}]++)`,
        () => `f(${args(d - 1)})`, () => `${object(d - 1)}.m?.(${args(d - 1)})`, () => `${object(d - 1)}?.[${key(d - 1)}]`, () => `new K(${args(d - 1)}).x`,
        () => `(${number(d - 1)}, ${number(d - 1)})`, () => `(${number(d - 1)} ? ${number(d - 1)} : ${number(d - 1)})`, () => `(${number(d - 1)} ${pick(["&&", "||"])} ${number(d - 1)})`,
        () => `([${num()}, ...o.y] = ${array(d - 1)}, ${number(d - 1)})`, () => `({ x: ${num()} = ${number(d - 1)}, ...p } = ${object(d - 1)}, ${number(d - 1)})`,
        () => `(-${number(d - 1)})`, () => `(${number(d - 1)} | 0)`, () => `(delete ${object(d - 1)}[${key(d - 1)}])`, () => `(${key(d - 1)} in ${object(d - 1)})`,
        () => `(class extends (${number(d - 1)}, K) { static [${key(d - 1)}] = 2 }).length`, () => `(() => ${inside(() => number(d - 1))})()`,
        () => nested || kind === "function" ? number(d - 1) : `(${kind === "function*" ? "yield" : "await"} ${number(d - 1)})`,
        () => `arguments[${rnd(3)}]`, () => `(arguments[${rnd(3)}] = ${number(d - 1)})`);
    const statement = () => some(
        () => `log(${any(3)});`, () => `${num()} = ${any(3)};`, () => `if (${any(3)}) log(1); else log(2);`,
        () => `switch (${number(2)}) { case ${number(2)}: log(1); case ${number(1)}: log(2); break; default: log(3) }`,
        () => `try { ${num()} = ${any(3)}; throw ${number(2)} } catch (e) { log(e) } finally { log(${number(2)}) }`,
        () => `for (${obj()}[${key(2)}] of ${array(1)}) log(${number(2)});`);
    const body = `let s = "st", k = "x", o = { x: 5, y: [1, 2], m() { return 4 }, set g(v) { ${shares()} }, get g() { ${shares()}; return 3 } }, p = ${pick(["o", "{ x: 7, y: [4] }"])};
        const f = (...z) => { if (++calls > 200) throw new RangeError; ${shares()}; return ${inside(() => number(1))} }; class K { constructor(x) { this.x = x } }
        poke = () => { ${shares()} }; ${statement()} ${statement()} ${statement()} return logs.join() + show([a, b, c, s, k, o, p])`;
    const strict = rnd(3) ? "" : '"use strict"; ';
    const call = rnd(2) ? `(${kind}(a, b, c) { ${strict}${body} })(1, 2, 3)` : `(${kind}() { ${strict}${pick(["let", "var"])} a = 1, b = 2, c = 3; ${body} })()`;
    return kind === "function*" ? `(() => { const i = ${call}; let r, n = 0; do r = i.next(n); while (!r.done && ++n < 50); return r.value })()` : call;
}

var logs, calls;
function log(v) { if (logs.length < 60) logs.push(show(v)) }

// lines are the results, those of async functions put in as they settle.
var lines = [];
function run(src, put) {
    logs = [], calls = 0, poke = () => 0;
    try {
        const r = (0, eval)(src);
        if (r instanceof Promise) r.then(put, e => put(e.name)); else put(r);
    } catch (e) {
        put(e.name);
    }
}
function m(a) { return [this === undefined ? "u" : this.n, a && a.raw ? "raw" : a] }
function C(a) { this.a = a }
const names = Object.keys(kinds);
[...numbers, ...objects].forEach((p, i) => {
    const line = [], at = lines.length;
    lines.push(line);
    line.name = p;
    writers.forEach((w, j) => run(placed(p, w, names[(i + j) % names.length]), r => line[j] = r));
});
for (const body of others) {
    const line = [];
    lines.push(line);
    line.name = body;
    run(`(function() { ${body} })()`, r => line[0] = show(r));
}
for (let seed = 1; seed <= 400; seed++) {
    const line = [];
    lines.push(line);
    line.name = seed;
    run(mixed(seed), r => line[0] = r);
}

// operandOrder is a line for each place, its result with each writer in
// turn, one like the last's said as =, and one for each seed.
function operandOrder() {
    return lines.map(l => l.name + "\t" + l.map((r, i) => i && r === l[i - 1] ? "=" : r).join("\t")).join("\n");
}
