// What a direct eval declares meets the functions its caller's body declares:
// a function of any kind at the top level of a body is a var's, and one in a
// block a lexical binding, which stops the eval's var.
var bodyFunctions = ['function g() { return 1 }', 'async function g() { return 1 }', 'function* g() { yield 1 }', 'async function* g() {}', 'l: function g() {}'];
var evalDeclares = ['var g = 4', 'var g', 'function g() { return 4 }', 'async function g() { return 4 }', 'function* g() {}', '{ function g() { return 5 } }', 'for (var g of [7]);', 'let g = 1; g', '"use strict"; var g = 1; g'];
var evalPlaces = [
  function (f, e) { return f + ' ' + e }, function (f, e) { return f + ' { ' + e + ' }' }, function (f, e) { return e + '; ' + f },
  function (f, e) { return f + ' with ({ g: 9 }) { ' + e + ' }' }, function (f, e) { return f + ' (() => { ' + e + ' })()' },
  function (f, e) { return f + ' { let g = 8; ' + e + ' }' }, function (f, e) { return '{ ' + f + ' ' + e + ' }' }, function (f, e) { return f + ' { ' + f + ' ' + e + ' }' },
  function (f, e) { return f + ' switch (1) { case 0: ' + f + ' case 1: ' + e + ' }' }];
function evalFunctions() {
  var show = 'var t = function (v) { return typeof v === "function" ? v.constructor.name + (/4|5/.exec(v) || "") : typeof v === "undefined" ? "u" : String(v) };';
  return bodyFunctions.map(function (f) {
    return evalPlaces.map(function (place) {
      return evalDeclares.map(function (e) {
        try {
          return (0, eval)('(function () { ' + show + ' ' + place(f, 'try { eval(' + JSON.stringify(e) + ') } catch (e) { return e.name }') + '; return [t(typeof g === "undefined" ? void 0 : g), delete g, typeof g].join() })')();
        } catch (e) { return e.name; }
      }).join(' ');
    }).join('\n');
  }).join('\n');
}
