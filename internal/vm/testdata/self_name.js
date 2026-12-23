// A function expression's own name is a binding outside its body: a with
// object of the body and a direct eval's var come before it, whichever way the
// name is used.
var selfForms = [
  function (u) { return '(function f(n) { ' + u + ' })' },
  function (u) { return '(function f(n) { with ({ f: "w" }) { ' + u + ' } })' },
  function (u) { return '(function f(n) { with ({ f: "w" }) with ({ g: 1 }) { ' + u + ' } })' },
  function (u) { return '(function f(n) { with ({ g: 1 }) { ' + u + ' } })' },
  function (u) { return '(function f(n) { eval("var f = 1"); ' + u + ' })' },
  function (u) { return '(function f(n) { eval("var g = 1"); ' + u + ' })' },
  function (u) { return '(function f(n) { eval("function f() { return 5 }"); ' + u + ' })' },
  function (u) { return '(function f(n) { eval("var f = 1; delete f"); ' + u + ' })' },
  function (u) { return '(function f(n) { with ({ f: "w" }) { eval("var f = 1"); ' + u + ' } })' },
  function (u) { return '(function f(n) { eval("var f = 1"); with ({ g: 1 }) { ' + u + ' } })' },
  function (u) { return '(function f(n) { with ({ f: "w" }) return (function () { ' + u + ' })() })' },
  function (u) { return '(function f(n) { eval("var f = 1"); return (() => { ' + u + ' })() })' },
  function (u) { return '(function f(n) { return (function () { eval("var f = 1"); ' + u + ' })() })' },
  function (u) { return '(function f(n) { return (function () { with ({ f: "w" }) { ' + u + ' } })() })' },
  function (u) { return '(function f(n) { eval("with ({ f: 2 }) (function () { ' + u.replace(/"/g, "'").replace(/return/g, '') + ' })()"); return typeof f })' },
  function (u) { return '(function f(n, a = eval("var f = 1")) { ' + u + ' })' },
  function (u) { return '(function f(n, a = () => f) { with ({ f: "w" }) { ' + u + ' } })' },
  function (u) { return '(function f(n) { var f = 3; with ({ g: 1 }) { ' + u + ' } })' },
  function (u) { return '(function f(n) { with ({ f: "w" }) { ' + u + ' } var f })' },
  function (u) { return '(function f(n) { { let f = 4; with ({ f: "w" }) { ' + u + ' } } })' },
  function (u) { return '(function f(n) { with ({ f: "w" }) { let f = 4; ' + u + ' } })' },
  function (u) { return '(function* f(n) { with ({ f: "w" }) { ' + u + ' } })' },
  function (u) { return 'with ({ f: "w" }) (function f(n) { ' + u + ' })' },
  function (u) { return 'with ({ f: "w" }) (function f(n) { with ({ g: 1 }) { ' + u + ' } })' }
];
var selfUses = ['return typeof f', 'return f', 'return (() => typeof f)()', 'return (function () { return typeof f })()', 'return eval("typeof f")', 'return eval("(() => typeof f)()")', 'return (() => eval("typeof f"))()',
  'f = 8; return typeof f', 'f = 8; return (() => typeof f)()', 'f += "s"; return typeof f', 'f++; return typeof f', 'f--; return f', '[f] = [8]; return typeof f', '(() => { f = 8 })(); return typeof f', 'eval("f = 8"); return typeof f',
  'f &&= 0; return typeof f', 'f ??= 0; return typeof f', 'return n ? f(0) : "in"', 'return delete f', 'return delete f, typeof f', 'return `${typeof f}`', 'for (f of [1, 2]); return typeof f', 'for (var k in { a: 1 }) f = k; return f', 'return { f }.f', 'return typeof (class extends (f = Object, Object) {})'];
function selfNames() {
  return selfForms.map(function (form) {
    return selfUses.map(function (use) {
      try {
        var v = (0, eval)(form(use))(1);
        if (v && v.next) v = v.next().value;
        return typeof v === 'function' ? 'fn' : v && typeof v === 'object' ? 'ob' : String(v);
      } catch (e) { return e.name[0]; }
    }).join(' ');
  }).join('\n');
}
