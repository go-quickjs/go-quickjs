// A function that a sloppy body declares by the name of a plain parameter is
// the parameter's new value, which the arguments object's index shows too.
var apfParams = ['a', 'a, b', 'b, a', 'a, a', 'a, b, c'];
var apfDecls = [
  'function a() {}', 'function* a() {}', 'async function a() {}', 'function a() { return 1 } function a() { return 2 }', 'function a() {} function b() {}',
  'var a; function a() {}', 'function a() {} var a = 8;', 'function a() {} a = 9;', 'function a() {} arguments[0] = 7;', 'function a() { a = 6 } a();',
  'function a() {} (() => { a = 4 })();', '{ function a() {} }', 'function a() {} { let a = 3; a++ }', 'function a() {} delete arguments[0];',
  'function a() {} delete arguments[0]; a = 9;', 'function a() {} delete arguments[0]; arguments[0] = 7;', 'function a() {} arguments[1] = 7;', 'function a() {} eval("a = 3");',
  'function a() {} eval("arguments[0] = 3");', 'function a() {} eval("function a() {} arguments[1] = 3");', 'var g = () => a; function a() {} arguments[0] = g;'
];
var apfUses = [
  'arguments[0]', 'arguments[1]', 'a', 'arguments.length', 'apfHanded.apply(null, arguments)', '(() => arguments[0])()', '(r => r[0])(arguments)', 'eval("arguments[0]")',
  'eval("a")', '[...arguments].map(apfShow).join()', '(() => a)()', '(arguments[0] = 5, a)', '(a = 5, arguments[0])'
];
var apfKinds = [
  function (p, b) { return '(function (' + p + ') { ' + b + ' })'; },
  function (p, b) { return '(function a(' + p + ') { ' + b + ' })'; },
  function (p, b) { return '(function (' + p + ') { "use strict"; ' + b + ' })'; },
  function (p, b) { return '(function (' + p + ', ...z) { ' + b + ' })'; },
  function (p, b) { return '((g) => function (...v) { return g.apply(this, v).next().value })(function* (' + p + ') { ' + b.replace('return', 'yield') + ' })'; },
  function (p, b) { return '((g) => function (...v) { apfGiven = "none"; g.apply(this, v); return apfGiven })(async function (' + p + ') { ' + b.replace('return', 'apfGiven =') + ' })'; }
];
// Two parameters of one name are left out where a function is async.
var apfLists = apfKinds.map((_, i) => apfParams.filter(p => i < 5 || p !== 'a, a'));
var apfGiven, apfArgs = [[1, 2], [1], []];
function apfShow(v) { return typeof v === 'function' ? 'F' : v === undefined ? 'u' : String(v); }
function apfHanded() { return Array.prototype.map.call(arguments, apfShow).join('/'); }
function argsParamFunctions() {
  return apfKinds.map(function (kind, i) {
    return apfDecls.map(function (decl) {
      return apfLists[i].map(function (params) {
        return apfUses.map(function (use) {
          var f;
          return apfArgs.map(function (args) {
            try { return apfShow((f = f || (0, eval)(kind(params, decl + ' return ' + use))).apply(null, args)); } catch (e) { return e.name[0]; }
          }).join('|');
        }).join(' ');
      }).join('\n');
    }).join('\n');
  }).join('\n');
}
