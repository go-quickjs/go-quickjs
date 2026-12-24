// The value of a try statement in top-level code is its catch clause's where
// the block throws, and undefined where the clause has none, whatever the
// block's statements gave before.
var tryBlocks = ['', '1;', '1; throw 2;', '1; null.x;', 'throw 2;', '1; { 2; throw 3 }', 'for (var i of [1, 2]) { i; if (i > 1) throw i }', 'try { 1; throw 2 } catch { }  throw 3;', 'try { 1; throw 2 } finally { 3 }'];
var tryClauses = ['catch { }', 'catch { 7 }', 'catch { ; }', 'catch { function f() {} }', 'catch (e) { var z = e }', 'catch (e) { e }', 'catch ({ a = 5 }) { }', 'catch { if (0) 7 }', 'catch { { } }', 'catch { eval("") }',
  'catch { } finally { 8 }', 'catch { 7 } finally { 8 }', 'catch { try { 9; throw 1 } catch { } }', 'finally { 8 }'];
var tryPlaces = [
  function (s) { return s }, function (s) { return '6; ' + s }, function (s) { return s + ' var after;' }, function (s) { return '"use strict"; 6; ' + s },
  function (s) { return 'if (1) { 6; ' + s + ' }' }, function (s) { return 'do { 6; ' + s.replace('{ 7 }', '{ 7; break }').replace('{ }', '{ break }') + ' } while (0)' }, function (s) { return 'for (var j = 0; j < 2; j++) { ' + s.replace('{ }', '{ continue }') + ' }' },
  function (s) { return 'l: { 6; ' + s.replace('{ }', '{ break l }') + ' }' }, function (s) { return 'switch (1) { case 1: 6; ' + s + ' }' }, function (s) { return 'with ({}) { 6; ' + s + ' }' }];
function tryValues() {
  return tryPlaces.map(function (place) {
    return tryBlocks.map(function (b) {
      return tryClauses.map(function (c) {
        try { var v = (0, eval)(place('try { ' + b + ' } ' + c)); return v === undefined ? 'u' : v instanceof Error ? v.name : String(v); } catch (e) { return 'throws ' + (e && e.name || e); }
      }).join(' ');
    }).join('\n');
  }).join('\n');
}
