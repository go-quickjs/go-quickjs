// A binding read before it is made is a ReferenceError, whichever way the
// binding comes to be and whichever way it is read.
var deadReads = {
  name: 'x', type: 'typeof x', assign: 'x = 5', add: 'x += 5', inc: 'x++', dec: '--x', neg: '-x', not: '!x', nullish: 'x ?? 7', orr: 'x || 7', andassign: 'x &&= 7', nullassign: 'x ??= 7',
  pattern: '[x] = [5]', opattern: '({ x } = { x: 5 })', opdef: '({ y: x = 5 } = {})', prop: 'x.p', opt: 'x?.p', call: 'x()', optcall: 'x?.()', newx: 'new x', tag: 'x`a`', template: '`${x}`', concat: '"a" + x + "b"',
  short: '({ x }).x', arr: '[x, 1][0]', spread: '[...[1], x].length', arg: 'String(x)', cmp: 'x === 1', cmpu: 'x === undefined', eqnull: 'x == null', lt: 'x < 1', ins: '({}) instanceof x', inn: '"a" in x', cond: 'x ? 1 : 2', comma: '(0, x)', voidx: 'void x', setprop: 'x.p = 1', index: '[7][x]',
  arrow: '(() => x)()', arrow2: '(() => () => x)()()', fn: '(function () { return x })()', fnset: '(() => { x = 5; return "w" })()', fntype: '(() => typeof x)()', fninc: '(() => x++)()', fnadd: '(() => { x += "a" })()', fnloop: '(() => { for (var j = 0; j < 2; j++) x; return "l" })()', fncmp: '(() => { if (x === undefined) return "u"; return "n" })()',
  gen: '(function* () { yield x })().next().value', method: '({ m() { return x } }).m()', getter: '({ get m() { return x } }).m', cls: 'new (class { m() { return x } })().m()', field: 'new (class { a = x })().a', stat: '(class { static a = x }).a', block: '(class { static r; static { this.r = x } }).r', key: 'new (class { [x] = 1 }) && 1', ext: '(class extends x {}) && 1',
  def: '((a = x) => a)()', def2: '((a = () => x) => a())()', def3: '(function (a = x) { return a })()', ev: 'eval("x")', evt: 'eval("typeof x")', evf: 'eval("(() => x)()")', evs: 'eval("x = 5")', fev: '(() => eval("x"))()', inwith: '(() => { return (function () { return x })() })()', late: '(late = () => x, "-")', latet: '(late = () => typeof x, "-")', lates: '(late = () => { x = 9; return "s" }, "-")', evlate: '(late = eval("() => x"), "-")',
  del: 'delete x', forin: '(() => { for (x in { a: 1 }); return "f" })()', forof: '(() => { for (x of [1]); return "f" })()', self: 'x = x', argobj: '(function () { return arguments[0] })(x)', ret: '(() => { return x })()', thr: '(() => { throw x })()'
};
var deadForms = {
  let: function (r) { return 'out = ' + r + '; let x = 1;' },
  const: function (r) { return 'out = ' + r + '; const x = 1;' },
  class: function (r) { return 'out = ' + r + '; class x { static p = 1 }' },
  letself: function (r) { return 'let x = (out = ' + r + ');' },
  constself: function (r) { return 'const x = (out = ' + r + ');' },
  letpat: function (r) { return 'let [y = (out = ' + r + '), x] = [];' },
  letpat2: function (r) { return 'let { a = (out = ' + r + '), x = 1 } = {};' },
  constpat: function (r) { return 'const { [(out = ' + r + ', "k")]: x } = {};' },
  patself: function (r) { return 'let [x = (out = ' + r + ')] = [];' },
  list: function (r) { return 'let y = (out = ' + r + '), x = 1;' },
  hoisted: function (r) { return 'out = f(); let x = 1; function f() { return ' + r + ' }' },
  blockfn: function (r) { return '{ out = f(); let x = 1; function f() { return ' + r + ' } }' },
  switch: function (r) { return 'switch (1) { case 0: let x = 1; case 1: out = ' + r + ' }' },
  switchc: function (r) { return 'switch (1) { case 0: const x = 1; case 1: out = ' + r + ' }' },
  switchcls: function (r) { return 'switch (1) { case 0: class x {} case 1: out = ' + r + ' }' },
  switchf: function (r) { return 'switch (1) { case 0: let x = 1; case 1: out = f(); function f() { return ' + r + ' } }' },
  switchtest: function (r) { return 'switch (1) { case (out = ' + r + ', 1): let x = 1 }' },
  loop: function (r) { return 'for (var i = 0; i < 3; i++) { if (i == 2) out = ' + r + '; let x = i; (() => x) }' },
  loop2: function (r) { return 'for (var i = 0; i < 3; i++) { if (i == 2) out = ' + r + '; const x = i; }' },
  loopfn: function (r) { return 'var g; for (var i = 0; i < 3; i++) { if (i == 2) out = f(); let x = i; function f() { return ' + r + ' } }' },
  forof: function (r) { return 'for (let x of (out = ' + r + ', [1]));' },
  forin: function (r) { return 'for (const x in (out = ' + r + ', { a: 1 }));' },
  forhead: function (r) { return 'for (let y = (out = ' + r + '), x = 1; false;);' },
  forofpat: function (r) { return 'for (let [y = (out = ' + r + '), x] of [[]]);' },
  forheadc: function (r) { return 'for (const x = (out = ' + r + '); false;);' },
  param: function (r) { return '(function (a = (out = ' + r + '), x) {})()' },
  parampat: function (r) { return '(function ({ a = (out = ' + r + '), x }) {})({ x: 1 })' },
  parampat2: function (r) { return '(function (a = (out = ' + r + '), { x }) {})(undefined, { x: 1 })' },
  parammethod: function (r) { return '({ m(a = (out = ' + r + '), [x]) {} }).m(undefined, [1])' },
  paramself: function (r) { return '(function (x = (out = ' + r + ')) {})()' },
  paramrest: function (r) { return '(function (a = (out = ' + r + '), ...x) {})()' },
  paramarrow: function (r) { return '((a = (out = ' + r + '), x) => {})()' },
  paramgen: function (r) { return '(function* (a = (out = ' + r + '), x) {})()' },
  paramasync: function (r) { return '(async (a = (out = ' + r + '), x) => {})().catch(() => {})' },
  catchpat: function (r) { return 'try { throw {} } catch ({ a = (out = ' + r + '), x }) {}' },
  catchself: function (r) { return 'try { throw {} } catch ({ x = (out = ' + r + ') }) {}' },
  ext: function (r) { return 'class x extends (out = ' + r + ', Object) {}' },
  clskey: function (r) { return 'class x { [(out = ' + r + ', "k")]() {} }' },
  clskeyx: function (r) { return 'var c = class x { static [(out = ' + r + ', "k")] = 1 }' },
  clsfieldlate: function (r) { return 'class x { static a = (out = ' + r + ') }' },
  afterthrow: function (r) { return 'try { null.a; } catch { try { out = ' + r + '; let x = 1 } finally {} }' },
  fin: function (r) { return 'try { } finally { out = ' + r + '; let x = 1 }' },
  using: function (r) { return '{ out = ' + r + '; using x = null; }' },
  usingself: function (r) { return '{ using x = (out = ' + r + ', null); }' },
  gen: function (r) { return '(function* () { out = ' + r + '; let x = yield 1; })().next()' },
  async: function (r) { return '(async function () { out = ' + r + '; let x = await 1; })().catch(() => {})' },
  label: function (r) { return 'l: { if (out === "none") break l; let x = 1; } { out = ' + r + '; let x = 2 }' }
};
var deadWraps = {
  function: function (b) { return '(function () { ' + b + ' })()' },
  strict: function (b) { return '(function () { "use strict"; ' + b + ' })()' },
  eval: function (b) { return '(function () { eval(' + JSON.stringify(b) + ') })()' }
};
function deadValue(v) {
  if (v !== null && (typeof v === 'object' || typeof v === 'function')) return typeof v;
  try { return String(v); } catch (e) { return 'no value'; }
}
// The outcome of a program: its error's first letter or ., what it read, and
// what a closure it left behind reads after it.
function deadRun(src) {
  globalThis.out = globalThis.late = undefined;
  var res = '.';
  try { (0, eval)(src); } catch (e) { res = e instanceof Error ? e.name[0] : '^' + deadValue(e); }
  if (out !== undefined) res += deadValue(out);
  if (late) try { res += '/' + deadValue(late()); } catch (e) { res += '/' + e.name[0]; }
  return res;
}
function deadZones() {
  var lines = [];
  for (var w in deadWraps) for (var f in deadForms) {
    var line = [];
    for (var r in deadReads) line.push(deadRun(deadWraps[w](deadForms[f](deadReads[r]))));
    lines.push(w + ' ' + f + ': ' + line.join(' '));
  }
  return lines.join('\n');
}
