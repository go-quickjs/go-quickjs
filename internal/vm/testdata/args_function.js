// A function named arguments that a body declares is what the name means in
// it, whatever the parameter list is and however the body uses the name.
var argParams = ['', 'x', '...x', 'a = 1', 'a = 1, ...x', '{ a }', '[a]', 'a, [b]', 'a = arguments[0]', 'a = () => arguments[0]'];
var argDecls = [
  'function arguments() {}', 'function* arguments() {}', 'async function arguments() {}', 'L: function arguments() {}',
  'function arguments() { return 1 } function arguments(a, b) { return 2 }', 'let arguments = [7, 8, 9];'
];
var argUses = [
  'return arguments.length', 'return arguments[0]', 'return typeof arguments', 'arguments[0] = 1; return arguments[0]', 'arguments[0]++; return arguments[0]',
  'return argHanded.apply(null, arguments)', 'return argHanded.apply(null, arguments) + arguments.length', 'return (() => arguments.length)()',
  'delete arguments[0]; return arguments[0]', 'arguments = [4]; return arguments[0]', 'return eval("arguments.length")', 'return arguments?.length'
];
var argKinds = [
  function (p, b) { return '(function (' + p + ') {' + b + '})'; },
  function (p, b) { return '(class { static m(' + p + ') { return (0, eval)("(function (' + p + ') {" + ' + JSON.stringify(b) + ' + "})").apply(null, arguments) } }).m'; },
  function (p, b) { return '(function (z) { return [...(function* (' + p + ') {' + b.replace(/return /g, 'yield ') + '})(z, 6, 5)][0] })'; }
];
function argHanded() { return 'h' + arguments.length; }
function argsFunctions() {
  return argKinds.map(function (kind) {
    return argDecls.map(function (decl) {
      return argParams.map(function (params) {
        return argUses.map(function (use) {
          return [decl + ' ' + use, use.replace(/return (.*)/, 'var r = $1; ') + decl + ' return r'].map(function (body) {
            try { return String((0, eval)(kind(params, body))([5], [6])); } catch (e) { return e.name[0]; }
          }).join('|');
        }).join(' ');
      }).join('\n');
    }).join('\n');
  }).join('\n');
}
