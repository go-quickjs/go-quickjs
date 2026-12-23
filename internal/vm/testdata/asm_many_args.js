// asm.js functions of 254 to 300 parameters, called by the module's own code,
// through a table, as an import and from outside the module: a call's
// instruction numbers its arguments in 8 bits.
var asmArgsModule = null;
function asmArgsMake(source) {
  return asmArgsModule = (0, eval)('(function (stdlib, foreign, heap) { "use asm"; ' + source + ' })')(globalThis, { ffi: function () { return arguments.length * 1000 + arguments[arguments.length - 1]; } }, new ArrayBuffer(65536));
}
function asmArgsOf(n, f) { var out = []; for (var i = 0; i < n; i++) out.push(f(i)); return out; }
function asmManyArgs() {
  var lines = [300, 257, 256, 255, 254].map(function (n) {
    var names = asmArgsOf(n, function (i) { return 'a' + i; }), consts = asmArgsOf(n, function (i) { return i + 1; });
    var types = names.map(function (a, i) { return i % 3 === 1 ? a + ' = +' + a + ';' : a + ' = ' + a + ' | 0;'; }).join(' ');
    var given = consts.map(function (c, i) { return i % 3 === 1 ? c + '.5' : c; }).join();
    var sum = '+(a0 | 0) + a1 + ' + (n % 3 === 2 ? 'a' + (n - 1) : '+(a' + (n - 1) + ' | 0)');
    var m = asmArgsMake('var ffi = foreign.ffi; function g(' + names + ') { ' + types + ' return +(' + sum + '); } function f() { return +g(' + given + '); }' +
      ' function t(i) { i = i | 0; return +T[i & 1](' + given + '); } function e() { return ffi(' + consts + ') | 0; } var T = [g, g]; return { f: f, t: t, e: e, g: g };');
    return [n, m.f(), m.t(1), m.e(), m.g.apply(null, consts)].join(' ');
  });
  return lines.join('\n');
}
