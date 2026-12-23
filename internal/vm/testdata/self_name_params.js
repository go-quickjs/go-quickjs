// A function expression's own name, seen from its parameter list, is the
// function whatever the body declares by that name.
var ownParams = [
  'a = () => f', 'a = function () { return f }', 'a = class { static m() { return f } }.m', 'a = eval("() => f")', 'a = (v => () => v)(f)',
  '{ a = () => f } = {}', '[a = () => f] = []', 'a = () => f, ...rest', 'a = () => eval("f")', 'a = () => (() => f)()', 'a = () => { f = 9; return f }',
  'a = () => { "use strict"; f = 9; return f }', 'f, a = () => f', 'a = () => typeof f, b = f'
];
var ownBodies = [
  '', 'let f = 1;', 'const f = 1;', 'class f {}', 'var f = 1;', 'function f() {}', '{ function f() {} }', '{ let f = 1; a(); }', 'let f = 1; { let f = 2; }', 'let f = 1; (() => { f = 3 })();',
  'let f = 1; eval("f = 4");', 'try { f; (() => f)(); } catch (e) { a.e = e.name } let f = 1;', 'let f = 1; try { eval("var f = 2") } catch (e) { a.e = e.name }', 'for (let f of [1]) a(); let f = 1;', 'let [f] = [1];', 'eval("var f = 1");'
];
var ownKinds = [
  function (p, b) { return '(function f(' + p + ') {' + b + ' return [a, f, () => f] })()'; },
  function (p, b) { return '(function* f(' + p + ') {' + b + ' yield [a, f, () => f] })().next().value'; },
  function (p, b) { return '(function f(' + p + ') {"no directive", 0; ' + b + ' return (() => [a, f, () => f])() })()'; },
  function (p, b) { return 'with ({ f: "w", g: 1 }) (function f(' + p + ') {' + b + ' return [a, eval("f"), () => eval("f")] })()'; }
];
function ownName(f) {
  try { var v = f(); return typeof v === 'function' ? 'F' : v === undefined ? 'u' : String(v)[0]; } catch (e) { return e.name[0]; }
}
function ownNames() {
  return ownKinds.map(function (kind) {
    return ownBodies.map(function (body) {
      return ownParams.map(function (params) {
        delete globalThis.f;
        try { var r = (0, eval)(kind(params, body)); } catch (e) { return e.name; }
        return ownName(r[0]) + ownName(function () { return r[1] }) + ownName(r[2]) + (r[0].e || '').slice(0, 1) + ('f' in globalThis ? '!' : '');
      }).join(' ');
    }).join('\n');
  }).join('\n');
}
