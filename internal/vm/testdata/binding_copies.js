// A local that took a value from where it is kept, which is then written
// before the local is used: each form in each kind of place, with each kind
// of write, called again and again; and copies of a loop's own binding, whose
// place is a new one each turn. bindingCopies is a line for each.

// copyForms are functions' bodies: G is the place, W an expression that
// writes it and is 1, H another place written by V. n is 5 and c the round.
const copyForms = {
    "do while": "do { i++; y = G } while (i < n & W); return y",
    "do while, write first": "do { i++; y = G } while (W & i < n); return y",
    "do while, logical": "do { i++; y = G } while (W && i < n); return y",
    "for break": "for (;;) { i++; y = G; W; if (i >= n) break } return y",
    "for break before the write": "for (;;) { i++; y = G; if (i >= n) break; W } return y",
    "two breaks": "for (;;) { i++; y = G; W; if (i > c % 4) break; z = y; W; if (i >= n) { y = z; break } } return y",
    "while": "while (i < n) { i++; y = G; W } return y",
    "for": "for (; i < n; i++) { y = G; W } return y",
    "for continue": "for (; i < n; i++) { if (i & 1) { y = G; W; continue } z = G; W } return [y, z]",
    "loop in a loop": "do { i++; let k = 0; do { k++; y = G } while (k < 2 & W); z = y } while (i < n & W); return [y, z]",
    "the turn before's": "for (; i < n; i++) { z = y; y = G; W } return [y, z]",
    "carried unchanged": "y = G; for (; i < n; i++) { if (i === c % 5) W } return y",
    "if else": "if (c & 1) { y = G; W } else { y = G; W; W } return y",
    "if": "y = G; if (c & 1) { y = G; W } else W; return y",
    "switch": "switch (c % 3) { case 0: y = G; W; break; case 1: y = G; W; W; break; default: y = G; G = 9 } return y",
    "conditional": "y = c & 1 ? [G, W][0] : (z = G, W, z); return y",
    "labelled": "l: { if (c & 1) { y = G; W; break l } y = G; W; W } return y",
    "try catch": "try { if (c & 1) { y = G; W; throw 0 } y = G; W; W } catch (e) { } return y",
    "try finally": "try { y = G; if (c & 1) return y; W } finally { W; z = y } return [y, z]",
    "written straight": "do { i++; y = G; G = i } while (i < n); return y",
    "written in one arm": "if (c & 1) { y = G; G = 7 } else { y = G; W } return y",
    "written back": "if (c & 1) { y = G; W; G = y } else { y = G; W; G = y } return [y, G]",
    "one place to another": "if (c & 1) { G = H; V } else { G = H; V; V } return [G, H]",
    "one place to another in a loop": "do { i++; G = H } while (i < n & V); return [G, H]",
    "exchanged": "do { i++; y = G; G = H; H = y } while (i < n & W); return [y, G, H]",
    "in a condition": "if (c & 1) { y = G; W } else { y = G; W; W } return y ? 'yes ' + typeof y : 'no'",
    "used in arithmetic": "do { i++; y = G } while (i < n & W); return y + y",
    "used by a call": "do { i++; y = G } while (i < n & W); return String(y) + pick(y, c)",
    "given to a closure": "do { i++; y = G } while (i < n & W); return (() => y)()",
    "kept in an object": "do { i++; y = G } while (i < n & W); const kept = { y }; W; return kept.y",
    "left with": "do { i++; y = G } while (i < n & W); z = odd(c).p; return [y, z]",
    "left with, both arms": "if (c & 1) { y = G; W } else { y = G; W; W } z = odd(c).p; return [y, z]",
    "an iteration": "for (const e of [1, 2, 3]) { y = G; if (e + (c & 1) > 2) { W; break } W } return y",
};

// copyPlaces are where G is: the outer function's declarations, the body's
// own, and what G and H are written as.
const copyPlaces = {
    "captured": ["let g, h", "", "g", "h"],
    "own, captured": ["", "let g = g0, h = h0", "g", "h"],
    "global": ["", "", "copyG", "copyH"],
    "global object's": ["", "", "globalThis.copyV", "globalThis.copyW"],
    "field": ["const o = { g: 0, h: 0 }", "", "o.g", "o.h"],
    "element": ["const a = [0, 0]", "", "a[0]", "a[1]"],
    "typed element": ["const a = new Float64Array(2)", "", "a[0]", "a[1]"],
};

// copyWrites are how W writes G, given the declaration of what it calls.
// X is another value: of G's own kind, or, where the write's name says so,
// of the next kind of a number, a string, an object and a BigInt.
const copyWrites = {
    "call": ["function w(x) { G = X; return 1 }", "w(1)"],
    "call not inlined": ["function w(x) { try { G = X } finally { } return 1 }", "w(1)"],
    "call's call": ["function v(x) { G = X } function w(x) { v(x); return 1 }", "w(1)"],
    "Function.prototype.call": ["function w(x) { G = X; return 1 }", "w.call(null, 1)"],
    "callback": ["const one = [1]; function w(x) { G = X }", "(one.forEach(w), 1)"],
    "made callback": ["const one = [1]", "(one.forEach((x) => { G = X }), 1)"],
    "getter": ["const p = { get w() { const x = 1; G = X; return 1 } }", "p.w"],
    "valueOf": ["const p = { valueOf() { const x = 1; G = X; return 1 } }", "+p"],
    "assignment": ["const x = 1", "(G = X, 1)"],
    "call, another kind": ["function w(x) { G = X; return 1 }", "w(1)"],
    "callback, another kind": ["const one = [1]", "(one.forEach((x) => { G = X }), 1)"],
    "assignment, another kind": ["", "(G = X, 1)"],
};

