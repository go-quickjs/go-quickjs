// Programs that check the order a class is made in: its heritage, then its
// elements' computed keys as they are written, each converted before the
// next, the class's name in its dead zone until they are done, then its
// static fields and blocks (TestClassOrder). classOrder() is the results,
// which testdata/class_order.want has of Node:
//
//   node -e "$(cat class_order.js); setTimeout(() => console.log(classOrder()))" > class_order.want

var steps;
function step(v) { steps.push(String(v)); return v }

// put is what a program gave: its steps and its result, or what it threw.
const name = v => typeof v === "function" ? "class " + v.name : Array.isArray(v) ? "[" + v.map(name).join() + "]" : String(v);

// programs are the bodies of functions of one case each.
const programs = [
    "class X { [typeof X]() {} }", "class X { static [typeof X]() {} }", "class X { get [typeof X]() { return 1 } }", "class X { [typeof X] = 1 }", "class X { static [typeof X] = 1 }",
    "class X extends (() => X)() {}", "class X { [eval('typeof X')]() {} }", "class X { [(() => X)()]() {} }", "(class X { [X]() {} })", "const Y = class X { static [X.name] = 1 }",
    "let f; try { class X { [(f = () => X, 'a')]() {}; [null.x]() {} } } catch { } return f()",
    "const f = []; class X { [(f.push(() => X), 'a')] = X; m() { return X } static [(f.push(() => X), 'b')] = X; static self = () => X } return [new X().a === X, new X().m() === X, X.b === X, X.self() === X, ...f.map(g => g() === X)]",
    "class X { [(() => {}, 'a')]() { X = 1 } } new X().a()", "let g; class X { [(g = () => eval('X'), 'k')]() {} } return g()", "let X = 'outer'; try { (class X { [X]() {} }) } catch (e) { return [e.name, X] }",
    "let n = 0; class X { [++n] = n; m() { return X } [++n] = X; static s = new X } return [Object.keys(X.s), X.s[1], X.s[2] === X, X.s.m() === X]",
    "class X extends null { [step(1)] = step(2); static [step(3)] = step(4) }", "class X extends (step('heritage'), Object) { [step(1)] = 1; [step(2)]() {} }",
    "let g; class X { #p = 3; [(g = o => o.#p, step('k'))] = 1; #m() { return X } n() { return this.#m() === X } [step('z')]() {} } return [g(new X), new X().n(), Object.keys(new X)]",
    "class A { static k = 'kk'; v() { return 1 } } class B extends A { static [A.k] = super.k + step(1); [A.k + 1] = super.v() } return [B.kk, new B().kk1]",
    "class X { [step('a')]() {} static { step(Object.getOwnPropertyNames(X.prototype)) } [step('b')] = 1; static { step(new X().b) } static [step('c')]() {} }",
    "class X { static [step('name')] = 1; static [step('length')]() {} } return Object.getOwnPropertyNames(X).sort()", "class X { static ['proto' + 'type'] = 1 }", "class X { static ['proto' + 'type']() {} [step(1)] = 1 }",
    "class X { ['const' + 'ructor'] = 1; [step('m')]() {} } return new X().constructor", "class X { [step(1n)] = 1; [step(-0)]() {} [{ [Symbol.toPrimitive](h) { return step(h) } }] = 2 } return Object.keys(new X)",
    "const made = []; for (let i = 0; i < 3; i++) { class X { [step('f' + i)] = i; [step('m' + i)]() { return X } static has = made.push(() => new X) } } return made.map((f, i) => f()['f' + i] + (f()['m' + i]() === f().constructor))",
    "const X = class { [step('q')]() {} static [step('n')] = this.name }; return [X.name, X.n]",
];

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

// mixed is a class of elements made at random from seed, and its use.
function mixed(seed) {
    const rnd = random(seed), pick = a => a[rnd(a.length)];
    const kind = pick(["function", "function*", "async function"]), named = rnd(4) > 0;
    let n = 0;
    const key = () => {
        const k = `'k${++n}'`, throws = rnd(25) === 0;
        if (throws) return `[(step(${k}), null.x)]`;
        return "[" + pick([`step(${k})`, `step(${k})`, `(step(${k}), { toString() { return step(${k} + 's') } })`, `(keep(() => X), step(${k}))`,
            kind === "function" ? `step(${k})` : `(${kind === "function*" ? "yield" : "await"} step(${k}), ${k})`, `(step(${k}), ${k} + (rare() && typeof X))`]) + "]";
    };
    const element = i => pick([
        () => `${key()} = step('v${i}');`, () => `static ${key()} = step('v${i}');`, () => `${key()}() { return X }`, () => `static ${key()}() { return X }`,
        () => `get ${key()}() { return step('g${i}') }`, () => `static set ${key()}(v) { step('s${i}') }`, () => `*${key()}() {}`, () => `static async ${key()}() {}`,
        () => `#p${i} = step('p${i}');`, () => `#m${i}() { return X } r${i}() { return this.#m${i}() === X }`, () => `static { step('b${i}'); keep(() => X) }`, () => `f${i} = step('f${i}');`, () => `static f${i} = X === this;`, () => `m${i}() {}`,
    ])();
    const elements = Array.from({ length: 1 + rnd(7) }, (_, i) => element(i)).join(" ");
    const heritage = pick(["", "", "extends (step('h'), Object) ", "extends (keep(() => X), Object) ", "extends (step('h'), function() {}) "]);
    const cls = `class X ${heritage}{ ${elements} }`;
    const body = `const kept = [], keep = f => kept.push(f); let C; ${pick(["", "for (let i = 0; i < 2; i++)"])} { try { ${named ? `${cls} C = X` : `C = (${cls})`} } catch (e) { step(e.name) } }
        const used = kept.map(f => { try { return f() === C } catch (e) { return e.name } });
        if (!C) return used; const o = new C; return [used, Object.getOwnPropertyNames(C).join(), Object.getOwnPropertyNames(C.prototype).join(), Object.getOwnPropertyNames(o).join()]`;
    return `(${kind}() { ${rnd(2) ? "" : "'use strict'; "}${body} })()`;
}
// rare is true for one key in twenty or so.
var rares = 0;
function rare() { return ++rares % 20 === 0 }

var orderLines = [];
(async () => {
    const sources = programs.map(p => `(function() { ${p} })()`);
    for (let seed = 1; seed <= 400; seed++) sources.push(mixed(seed));
    for (const [i, src] of sources.entries()) {
        steps = [];
        let result;
        try {
            let r = (0, eval)(src);
            if (/^\(function\*/.test(src)) {
                let s = r.next();
                while (!s.done) s = r.next(s.value);
                r = s.value;
            }
            result = name(await r);
        } catch (e) {
            result = e.name;
        }
        orderLines.push((i < programs.length ? programs[i] : i - programs.length + 1) + "\t" + steps.join() + "\t" + result);
    }
})();
function classOrder() { return orderLines.join("\n") }
