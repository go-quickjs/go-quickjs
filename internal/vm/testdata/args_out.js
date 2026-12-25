// Random programs whose functions' arguments object gets out -- through an
// odd key's getter up its chain, or an apply of the program's own -- and is
// kept, written through with values of every kind and handed on again while
// the function goes on: in loops, generators, async functions, methods and
// recursions, strict and sloppy. argsOutSource gives the program of a seed,
// an expression whose value is a function: called once the program's jobs
// have run, it gives a hash of everything the program saw.
// args_out.want has the seeds the tests run, each with its answer.
var argsOut = { kept: function () {} };
Object.defineProperty(Object.prototype, 'leak', { configurable: true, get: function () { argsOut.kept(this); return 0; } });
function argsOutSource(seed) {
  let s = seed * 2654435761 >>> 0 || 1; const rnd = k => { s ^= s << 13; s >>>= 0; s ^= s >>> 17; s ^= s << 5; s >>>= 0; return s % k; };
  const pick = (...a) => a[rnd(a.length)];
  const kind = () => pick("1", "2.5", "'q'", "'77'", "OBJ", "undefined", "null", "true", "-0", "ARR", "NaN", "10n");
  let b = `var held = null, log = [], OBJ = { x: 1, toString: function () { return 'O' } }, ARR = [3], K = [${[0, 0, 0, 0].map(kind)}], vi = 0;
var keeps = { apply: function (x, l) { held = l; return l.length } }, writes = { apply: function (x, l) { l[0] = K[vi & 3]; held = l; return 1 } };
function show() { var r = ''; for (var i = 0; i < arguments.length; i++) r += t(arguments[i]) + ','; return r }
function count() { return arguments.length }
function t(v) { if (v instanceof Error) return 'E' + v.name; return typeof v + ':' + (Object.is(v, -0) ? '-0' : String(v)) }
function poke(i, k) { if (held && typeof held === 'object') held[i] = K[k] }
function peek(i) { return held ? t(held[i]) : '-' }
var dep = 0, left = 0; function Q(v) { if (v && typeof v.then === 'function') { v.then(count, count); return 'P' } return v && typeof v.next === 'function' ? 'G' : v }
var KO = { toString: function () { vi++; return ${pick("'leak'", "'none'", "'0'", "'length'")} } };
`;
  const F = 4;
  for (let f = 0; f < F; f++) {
    const k = pick("function", "function", "function", "function", "function*", "async function", "method");
    const params = pick("a", "a, b", "a, b", "a, b, c", "a, b = 2", k === "function" ? "a, a" : "a");
    const strict = !params.includes("=") && params !== "a, a" && rnd(6) === 0, two = params.includes("b"), fwd = rnd(3) === 0, assigns = rnd(4) === 0, cap = rnd(8) === 0;
    const p = () => two && rnd(3) === 0 ? "b" : "a";
    const read = () => pick(`t(${p()})`, `t(${p()})`, `(typeof ${p()} === 'number' ? ${p()} + 1 : 0)`, `(typeof ${p()} === 'string' ? ${p()}.length : 'n')`, `('' + ${p()})`, `(${p()} === K[1])`, `(${p()} ? 1 : 0)`);
    const when = () => pick("", `if (i === ${rnd(45)}) `, `if (i > ${30 + rnd(12)}) `, `if (i % ${2 + rnd(9)} === 0) `);
    const key = () => pick("'leak'", "'leak'", "'none'", "0", "1", "5", "KO", "k", "'length'", "-1", "1.5", "Symbol.toStringTag");
    const stmt = () => {
      switch (rnd(fwd ? 17 : 13)) {
        case 0: case 1: return when() + `poke(${rnd(3)}, ${rnd(4)});`;
        case 2: case 3: return when() + `s += ${read()};`;
        case 4: return when() + `s += t(arguments[${key()}] === held);`;
        case 5: return when() + `arguments[i === ${rnd(45)} ? 'leak' : ${pick(0, 1)}];`;
        case 6: return k === "function*" ? when() + `yield ${read()};` : k === "async function" ? when() + "await 0;" : `s += ${read()};`;
        case 7: return assigns ? when() + `${p()} = ${pick("i", "'as'", "K[2]", "i + 0.5")};` : when() + `s += peek(${rnd(2)});`;
        case 8: return `try { ${when()}{ s += arguments[${key()}]; if (i % 7 === 3) throw i; } } catch (e) { s += t(e); } finally { s += ${read()}; }`;
        case 9: return `{ let j = i; ${when()}fs[i & 3] = function (v) { if (v) j = v; return t(j) + ${rnd(3) ? "''" : p()} }; if (fs[${rnd(4)}]) s += fs[${rnd(4)}] ? fs[i & 3] ? fs[i & 3](${pick("0", "'z'")}) : '' : ''; }`;
        case 10: return when() + `if (dep < 2 && left-- > 0) { dep++; try { r = Q(F${f}(${pick("i", "K[1]", p())}, 'rec')) } catch (e) { s += t(e) } finally { dep-- } }`;
        case 11: return when() + `sw = [${pick("show, count", "keeps, writes", "count, keeps", "writes, show")}];`;
        case 12: return `L: { try { ${when()}break L; s += ${read()}; } finally { ${when()}poke(${rnd(2)}, ${rnd(4)}); s += ${read()}; } }`;
        default: return when() + `r = Q(${pick("sw[0]", "sw[1]", "keeps", "show", f ? "F" + rnd(f) : "count")}.apply(${pick("null", "this")}, arguments));`;
      }
    };
    const cut = " if (s.length > 60) s = s.slice(-30);";
    let body = (strict ? "'use strict'; " : "") + `var r = 0, s = '', fs = [], k = ${pick("'leak'", "'none'", "1")}; ` + (cap ? "function inner() { return a } " : "");
    for (let j = rnd(3); j > 0; j--) body += stmt().replace(/\bi\b/g, String(rnd(40))) + " ";
    body += `for (var i = 0; i < ${pick(12, 45, 70)}; i++) { ` + Array.from({ length: 1 + rnd(4) }, stmt).join(" ") + cut + " } ";
    body += `return s + t(r) + ${read()}${cap ? " + t(inner())" : ""};`;
    b += k === "method" ? `var F${f} = ({ m(${params}) { ${body} } }).m;\n` : `${k} F${f}(${params}) { ${body} }\n`;
  }
  b += `var sw = [show, count];
function str(v) { if (v && typeof v.next === 'function') { var o = '', x, k = 0; while (k++ < 80 && !(x = v.next()).done) o += t(x.value) + ';'; return o + (x && t(x.value)) } if (v && typeof v.then === 'function') { v.then(function (x) { log.push(t(x)) }, function (e) { log.push('E' + e.name) }); return 'P' } return t(v) }
function run(d, f, x) { return d ? run(d - 1, f, x) : str(f(x, K[x & 3], 'z')) }
var h = 7; function mix(t) { for (var i = 0; i < t.length; i++) h = (h * 31 + t.charCodeAt(i)) | 0 }
var FS = [${Array.from({ length: F }, (_, i) => "F" + i)}], A = [${kind()}, 5, 'w', ${kind()}], per = [];
for (var round = 0; round < 80; round++) { if (round % 25 === 15) sw = [keeps, writes]; if (round % 25 === 0) sw = [show, count];
  for (var q = 0; q < ${F}; q++) { try { mix(run(round % 5 === 2 ? 40 : 0, FS[q], A[(round >> 3) & 3])) } catch (e) { mix('T' + e.name) } } per.push(h); left = 6 }
`;
  return `(function () { argsOut.kept = function (o) { if (Object.prototype.toString.call(o) === '[object Arguments]') held = o };
${b}return function () { mix(log.join('')); return h } })()`;
}