// copyTurns are functions' bodies with a binding of the loop's own, whose
// closures are kept: what each has at the end is the answer's second part.
const copyTurns = {
    "let, closure": "do { let g = g0; const w = () => { g = g + 1; return 1 }; kept.push(() => g); if (c & 1) { y = g; w() } else { y = g; w(); w() } i++ } while (i < n)",
    "let, inner loop": "do { let g = g0, k = 0; const w = () => { g = g + 1; return 1 }; kept.push(() => g); do { k++; y = g } while (k < 3 & w()); i++ } while (i < n)",
    "let, inner loop, another kind": "do { let g = g0, k = 0; const w = () => { g = copyNext(g); return 1 }; kept.push(() => g); do { k++; y = g } while (k < 3 & w()); i++ } while (i < n)",
    "let, written straight": "do { let g = g0; kept.push(() => g); if (c & 1) { y = g; g = i } else { y = g; g = -i } i++ } while (i < n)",
    "let, one to another": "do { let g = g0, h = i; const w = () => { h = h + 1; return 1 }; kept.push(() => g, () => h); if (c & 1) { g = h; w() } else { g = h; w(); w() } y = g; i++ } while (i < n)",
    "let, the turn before's": "for (; i < n; i++) { let g = g0; const w = () => { g = g + 1; return 1 }; kept.push(() => g); w(); if (i & 1) { y = g; w() } else { z = g; w() } } y = String(y) + z",
    "let, left by a break": "for (;;) { let g = g0; const w = () => { g = g + 1; return 1 }; kept.push(() => g); i++; y = g; w(); if (i >= n) break }",
    "for let": "for (let g = 0; g < n; g++) { kept.push(() => g++); if (c & 1) { y = g; kept[kept.length - 1]() } else { y = g } }",
    "for let, a turn's closure later": "for (let g = 0; g < n; g++) { kept.push(() => g++); y = g; if (g > 1 & c & 1) kept[0]() }",
    "for of": "for (let g of [g0, g0, g0]) { const w = () => { g = g + 1; return 1 }; kept.push(() => g); do { i++; y = g } while (i % 3 & w()) }",
    "catch": "do { try { throw g0 } catch (g) { const w = () => { g = g + 1; return 1 }; kept.push(() => g); if (c & 1) { y = g; w() } else { y = g; w(); w() } } i++ } while (i < n)",
};

function copyNext(v) {
    switch (typeof v) {
    case "number": return "s" + v;
    case "string": return { v, toString() { return "{" + this.v + "}" } };
    case "object": return 12345678901234567890n;
    }
    return 2.5;
}

let copyG, copyH;
var copyV, copyW;

function copyFunction(form, place, write) {
    const [outer, own, G, H] = copyPlaces[place], [decl, W] = copyWrites[write];
    const X = write.endsWith("another kind") ? "copyNext(G)" : "G + x";
    const put = (s) => s.replace(/\bX\b/g, X).replace(/\bG\b/g, () => G).replace(/\bH\b/g, () => H);
    const objs = `const objs = [{ p: 1 }, { q: 2, p: 3 }]; function odd(c) { return objs[c === 25 ? 1 : 0] }
        function pick(y, c) { return c === 25 ? { toString() { return ":" + String(y) } } : ":" + String(y) }`;
    const helpers = put(decl + "; function v2() { H = H + 1; return 1 }");
    const body = put(copyForms[form].replace(/\bW\b/g, () => W).replace(/\bV\b/g, "v2()"));
    return Function(`${outer}; ${objs}; ${own ? "" : helpers}
        function f(n, c, g0, h0) { ${own}; ${own ? helpers : ""}; let i = 0, y = 0, z = 0; ${body} }
        return function (n, c, g0, h0) { ${own ? "" : put("G = g0; H = h0")}; return String(f(n, c, g0, h0)) }`)();
}

// copyAnswers are a function's answers over the rounds, one like that of the
// round before said as =, one like that two before as -; of those past the
// twelfth, the ones not like that twelve rounds before.
function copyAnswers(f, g0, h0) {
    const l = [];
    for (let c = 0; c < 36; c++) l.push(f(5, c, g0, h0));
    return l.map((r, c) => c && r === l[c - 1] ? "=" : c > 1 && r === l[c - 2] ? "-" : r).filter((r, c) => c < 12 || l[c] !== l[c - 12]).join(" ");
}

function bindingCopies() {
    const lines = [];
    for (const form in copyForms) for (const place in copyPlaces) for (const write in copyWrites) {
        // Every write where the place is a captured binding, two elsewhere.
        if (!place.endsWith("captured") && write !== "call" && write !== "callback, another kind") continue;
        const f = copyFunction(form, place, write);
        const l = [copyAnswers(f, 1.5, 2.5), copyAnswers(f, 1, 20)];
        if (place !== "typed element") l.push(copyAnswers(copyFunction(form, place, write), "a", "b"));
        lines.push([form, place, write, ...l].join("\t"));
    }
    for (const form in copyTurns) {
        const make = () => Function(`return function f(n, c, g0) { let i = 0, y = 0, z = 0; const kept = [];
            ${copyTurns[form]}; return String(y) + ":" + kept.map((k) => String(k())) }`)();
        lines.push([form, copyAnswers(make(), 1.5), copyAnswers(make(), 1), copyAnswers(make(), "a")].join("\t"));
    }
    return lines.join("\n");
}
