// All of a class is strict, whatever the code around it is: each place of
// one, in a sloppy function, with each operation strict code does otherwise.
var classStrictPlaces = {
  heritage: function (e) { return 'class X extends (' + e + ', Object) {}' },
  key: function (e) { return 'class X { [(' + e + ', "k")]() {} }' },
  fieldKey: function (e) { return 'class X { [(' + e + ', "k")] = 1 }' },
  staticKey: function (e) { return 'class X { static [(' + e + ', "k")] = 1 }' },
  getterKey: function (e) { return 'class X { get [(' + e + ', "k")]() {} }' },
  inner: function (e) { return 'class Y { [class X extends (' + e + ', Object) {}.name] = 1 }' },
  arrow: function (e) { return 'class X extends ((() => { ' + e + ' })(), Object) {}' },
  parameter: function (e) { return 'class X extends ((function (a = ' + e + ') { return Object })()) {}' },
  field: function (e) { return 'new (class X { a = (' + e + ') })' },
  staticField: function (e) { return 'class X { static a = (' + e + ') }' },
  staticBlock: function (e) { return 'class X { static { ' + e + ' } }' },
  method: function (e) { return '(new (class X { m() { ' + e + ' } })).m()' },
  constructor: function (e) { return 'new (class X { constructor() { ' + e + ' } })' },
  outside: function (e) { return e }
};
var classStrictOps = [
  'none = 1', 'none += 1', 'none ??= 1', 'none = (globalThis.ran = 1, 2)', '[none] = [1]', '({ a: none } = {})', 'typeof none',
  'undefined = 1', 'undefined = (globalThis.ran = 1, 2)', 'undefined += 1', '[NaN] = [1]', 'NaN++', 'Infinity &&= 1',
  'fixed = 2', 'fixed = (k, fixed + 1)', 'fixed++', '[fixed] = [2]',
  'ice.p = 2', 'ice["p"] = 2', 'ice[k] = 2', 'ice[0] = 2', 'ice.p += 2', 'ice[k] += 2', 'ice[0] += 2', 'ice.p++', '--ice[k]', 'ice[0]++',
  'ice.q = 2', 'ice[k + 1] = 2', 'ice.p &&= 2', 'ice[k] &&= 2', 'ice.z ??= 2', '[ice.p] = [2]', '({ a: ice[k] } = { a: 2 })', '[...ice[0]] = [1]',
  'getter.g = 1', 'getter[g] = 1', '"s".x = 1', '(5)[k] = 1', '"s"[0] = "t"', '"s".length = 3', 'proxy.p = 1', 'proxy[k] = 1',
  'delete ice.p', 'delete ice[k]', 'delete ice[0]', 'delete ice?.p', 'delete ice.none', 'delete [].length', 'delete proxy.p',
  'self = 1', 'self++', '[self] = [1]',
  'eval("none = 1")', 'eval("var declared = 1"), typeof declared', 'eval("ice.p = 2")', 'eval("delete ice.p")',
  '(function () { return this === undefined })() || nothis.p',
  'super.sup = 1', 'super[s] = 1', 'super.sup += 1', 'super[s]++', '[super.sup] = [1]',
  'fine.p = 3', 'fine[k] = 4', 'fine[7] = 5', 'fine.p += 1', 'fine[k]++', 'local = 9', 'arg = 8', 'delete fine.p'];
var classStrictShapes = {
  method: function (b) { return 'm(arg) { ' + b + ' }' },
  with: function (b) { return 'm(arg) { with ({ zzz: 1 }) { ' + b + ' } }' },
  loop: function (b) { return 'm(arg) { for (var i = 0; i < 3; i++) { ' + b + ' } }' },
  generator: function (b) { return '*m(arg) { ' + b + ' }' },
  strict: function (b) { return 'm(arg) { "use strict"; ' + b + ' }' }
};
Object.defineProperty(globalThis, 'fixed', { value: 1, writable: false });
// The outcome of src's function: the first letters of its error's name, or
// ., and ! where it left a global behind.
function classStrictRun(src) {
  delete globalThis.none;
  var out;
  try { out = (0, eval)(src)(); } catch (e) { out = e instanceof Error ? e.name[0] : String(e); }
  return out + ('none' in globalThis ? '!' : '');
}
function classStrict() {
  var lines = [];
  for (var shape in classStrictShapes) for (var place in classStrictPlaces) {
    var line = '';
    classStrictOps.forEach(function (op) {
      if (/super/.test(op) && /^(parameter|field|staticField|staticBlock|method|constructor)$/.test(place)) return;
      var head = 'var ice = Object.freeze({ p: 1, "0": [], k0: 1 }), k = "p", g = "g", s = "sup", local = 1, getter = { get g() { return 1 } },' +
        ' fine = { p: 1, 7: 1 }, proxy = new Proxy({}, { set: function () { return false }, deleteProperty: function () { return false } });';
      var body = classStrictShapes[shape](classStrictPlaces[place](op)).replace(/\}$/, '; return "." }').replace('{', '{ ' + (shape === 'strict' ? '"use strict"; ' : '') + head);
      line += classStrictRun('(function self() { var o = Object.freeze({ __proto__: Object.freeze({ sup: 1 }), ' + body + ' });' +
        ' var r = o.m(1); return r.next ? r.next().value : r })') + ' ';
    });
    lines.push(shape + ' ' + place + ': ' + line.trim());
  }
  // The function's own name, and a with object's property that is gone or
  // cannot be written when the value is made.
  for (var place in classStrictPlaces) {
    var at = classStrictPlaces[place];
    lines.push('names ' + place + ': ' + [
      '(function f() { ' + at('f = 1') + '; return typeof f })', '(function f() { ' + at('f++') + '; return typeof f })',
      '(function f() { with ({}) { ' + at('[f] = [1]') + ' } return typeof f })',
      '(function () { var o = Object.freeze({ q: 1 }); with (o) { ' + at('q = 2') + ' } return o.q })',
      '(function () { var o = Object.freeze({ q: 1 }); with (o) { ' + at('q += 2') + ' } return o.q })'
    ].concat(place === 'outside' ? [] : ['(function () { var o = { q: 1 }; with (o) { ' + at('q = (delete o.q, 2)') + ' } return "q" in o })'])
      .map(classStrictRun).join(' '));
  }
  return lines.join('\n');
}
