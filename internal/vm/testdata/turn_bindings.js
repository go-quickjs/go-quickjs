// Programs that keep closures of a block's bindings over the turns of a
// loop: every form that declares one, in every loop, with its initializer
// throwing in the second turn and without (TestTurnBindings). Each turn's
// binding is a new one, in its dead zone until its declaration.
// turnBindings() is the results, which testdata/turn_bindings.want has of
// Node:
//
//   node -e "$(cat turn_bindings.js); setTimeout(() => console.log(turnBindings()))" > turn_bindings.want

// got is what reading a binding through f gives: its value, a class's or a
// function's by what it holds, or the name of what it throws.
function got(f) {
    try {
        const v = f();
        return typeof v === "function" ? "f" + (Object.hasOwn(v, "at") ? v.at : "") : v === undefined ? "u" : v === null ? "null" : typeof v === "object" ? "o" + v.at : String(v);
    } catch (e) {
        return e.name === "ReferenceError" ? "dead" : e.name;
    }
}

// forms declare v, from at(i), which throws where the program says so.
const forms = {
    let: "let v = at(i); keep(() => v); v += 10;",
    "let without a value": "let v; keep(() => v); v = at(i);",
    const: "const v = at(i); keep(() => v);",
    "array pattern": "let [, v = at(i)] = []; keep(() => v); [v] = [v + 10];",
    "object pattern": "const { a: { v }, ...w } = { a: { v: at(i) }, b: i }; keep(() => v, () => w.b);",
    "two names": "let w = () => v, v = at(i); keep(w, () => v);",
    using: "using v = { at: at(i), [Symbol.dispose]() {} }; keep(() => v);",
    "await using": "await using v = { at: at(i), [Symbol.dispose]() {} }; keep(() => v);",
    class: "class v { static at = at(i); static self = () => v } keep(() => v, v.self);",
    "class method": "class v { static at = at(i); m() { return v } } const w = new v; keep(() => w.m());",
    "class extends": "class v extends (keep(() => v), at(i), Object) { static at = i; static self = () => v } keep(() => v, v.self);",
    "class key": "class v { static [(keep(() => v), at(i), 'at')] = i; [at(i)] = () => v } keep(() => v, new v()[i]);",
    "class block": "class v { static { keep(() => v); this.at = at(i) } } v = v; keep(() => v);",
    "class expression": "let w = class v { static at = at(i); static self = () => v }; keep(w.self);",
    "class expression extends": "(class v extends (keep(() => v), at(i), Object) { static at = i });",
    "class private": "class w { #v = i; static { keep(o => #v in (o ?? kept)) } static has = (keep(() => new w().v()), at(i)); v() { return this.#v } }",
    "class private method": "class w { #v() { return i } static has = at(i); v = () => this.#v() } keep(new w().v);",
    function: "function v() {} v.at = i; at(i); keep(() => v);",
    "function captures": "let w = at(i); function v() { return w } keep(v);",
    "function assigned": "v = at(i); keep(() => v); function v() {}",
    "labelled function": "a: b: function v() {} v.at = i; keep(() => v);",
    generator: "function* v() {} v.at = i; at(i); keep(() => v);",
    "async function": "async function v() {} v.at = i; at(i); keep(() => v);",
    "function expression": "const w = function v() { return v }; w.at = at(i); keep(() => w(), () => w);",
    var: "var v = at(i); keep(() => v);",
    catch: "try { throw at(i) } catch (v) { keep(() => v); v += 10 }",
    "catch pattern": "try { throw { a: i } } catch ({ a: v, b = () => v }) { keep(b, () => v); v += at(i) }",
    "for of": "for (const v of [i, at(i) + 5]) keep(() => v);",
    "for of pattern": "for (let [v, w = () => v] of [[i], [at(i) + 5]]) keep(w, () => v);",
    "for in": "for (let v in { ['a' + i]: 1, ['b' + at(i)]: 1 }) keep(() => v);",
    "for let": "for (let v = at(i), w = () => v; v < i + 2; v++) keep(w, () => v);",
    "for body": "for (let w = 0; w < 2; w++) { keep(() => v); class v { static at = i * 10 + w } at(i) }",
    "for await": "for await (const v of [i, at(i) + 5]) keep(() => v);",
    with: "with ({ w: i }) { let v = at(i) + w; keep(() => v, () => w) }",
    eval: "let v = at(i); keep(eval('() => v')); eval('v += 10');",
    "nested block": "{ let v = at(i); keep(() => v) } { class v { static at = i } keep(() => v) }",
    "switch let": "switch (i) { case 0: let v = at(i); default: keep(() => v) }",
    "switch class": "switch (i) { case 0: class v { static at = at(i) } default: keep(() => v) }",
    "switch function": "switch (i) { case 0: keep(() => v); at(i); case 1: function v() {} v.at = i; default: keep(() => v) }",
    "switch const": "switch (i) { default: keep(() => v); case 9: const [v] = [at(i)] }",
    "if class": "if (i >= 0) { keep(() => v); class v { static at = at(i) } }",
    "try class": "try { keep(() => v); class v { static at = at(i) } } finally { class v { static at = 9 } keep(() => v) }",
    "finally class": "try { at(i) } finally { keep(() => v); class v { static at = i } }",
};

