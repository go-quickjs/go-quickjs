// Programs that leave a try statement's block, or its catch clause, from
// inside a scope that binds x, by every way there is, and have the finally
// clause use x, which is the function's x, never the inner one
// (TestFinallyScope). finallyScopes() is the results, which
// testdata/finally_scope.want has of Node:
//
//   node -e "$(cat finally_scope.js); setTimeout(() => console.log(finallyScopes()))" > finally_scope.want

// show is v in a few characters, running none of v's code.
function show(v) {
    return typeof v === "string" ? v : typeof v === "function" ? "F" : typeof v === "object" ? "O" : String(v);
}

// scopes are the ways to bind x around the exit E.
const scopes = {
    "let": 'let x = "i"; E',
    "let, captured": 'let x = "i"; keep(() => x); E',
    "const": 'const x = "i"; keep(() => x); E',
    "class": 'class x { static { keep(() => x) } } E',
    "function": '{ E function x() {} }',
    "using": 'using x = { [Symbol.dispose]() { log.push("d" + typeof x) } }; E',
    "block": 'let x = "a"; { let x = "i"; { let x = "j"; E } }',
    "switch": 'switch (1) { case 1: let x = "i"; E }',
    "catch": 'try { throw "i" } catch (x) { E }',
    "catch pattern": 'try { throw ["i"] } catch ([x, y = () => x]) { keep(y); E }',
    "for": 'for (let x = "i", n = 0; n < 1; n++) { keep(() => x); E }',
    "for of": 'for (const x of it("i")) { keep(() => x); E }',
    "for in": 'for (let x in { i: 1 }) { E }',
    "with": 'with ({ x: "i" }) { E }',
    "eval": 'let x = "i"; eval("0"); E',
    "finally": 'try { let x = "i"; E } finally { log.push(show(x)); let y = x; { let x = "f"; keep(() => x + y) } }',
    "finally, twice": 'try { let x = "i"; try { let x = "j"; E } finally { log.push(show(x)); x += "1" } } finally { log.push(show(x)); x += "2" }',
};

// exits are the ways out.
const exits = ["", "break;", "continue;", "break inner;", "continue out;", "break out;", "return log;", "throw 't';"];

// uses are what the finally clause does with x.
const uses = [
    "log.push(show(x))", "log.push(typeof x)", "x += 'w'", "x = 'v'; log.push(x)", "[x] = [x + 'p']", "keep(() => x)", "(() => { x += 'c' })()", "keep(() => x += 'k')",
    "let x = 's'; keep(() => x); log.push(x)", "{ const x = 's'; keep(() => x) } log.push(show(x))", "function x() {} log.push(show(x))", "log.push(show(eval('x')))", "eval('x += \"e\"')",
    "eval('var v = x; keep(() => x + v)')", "SUSPEND; log.push(show(x))", "x += SUSPEND", "for (const y of it(x)) keep(() => y + x)", "try { if (j) throw x; } catch (x) { log.push(x) } finally { x += 't' }",
    "if (i) continue out; log.push(show(x))", "for (;;) { try { let x = 1; break } finally { log.push(show(x)) } }", "keep(class { static y = x; static z = () => x + this.y }.z)",
];

// kinds are the functions: SUSPEND is what each can do of a yield or an
// await.
const kinds = {
    plain: ["(function() { B })()", "f()"],
    generator: ["(() => { const i = (function*() { B })(); let r; do r = i.next('g'); while (!r.done); return r.value })()", "(yield)"],
    async: ["(async function() { B })()", "(await 'a')"],
    arrow: ["(() => { B })()", "f()"],
};

var log, kept;
const f = () => "f", keep = f => { kept.push(f) };
function* it(v) { try { yield v } finally { log.push("r") } }

var finallyLines = [];
(async () => {
    let n = 0;
    for (const [name, scope] of Object.entries(scopes)) for (const inCatch of [false, true]) {
        const line = [];
        finallyLines.push([name + (inCatch ? " in catch" : ""), line]);
        for (const exit of exits) for (const use of uses) {
            const [fn, suspend] = Object.values(kinds)[n++ % 4];
            const inner = scope.replace(/\bE\b/, () => exit && `if (j) ${exit}`);
            const src = fn.replace("B", () => `let x = "o"; try { out: for (let i = 0; i < 2; i++) { inner: for (const j of [0, 1]) {
                try { ${inCatch ? `throw 0 } catch { ${inner}` : inner} } finally { ${use.replace("SUSPEND", () => suspend)} }
                log.push("n") } log.push("m") } } catch (e) { log.push(show(e)) } log.push(x); return log`);
            log = [], kept = [];
            let r;
            try {
                r = await (0, eval)(src);
            } catch (e) {
                r = [e.name];
            }
            line.push(r.concat("|", kept.map(k => show(k()))).join(""));
        }
    }
})();

// finallyScopes is a line for each scope, its result for each exit and use
// in turn, one like the last's said as =.
function finallyScopes() {
    return finallyLines.map(([name, l]) => name + "\t" + l.map((r, i) => i && r === l[i - 1] ? "=" : r).join("\t")).join("\n");
}
