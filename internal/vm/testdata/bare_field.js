// A field written without a value holds undefined, whatever the name undefined
// means where its class is.
var bareClasses = [
  '(class { x }), 1', '(class { static x }), 0', '(class { ["x"] }), 1', '(class { static ["x"] }), 0', '(class { #x; get x() { return this.#x } }), 1',
  '(class { static #x; static get x() { return this.#x } }), 0', '(class extends Object { x }), 1', '(class { x; constructor() { this.y = this.x } }), 1',
  '(class { y = 1; x; static x = 2 }), 1', '(class { static y = 1; static x; x = 2 }), 0', '(class { x = undefined }), 1', '(class { static x = undefined }), 0'
];
var bareScopes = [
  function (c) { return '(function () { return [' + c + '] })()'; },
  function (c) { return '(function (undefined) { return [' + c + '] })(5)'; },
  function (c) { return '(function () { let undefined = 5; return [' + c + '] })()'; },
  function (c) { return '(function () { var undefined = 5; return (() => [' + c + '])() })()'; },
  function (c) { return '(function ({ undefined }) { return [' + c + '] })({ undefined: 5 })'; },
  function (c) { return '(function () { try { throw 5 } catch (undefined) { return [' + c + '] } })()'; },
  function (c) { return '(function () { with ({ undefined: 5 }) return [' + c + '] })()'; },
  function (c) { return '(function () { eval("var undefined = 5"); return [' + c + '] })()'; },
  function (c) { return '(function (undefined) { return eval(' + JSON.stringify('[' + c + ']') + ') })(5)'; },
  function (c) { return '(function () { return [' + c.replace('(class', '(class undefined') + '] })()'; },
  function (c) { return '(function undefined() { return [' + c + '] })()'; }
];
function bareFields() {
  var seen = [];
  var asked = new Proxy({}, { has(t, k) { seen.push(String(k)); return false } });
  (0, eval)('(function (o) { with (o) return new (class { x; static y; ["z"]; #p }) })')(asked);
  return bareScopes.map(function (scope) {
    return bareClasses.map(function (c) {
      var r = (0, eval)(scope(c)), o = r[1] ? new r[0]() : r[0];
      return typeof o.x + ('x' in o);
    }).join(' ');
  }).join('\n') + '\nasked for ' + seen.join();
}
