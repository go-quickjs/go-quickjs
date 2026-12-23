// asm.js stores whose value is assigned to a variable: H[address] = value
// with the variable in the address, in the value, in both, in every place an
// expression stands. asmStores gives a line for each view and address, a sum
// for each place of what each value's function gives and leaves in the heap.
var asmStoreViews = [['HEAP8', 0, 0], ['HEAPU8', 0, 0], ['HEAP16', 1, 0], ['HEAPU16', 1, 0], ['HEAP32', 2, 0], ['HEAPU32', 2, 0], ['HEAPF32', 2, 1], ['HEAPF64', 3, 1]];
var asmStoreAddresses = [
  function (s) { return s ? 'x >> ' + s : 'x'; },
  function (s) { return s ? '(x + 8) >> ' + s : '(x + 8) | 0'; },
  function (s) { return s ? '(x - 8) >> ' + s : '(x - 8) | 0'; },
  function (s) { return s ? '(x & 1016) >> ' + s : 'x & 1023'; },
  function (s) { return s ? '((x + y) | 0) >> ' + s : '(x + y) | 0'; },
  function (s) { return s ? '(HEAP32[x >> 2] & 1016) >> ' + s : '(HEAP32[x >> 2] & 1016) | 0'; },
  function (s) { return s ? '(x = (x + 8) | 0) >> ' + s : '(x = (x + 8) | 0) | 0'; },
  function (s) { return s ? 'gi >> ' + s : 'gi | 0'; },
  function (s) { return '3'; }
];
var asmStoreInts = ['y', 'x', '(y + 1) | 0', '(x + 1) | 0', '(HEAP32[x >> 2] | 0) + 1 | 0', '7', '(x = y, x) | 0', '(y | 0) > 9 ? x : y', 'imul(x, y) | 0', 'k(x, y) | 0', 'HEAP32[x >> 2] = (y + 3) | 0', 'HEAP32[y >> 2] = x', '(x = (HEAP32[x >> 2] = y) + 8 | 0)', '((x | 0) < (y | 0)) | 0', '~x', '~~d', 'x >>> 1', 'gi = y'];
var asmStoreDoubles = ['d', '+(x | 0)', 'd + 1.5', '+HEAPF64[x >> 3] + 1.0', '(d = d + 2.0, d)', '(y | 0) > 9 ? d : +(x | 0)', '-d', 'HEAPF64[x >> 3] = d * 2.0', '+floor(d)', 'gd = d'];
// S is the store, an assignment expression; I and D say how its value is
// taken as an int and as a double.
var asmStoreIntPlaces = [
  'x = S;', 'gi = S;', 'z = S; x = z;', 'S; x = (x + 1) | 0;', 'x = (S) + x | 0;', 'x = (x + (S)) | 0;', 'x = k((S) | 0, x) | 0;', 'x = k(x, (S) | 0) | 0;', 'x = ffi((S) | 0, x | 0) | 0;', 'x = ((S), y);', 'x = (y, S);', 'x = (y | 0) > 9 ? (S) : x;', 'x = (S) ? x : y;',
  'if (S) x = (x + 16) | 0;', 'while ((n | 0) < 3) { n = (n + 1) | 0; x = S; }', 'do { n = (n + 1) | 0; } while (((x = S) | 0) != 0 & (n | 0) < 3);', 'for (n = 0; (n | 0) < 3; n = (n + 1) | 0, x = S) z = x;', 'switch ((S) | 0) { case 7: x = 1; break; default: x = (x + 2) | 0 }', 'x = z = S;', 'z = x = S;', 'x = HEAP32[x >> 2] = S;', 'x = HEAP32[y >> 2] = S;', 'y = HEAP32[x >> 2] = x = S;'
];
var asmStoreDoublePlaces = ['d = S;', 'gd = S;', 'd = (S) + d;', 'd = d + (S);', 'd = (y, S);', 'd = (y | 0) > 9 ? (S) : d;', 'x = ~~(S);', 'x = HEAP32[x >> 2] = ~~(S);', 'd = HEAPF64[x >> 3] = S;', 'while ((n | 0) < 3) { n = (n + 1) | 0; d = S; }', 'd = +kd(S, x);', 'd = +ffi(+(S), x | 0);'];
var asmStoreModule = null;
// asmStore is what a function for each of values gives of them stored to
// view's address by place, in one module.
function asmStore(view, address, values, place) {
  var buffer = new ArrayBuffer(4096), heap = new Int32Array(buffer);
  function ffi(a, b) { return a * 3 - b; }
  asmStoreModule = (0, eval)('(function (stdlib, foreign, heap) { "use asm";' +
    'var HEAP8 = new stdlib.Int8Array(heap); var HEAPU8 = new stdlib.Uint8Array(heap); var HEAP16 = new stdlib.Int16Array(heap); var HEAPU16 = new stdlib.Uint16Array(heap);' +
    'var HEAP32 = new stdlib.Int32Array(heap); var HEAPU32 = new stdlib.Uint32Array(heap); var HEAPF32 = new stdlib.Float32Array(heap); var HEAPF64 = new stdlib.Float64Array(heap);' +
    'var imul = stdlib.Math.imul; var floor = stdlib.Math.floor; var ffi = foreign.ffi; var gi = 24; var gd = 0.5;' +
    'function k(a, b) { a = a | 0; b = b | 0; return ((a << 1) + b) | 0; } function kd(a, b) { a = +a; b = b | 0; return +(a + +(b | 0)); }' +
    values.map(function (value, i) {
      return 'function f' + i + '(x, y, d) { x = x | 0; y = y | 0; d = +d; var z = 0, n = 0; ' + place.replace('S', view[0] + '[' + address(view[1]) + '] = ' + value) +
        ' return +(+(x | 0) + +(y | 0) * 3.0 + d + +(z | 0) * 5.0 + +(gi | 0) + gd); }';
    }).join('') + ' return { ' + values.map(function (value, i) { return 'f' + i + ': f' + i; }).join() + ' } })')(globalThis, { ffi: ffi }, buffer);
  return values.map(function (value, i) {
    for (var j = 0; j < 64; j++) heap[j] = j * 8;
    var f = asmStoreModule['f' + i], out = f(16, 77, 2.5);
    out = out * 3 + f(40, 5, 3.5);
    for (var j = 0; j < 80; j++) { out = (out * 5 + heap[j] * (j + 1)) % 1000003; heap[j] = 0; }
    return out;
  });
}
function asmStores(views) {
  return (views || asmStoreViews).map(function (view) {
    return asmStoreAddresses.map(function (address) {
      return (view[2] ? asmStoreDoublePlaces : asmStoreIntPlaces).map(function (place) {
        return asmStore(view, address, view[2] ? asmStoreDoubles : asmStoreInts, place).reduce(function (sum, v) { return (sum * 7 + v) % 1000003; });
      }).join(' ');
    }).join('\n');
  }).join('\n');
}
