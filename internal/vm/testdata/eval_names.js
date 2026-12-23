// What a direct eval's declarations of a name meet where the name is bound
// already: a var passes over a catch clause's binding and a with object's
// property to the variable scope, whichever eval of evals declares it.
// Each place answers with the name read in it, by a closure made before the
// eval, and after it.
var evalPlaces = {
  param: 'function (b) { var k = () => b; E; return [r, v(b), v(k)] }',
  var: 'function () { var b = 1, k = () => b; E; return [r, v(b), v(k)] }',
  none: 'function () { var k = () => typeof b; E; return [r, typeof b, v(k)] }',
  outer: 'function () { var b = 1; return (function () { var k = () => b; E; return [r, v(b), v(k)] })().concat(b) }',
  self: 'function b() { var k = () => b; E; return [r, v(b), v(k)] }',
  let: 'function () { let b = 1, k = () => b; E; return [r, v(b), v(k)] }',
  letBlock: 'function () { { let b = 1, k = () => b; E; o = [r, v(b), v(k)] } return o.concat(typeof b) }',
  letBehind: 'function () { let b = 1, k = () => b; try { throw 2 } catch (b) { E; o = [r, v(b), v(k)] } return o.concat(v(b)) }',
  catch: 'function () { try { throw 1 } catch (b) { var k = () => b; E; o = [r, v(b), v(k)] } return o.concat(typeof b) }',
  catchParam: 'function (b) { var j = () => b; try { throw 2 } catch (b) { var k = () => b; E; o = [r, v(b), v(k)] } return o.concat(v(b), v(j)) }',
  catchVar: 'function () { var b = 1; try { throw 2 } catch (b) { let k = () => b; E; o = [r, v(b), v(k)] } return o.concat(v(b)) }',
  catchLet: 'function () { try { throw 2 } catch (b) { { let b = 5; E; o = [r, v(b)] } o.push(v(b)) } return o.concat(typeof b) }',
  catches: 'function (b) { try { throw 2 } catch (b) { try { throw 3 } catch (b) { E; o = [r, v(b)] } o.push(v(b)) } return o.concat(v(b)) }',
  catchArrow: 'function (b) { try { throw 2 } catch (b) { (() => { E; o = [r, v(b)] })(); o.push(v(b)) } return o.concat(v(b)) }',
  with: 'function (b) { var w = { b: 2 }; with (w) { E; o = [r, v(b)] } return o.concat(v(b), v(w.b)) }',
  withNone: 'function () { var w = { b: 2 }; with (w) { E; o = [r, v(b)] } return o.concat(typeof b, v(w.b)) }',
  withCatch: 'function (b) { var w = { b: 2 }; with (w) { try { throw 3 } catch (b) { E; o = [r, v(b)] } } return o.concat(v(b), v(w.b)) }',
  catchWith: 'function (b) { var w = { b: 2 }; try { throw 3 } catch (b) { with (w) { E; o = [r, v(b)] } o.push(v(b)) } return o.concat(v(b), v(w.b)) }',
  class: 'function () { { class b {} E; o = [r, v(b)] } return o.concat(typeof b) }',
  loop: 'function () { for (let b of [1]) { E; o = [r, v(b)] } return o.concat(typeof b) }',
  loopVar: 'function (b) { for (var i = 0; i < 2; i++) { try { throw i } catch (b) { E; o.push(r, v(b)) } } return o.concat(v(b)) }',
  generator: 'function (b) { return [...(function* (b) { try { throw 2 } catch (b) { yield b; E; yield v(b) } yield v(b) })(b)].concat(v(b)) }',
  inDefault: 'function () { return (function (a = (() => { E; return [r, v(b)] })(), b = 4) { return a.concat(v(b)) })() }',
  inDefaultAfter: 'function (b, a = [E1, v(b)]) { return a.concat(v(b)) }',
  inDefaultBefore: 'function () { return (function (a = [E1], b = 4) { return a.concat(v(b)) })() }',
  inDefaultPattern: 'function () { return (function (a = [E1], { b } = { b: 4 }) { return a.concat(v(b)) })() }',
  inDefaultOther: 'function () { return (function (a = [E1, typeof b], c) { return a.concat(typeof b) })() }',
  inDefaultBody: 'function (b, a = () => b) { E; return [r, v(b), v(a)] }'
};
var evalCodes = ['', 'var b = 3', 'var b', 'var b; b = 3', 'function b() { return 9 }', '{ function b() { return 9 } }', 'b = 3', 'b', 'typeof b', 'delete b', 'let b = 3; b', 'const b = 3; (() => b)()', 'class b {}', '"use strict"; var b = 3; b', '"use strict"; function b() { return 9 } b',
  'for (var b of [3]);', 'for (var b in { k: 1 });', 'var { b } = { b: 3 }', 'var [b] = [3]', 'if (0) var b', 'try { throw 7 } catch (b) { var b = 3 }', 'try { throw 7 } catch (e) { var b = e }',
  'eval("var b = 3")', 'eval("eval(\'var b = 3\')")', 'eval("function b() { return 9 }")', 'eval("{ function b() { return 9 } }")', 'eval("let b = 3; b")', 'let c = 1; eval("var b = 3")', 'let b = 6; { eval("b") }', 'let b = 6; eval("var b = 3")', '{ let b = 6; eval("typeof b") }', 'var b = 5; eval("var b = 3")', 'var b = 5; eval("b")',
  '(() => { eval("var b = 3"); return b })()', '(() => eval("b"))()', '(function () { eval("var b = 3") })()', '(() => { var b = 6; eval("var b = 3"); return b })()', 'with ({ b: 8 }) { var b = 3 }', 'with ({ b: 8 }) eval("var b = 3")', 'try { throw 7 } catch (b) { eval("var b = 3") }'];
function evalValue(x) {
  try { if (typeof x === 'function' && /^\(\) =>|return 9 }$/.test(x)) x = x(); return x === undefined ? 'u' : typeof x === 'function' ? 'f' : String(x); } catch (e) { return e.name ? e.name[0] : e; }
}
function evalNames() {
  var lines = [];
  for (var place in evalPlaces) {
    var line = [];
    evalCodes.forEach(function (code) {
      var call = 'eval(' + JSON.stringify(code) + ')';
      var src = evalPlaces[place].replace('E1', 'v(' + call + ')').replace('E;', 'var r; try { r = v(' + call + ') } catch (e) { r = e.name[0] }');
      var out;
      try { out = (0, eval)('(function (v, o) { return (' + src + ')(1) })')(evalValue, []).join(','); } catch (e) { out = e.name[0]; }
      line.push(out);
    });
    lines.push(place + ': ' + line.join(' '));
  }
  return lines.join('\n');
}
