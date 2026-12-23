// The names a parameter list's patterns bind are parameters: the list's
// defaults see them, before the pattern in their dead zone, and the body's
// declarations and a direct eval's are what they are beside a parameter.
var paramLists = [
  ['{ b }', '{ b: 1 }'], ['[b]', '[1]'], ['{ x: [b] }', '{ x: [1] }'], ['{ ...b }', '1'], ['[...b]', '[1]'], ['...[b]', '1'],
  ['{ b = D }', '{}'], ['{ b } = D', 'undefined'], ['{ [(D, "k")]: b }', '{ k: 1 }'],
  ['a = D, { b }', 'undefined, { b: 1 }'], ['{ a = D, b }', '{ b: 1 }'], ['a = D, ...[b]', 'undefined, 1'], ['[a = D] = [], [b] = [1]', ''],
  ['{ b }, a = D', '{ b: 1 }'], ['{ b, a = D }', '{ b: 1 }'], ['[b], { a = D }', '[1], {}'], ['c, { b }, a = D', '0, { b: 1 }']];
var paramDefaults = ['0', '() => b', '() => { b = 4 }', 'b', 'typeof b', '(() => b)()', 'eval("b")', 'eval("typeof b")', 'eval("() => b")', 'b = 3', '(() => { b = 3 })()', '() => eval("b")', 'eval("var d = 1"), 2'];
var paramBodies = ['', 'var b;', 'var b = 2;', 'function b() {}', '{ function b() {} }', 'eval("var b = 3");', 'eval("function b() {}");', 'eval("{ function b() {} }");', 'b = 5;',
  'b += "z";', 'for (var b of [7]);', '{ let b = 9; }', 'delete b;', '(() => { b = 6 })();', 'arguments[0] = 8;', 'eval("b = 7");', 'var arguments;'];
var paramKinds = {
  function: function (p, b) { return '(function (' + p + ') { ' + b + ' })' },
  itself: function (p, b) { return '(function b(' + p + ') { ' + b + ' })' },
  arrow: function (p, b) { return '((' + p + ') => { ' + b + ' })' },
  method: function (p, b) { return '({ m(' + p + ') { ' + b + ' } }).m' },
  generator: function (p, b) { return '(function (...z) { return (function* (' + p + ') { ' + b + ' })(...z).next().value })' }
};
function paramValue(v, deep) {
  if (typeof v === 'function') try { return '>' + (/^\(|^=>|=>/.test(String(v)) ? deep === 3 ? '' : paramValue(v(), (deep || 0) + 1) : 'f'); } catch (e) { return '>' + e.name[0]; }
  if (Array.isArray(v)) return '[' + v + ']';
  try { return v && typeof v === 'object' ? 'o' : v === undefined ? 'u' : String(v); } catch (e) { return 'no value'; }
}
function paramRun(kind, list, def, body) {
  globalThis.b = 'g';
  var end = (/\ba\b/.test(list[0]) ? ' var r = [v(b), v(a), v(b)]' : ' var r = [v(b)]') + '; return r.join(",")';
  try {
    var made = (0, eval)('(function (v) { return ' + paramKinds[kind](list[0].replace('D', def), body + end) + ' })')(paramValue);
    return made.apply(null, (0, eval)('[' + list[1] + ']'));
  } catch (e) { return e instanceof Error ? e.name[0] : String(e); }
}
function paramNames() {
  var lines = [];
  for (var kind in paramKinds) paramLists.forEach(function (list) {
    var line = [];
    if (/D/.test(list[0])) paramDefaults.forEach(function (def) { line.push(paramRun(kind, list, def, '')); });
    paramBodies.forEach(function (body) { paramDefaults.slice(0, /D/.test(list[0]) ? 3 : 1).forEach(function (def) { line.push(paramRun(kind, list, def, body)); }); });
    lines.push(kind + ' ' + list[0] + ': ' + line.join(' '));
  });
  return lines.join('\n');
}