// loops run B three times, i the turn.
const loops = {
    for: "for (var i = 0; i < 3; i++) { B }",
    "for let": "for (let i = 0; i < 3; i++) { B }",
    while: "var i = -1; while (++i < 3) { B }",
    "do while": "var i = 0; do { B } while (++i < 3);",
    "for of": "for (const i of [0, 1, 2]) { B }",
    "for in": "for (let i in [0, 0, 0]) { i = +i; B }",
    continue: "var i = 0; out: for (;;) { while (i < 3) { B i++; continue out } break }",
    nested: "for (var j = 0; j < 3; j++) for (var i = j; i <= j; i++) { B }",
    switch: "for (var i = 0; i < 3; i++) { switch (0) { default: { B } } }",
    finally: "for (var i = 0; i < 3; i++) { try { } finally { B } }",
};

var turnLines = [];
Object.entries(forms).forEach(([form, body], f) => {
    const line = [];
    turnLines.push([form, line]);
    Object.keys(loops).forEach((loop, l) => [false, true].forEach((throws, t) => {
        const kind = /await/.test(body) ? "async function" : ["function", "function*", "async function"][(l + t) % 3];
        const pause = { function: "", "function*": "yield;", "async function": "await 0;" }[kind];
        // What a closure made before the declaration sees, at once and later.
        const early = /\bv\b/.test(body) ? "early.push(got(() => v)); keep(() => v);" : "";
        const turn = `try { ${early} ${pause} ${body} } catch (e) { early.push(e.name) }`;
        const strict = (f + l) % 2 && !/with/.test(body) ? '"use strict"; ' : "";
        const src = `(${kind}() { ${strict}const kept = [], early = [], keep = (...f) => kept.push(...f), at = i => { if (${throws} && i === 1) throw new RangeError; return i };
            ${loops[loop].replace("B", () => turn)} return early.join() + ";" + kept.map(f => got(f)).join() })()`;
        const put = v => line[2 * l + t] = v;
        try {
            const r = (0, eval)(src);
            if (kind === "function") put(r);
            else if (kind === "async function") r.then(put, e => put(e.name));
            else for (let s = r.next(); ; s = r.next()) if (s.done) { put(s.value); break }
        } catch (e) {
            put(e.name);
        }
    }));
});

// turnBindings is a line for each form, its result in each loop in turn,
// without a throw and with one, one like that of the loop before said as =.
function turnBindings() {
    return turnLines.map(([form, l]) => form + "\t" + l.map((r, i) => i > 1 && r === l[i - 2] ? "=" : r).join("\t")).join("\n");
}
