// What a conversion or an operator knows of a variable where the code goes
// on from: each form writes a string, or a boolean, to v at a point the code
// after it is not reached from, or not from alone, or whose value other code
// replaces before the read. n is 7, k 0 and 1 in turn; an answer is the
// result's type and value.
const factForms = {
    // Reached from elsewhere: a loop's end, a handler, a switch's cases.
    "for-in": "let v = n; for (const x in k ? { a: 1 } : {}) v = 'a'; return `${v}`",
    "for-of": "let v = n; for (const x of k ? [1] : []) v = 'a'; return `${v}`",
    "for-of generator": "let v = n; for (const x of (function* () { if (k) yield 1 })()) v = 'a'; return `${v}`",
    "for-of continue": "let v = n; for (const x of [k]) { if (x) continue; v = 'a' } return `${v}`",
    "for-of outer": "let v = n; o: for (const x of [1]) for (const y of [1, 2]) { if (k) continue o; v = 'a' } return `${v}`",
    "for": "let v = n; for (let i = 0; i < k; i++) v = 'a'; return `${v}`",
    "while": "let v = n; while (k-- > 0) v = 'a'; return `${v}`",
    "do": "let v = 'a'; do { if (k) break; v = n } while (k); return `${v}`",
    "catch": "let v = n; try { if (k) throw 1; v = 'a' } catch { return `${v}` } return v",
    "catch a call's": "let v = n; try { throws(k); v = 'a' } catch { v = `${v}` } return v",
    "catch after": "let v = 'a'; try { v = n; throws(k); v = 'b' } catch { } return `${v}`",
    "catch twice": "let v = n; try { try { throws(k); v = 'a' } catch (e) { throws(k); v = 'b' } } catch { return `${v}` } return v",
    "catch in a loop": "let v, r = ''; for (const i of [1, 0, 1]) { v = i + k; try { throws(i ^ k); v = 'a' } catch { r += typeof `${v}`; continue } r += v } return r",
    "finally": "let v = n; try { throws(k); v = 'a' } finally { return `${v}` }",
    "finally break": "let v = n; l: try { if (k) break l; v = 'a' } finally { v = `${v}` } return v",
    "switch": "let v = n; switch (k) { case 1: v = 'a'; break; case 2: v = 'b' } return `${v}`",
    "switch table": "let v = n; switch (k) { case 0: break; case 1: v = 'a'; break; case 2: v = 'b'; break; case 3: v = 'c'; break; case 4: v = 'd'; break; case 5: v = 'e' } return `${v}`",
    "switch strings": "let v = n; switch ('x' + k) { case 'x1': v = 'a'; break; case 'x2': v = 'b'; break; case 'x3': v = 'c'; break; case 'x4': v = 'd' } return `${v}`",
    "switch typeof": "let v = n; switch (typeof (k ? 'a' : 1)) { case 'string': v = 'a'; break; case 'object': v = 'b' } return `${v}`",
    "switch through": "let v = 'a'; switch (k) { case 1: v = n; case 0: return `${v}` }",
    "optional call": "let v = n; (k ? idle : null)?.(v = 'a'); return `${v}`",
    "optional member": "let v = n; (k ? {} : null)?.[v = 'a']; return `${v}`",
    "optional chain": "let v = n; (k ? { a: idle } : null)?.a(v = 'a').b; return `${v}`",
    "and": "let v = n; k && (v = 'a'); return `${v}`",
    "nullish": "let v = n; (k ? null : 1) ?? (v = 'a'); return `${v}`",
    "and assign": "let v = n, w = k; w &&= v = 'a'; return `${v}`",
    "conditional": "let v = n; k ? v = 'a' : 0; return `${v}`",
    "label": "let v = n; l: { if (k) break l; v = 'a' } return `${v}`",
    "default": "let v = n; const { a = v = 'a' } = k ? { a: 1 } : {}; return `${v}`",
    "destructuring": "let v = n; const [a, b = v = 'a'] = k ? [1, 2] : [1]; return `${v}`",
    "iterator step": "let v = 'a'; [v] = k ? [n] : ['b']; return `${v}`",
    "iterator rest": "let v = 'a'; [...v] = [n, k]; return `${v}`",
    "parameter": "const f = (v = 'a', w = `${v}`) => w; return k ? f() : f(n)",
    // Resumed: past a yield, at one's return, after an await.
    "yield": "return (function* () { let v = n; v = k ? 'a' : v; yield; return `${v}` })()",
    "yield loop": "return (function* () { let v = n; while (1) { if (yield v) return `${v}`; v = 'a'; v = n } })()",
    "yield finally": "return (function* () { let v = 'a'; try { v = n; if (k) yield; else yield 1; v = 'b' } finally { return `${v}` } })()",
    "yield star": "return (function* () { let v = n; try { yield* [1, 2]; v = 'a' } finally { return `${v}` } })()",
    "await": "return (async () => { let v = n; try { await throws(k); v = 'a' } catch { return `${v}` } return v })()",
    "for await": "return (async () => { let v = n; for await (const x of k ? [1] : []) v = 'a'; return `${v}` })()",
    // Assigned by other code: a call's, a conversion's, an accessor's.
    "call": "let v = n; const f = () => { v = 5 }; v = 'a'; f(); return `${v}`",
    "call throws": "let v = n; const f = () => { v = 5; throws(k) }; try { v = 'a'; f(); v = 'b' } catch { return `${v}` } return v",
    "call in a loop": "let v = n; const f = () => { v = 5 }; v = 'a'; for (const x of k ? [1] : []) f(); return `${v}`",
    "call through": "let v = n; const f = () => { v = 5 }; v = 'a'; [1].forEach(f); return `${v}`",
    "new": "let v = n; function F() { v = 5 } v = 'a'; new F; return `${v}`",
    "getter": "let v = n; const o = { get x() { v = 5 } }; v = 'a'; o.x; return `${v}`",
    "index getter": "let v = n; const o = { get [0]() { v = 5 } }; v = 'a'; o[0]; return `${v}`",
    "setter": "let v = n; const o = { set x(w) { v = 5 } }; v = 'a'; o.x = 1; return `${v}`",
    "index setter": "let v = n; const o = { set [0](w) { v = 5 } }; v = 'a'; o[0] = 1; return `${v}`",
    "valueOf +": "let v = n; const o = { valueOf() { v = 5; return 1 } }; v = 'a'; o + 1; return `${v}`",
    "valueOf -": "let v = n; const o = { valueOf() { v = 5; return 1 } }; v = 'a'; -o; return `${v}`",
    "valueOf <": "let v = n; const o = { valueOf() { v = 5; return 1 } }; v = 'a'; o < 1; return `${v}`",
    "valueOf ==": "let v = n; const o = { valueOf() { v = 5; return 1 } }; v = 'a'; if (o == 1) k++; return `${v}`",
    "valueOf ++": "let v = n; let o = { valueOf() { v = 5; return 1 } }; v = 'a'; o++; return `${v}`",
    "toString": "let v = n; const o = { toString() { v = 5; return 'q' } }; v = 'a'; `${o}`; return `${v}`",
    "toString between": "let v = n; const o = { toString() { v = 5; return 'q' } }; v = 'a'; return `${v}${o}${v}`",
    "toString key": "let v = n; const o = { toString() { v = 5; return 'q' } }; v = 'a'; ({})[o]; return `${v}`",
    "toString string add": "let v = n; const o = { toString() { v = 5; return 'q' } }; v = 'a'; 'x' + o; return `${v}`",
    "hasInstance": "let v = n; const o = { [Symbol.hasInstance]() { v = 5 } }; v = 'a'; n instanceof o; return `${v}`",
    "proxy in": "let v = n; const o = new Proxy({}, { has() { v = 5 } }); v = 'a'; k in o; return `${v}`",
    "proxy delete": "let v = n; const o = new Proxy({}, { deleteProperty() { v = 5; return true } }); v = 'a'; delete o.x; return `${v}`",
    "iterator": "let v = n; const o = { [Symbol.iterator]() { v = 5; return [][Symbol.iterator]() } }; v = 'a'; for (const x of o); return `${v}`",
    "iterator next": "let v = n; const o = (function* () { v = 5 })(); v = 'a'; const [x] = o; return `${v}`",
    "iterator return": "let v = n; const o = (function* () { try { yield } finally { v = 5 } })(); v = 'a'; for (const x of o) break; return `${v}`",
    "spread": "let v = n; const o = (function* () { v = 5 })(); v = 'a'; [...o]; return `${v}`",
    "global getter": "let v = n; set = () => { v = 5 }; v = 'a'; assigns; return `${v}`",
    "eval": "let v = n; v = 'a'; eval('v = 5'); return `${v}`",
    "arguments": "return (function (v) { v = 'a'; arguments[0] = 5; return `${v}` })(n)",
    "arguments passed": "return (function (v) { v = 'a'; first(arguments); return `${v}` })(n)",
    "await assigned": "return (async () => { let v = n; Promise.resolve().then(() => { v = 5 }); v = 'a'; await 0; return `${v}` })()",
    "yield assigned": "let v = n; return (function* () { v = 'a'; yield v = 5; return `${v}` })()",
    "concat": "let v = n; const f = () => { v = 5 }; v = 'a' + n; f(); v = `${v}`; return `${v}` + typeof v",
    // Read by an addition, a tag, a comparison or a function.
    "for-in, +=": "let v = n; for (const x in k ? { a: 1 } : {}) v = 'a'; v += n; return v",
    "call, +=": "let v = n; const f = () => { v = 5 }; v = 'a'; f(); v += n; return v",
    "catch, +=": "let v = n; try { throws(k); v = 'a' } catch { v += n; return v } return v",
    "for-in, + chain": "let v = n; for (const x in k ? { a: 1 } : {}) v = 'a'; return v + n + n",
    "call, + chain": "let v = n; const f = () => { v = 5 }; v = 'a'; f(); return v + n + n",
    "catch, + chain": "let v = n; try { throws(k); v = 'a' } catch { return v + n + n } return v",
    "for-in, + chain before": "let v = n; for (const x in k ? { a: 1 } : {}) v = 'a'; return n + v + n",
    "call, + chain before": "let v = n; const f = () => { v = 5 }; v = 'a'; f(); return n + v + n",
    "catch, + chain before": "let v = n; try { throws(k); v = 'a' } catch { return n + v + n } return v",
    "for-in, + a string": "let v = n; for (const x in k ? { a: 1 } : {}) v = 'a'; return v + 'b' + n",
    "call, + a string": "let v = n; const f = () => { v = 5 }; v = 'a'; f(); return v + 'b' + n",
    "catch, + a string": "let v = n; try { throws(k); v = 'a' } catch { return v + 'b' + n } return v",
    "for-in, tagged template": "let v = n; for (const x in k ? { a: 1 } : {}) v = 'a'; return tag`x${v}y`",
    "call, tagged template": "let v = n; const f = () => { v = 5 }; v = 'a'; f(); return tag`x${v}y`",
    "catch, tagged template": "let v = n; try { throws(k); v = 'a' } catch { return tag`x${v}y` } return v",
    "for-in, String": "let v = n; for (const x in k ? { a: 1 } : {}) v = 'a'; return String(v)",
    "call, String": "let v = n; const f = () => { v = 5 }; v = 'a'; f(); return String(v)",
    "catch, String": "let v = n; try { throws(k); v = 'a' } catch { return String(v) } return v",
    "for-in, typeof": "let v = n; for (const x in k ? { a: 1 } : {}) v = 'a'; return typeof v",
    "call, typeof": "let v = n; const f = () => { v = 5 }; v = 'a'; f(); return typeof v",
    "catch, typeof": "let v = n; try { throws(k); v = 'a' } catch { return typeof v } return v",
    "for-in, parts": "let v = n; for (const x in k ? { a: 1 } : {}) v = 'a'; return `${v}-${v}`",
    "call, parts": "let v = n; const f = () => { v = 5 }; v = 'a'; f(); return `${v}-${v}`",
    "catch, parts": "let v = n; try { throws(k); v = 'a' } catch { return `${v}-${v}` } return v",
    "for-in, ===": "let v = n; for (const x in k ? { a: 1 } : {}) v = 'a'; return v === 7 || v === 5",
    "call, ===": "let v = n; const f = () => { v = 5 }; v = 'a'; f(); return v === 7 || v === 5",
    "catch, ===": "let v = n; try { throws(k); v = 'a' } catch { return v === 7 || v === 5 } return v",
    "for-in, ++": "let v = n; for (const x in k ? { a: 1 } : {}) v = 'a'; v++; return v",
    "call, ++": "let v = n; const f = () => { v = 5 }; v = 'a'; f(); v++; return v",
    "catch, ++": "let v = n; try { throws(k); v = 'a' } catch { v++; return v } return v",
    "for-in, length": "let v = n; for (const x in k ? { a: 1 } : {}) v = 'a'; return v.length",
    "call, length": "let v = n; const f = () => { v = 5 }; v = 'a'; f(); return v.length",
    "catch, length": "let v = n; try { throws(k); v = 'a' } catch { return v.length } return v",
    "for-in, key": "let v = n; for (const x in k ? { a: 1 } : {}) v = 'a'; return { 7: 1, 5: 2, a: 3 }[v]",
    "call, key": "let v = n; const f = () => { v = 5 }; v = 'a'; f(); return { 7: 1, 5: 2, a: 3 }[v]",
    "catch, key": "let v = n; try { throws(k); v = 'a' } catch { return { 7: 1, 5: 2, a: 3 }[v] } return v",
    "a number in a loop": "let v = n, r = ''; for (let i = 0; i < 4; i++) { r += typeof `${v}` + v; v = 'a'; v = i } return r",
    "a number in a loop by turns": "let v = n, r = ''; for (let i = 0; i < 4; i++) { r += typeof `${v}` + v; if (i % 2 === k) v = 'a'; else v = i } return r",
    "a number in a loop, a call's": "let v = n, r = ''; const f = i => { v = i }; for (let i = 0; i < 4; i++) { v = 'a'; f(i); v = `${v}`; r += typeof v + v } return r",
    "a number in a for-in": "let v = n, r = ''; for (const x in { a: 1, b: 2, c: 3 }) { r += typeof `${v}` + v; if (k) v = x; else v = 1 } return r",
    "a concatenation": "let v = 'a' + n; for (const x in k ? {} : { a: 1 }) v = n; return typeof v + typeof `${v}`",
    // The same of a comparison's result.
    "boolean for-in": "let v = 3; for (const x in k ? { a: 1 } : {}) v = n < 9; return v - 0",
    "boolean catch": "let v = 3; try { throws(k); v = n < 9 } catch { return v * 2 } return v",
    "boolean valueOf +": "let v = 0; const o = { valueOf() { v = 5; return 1 } }; v = n < 9; o + 1; return v - 0",
    "boolean valueOf -": "let v = 0; const o = { valueOf() { v = '6'; return 1 } }; v = n < 9; -o; return v | 0",
    "boolean valueOf <": "let v = 0; const o = { valueOf() { v = 5; return 1 } }; v = n < 9; o < 2; return -v",
    "boolean arguments": "return (function (v) { v = n < 9; arguments[0] = 5; return v - 0 })(n)",
};

function throws(k) { if (k) throw 1 }
function idle() { return {} }
function first(a) { a[0] = 5 }
function tag(strings, ...values) { return strings.raw.join() + values.map(v => typeof v + v) }
var set;
Object.defineProperty(globalThis, "assigns", { get() { set() }, configurable: true });

// Each form runs a hundred times, so that a tier that compiles later has
// done so: a line is its results with k 0 and with k 1, each once.
const factLines = Object.entries(factForms).map(([form, body]) => {
    const f = (0, eval)(`(function (n, k) { ${body} })`), line = [new Set, new Set];
    for (let i = 0; i < 100; i++) {
        const put = v => line[i & 1].add(typeof v + " " + v);
        let v = f(7, i & 1);
        if (v?.then) v.then(put);
        else if (v?.next) {
            // Resumed by next, but every third by return.
            v.next();
            let s = i % 3 === 2 ? v.return(8) : v.next(1);
            for (; !s.done; s = v.next(1));
            put(s.value);
        } else put(v);
    }
    return [form, line];
});

function stringFacts() { return factLines.map(([form, l]) => form + "\t" + l.map(s => [...s].join()).join("\t")).join("\n") }
