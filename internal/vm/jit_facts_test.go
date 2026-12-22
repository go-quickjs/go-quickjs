//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// The package's tests' runtimes have each compile's SSA checked after
// every pass of Optimize (ssa.Func's CheckPasses): a pass that leaves a
// use of a value no longer in the function, or one that does not dominate
// its use, panics there, naming the pass, where the backend had refused
// the compile and the test passed on the interpreter's answer.
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) { c.jit.ssaChecked, c.jit.boundStrict = true, true })
}

// jitFactsSetup's functions read what they read before, or what they
// stored, where something between may have written it -- through another
// name of the object, a setter, a proxy, a call, another view of a typed
// array's buffer -- or not, each answer the interpreter's.
const jitFactsSetup = `
function P(x, y) { this.x = x; this.y = y; this.q = {z: 1}; }
function twoNames(a, b) { var s = a.x; b.x = s + 1; return a.x + s; }
function forward(o, v) { o.x = v; return o.x * 2 + o.y; }
function viaCall(o, f) { var a = o.x; f(o); return o.x - a; }
function bump(p) { p.x += 7; }
function same(p) { return p.y; }
function bumpCalled(p, n) { if (n > 0) { p.x += 7; bumpCalled(p, n - 1); } }
function bumpWith(p) { with (p) { x += 7; } }
function callBetween(o) { var a = o.x; bumpCalled(o, 2); var b = o.x; bumpWith(o); return o.x - a + b; }
function S() { this._v = 1; }
S.prototype = { set v(n) { this._v = n * 10; }, get v() { return this._v; } };
function viaSetter(o) { var a = o._v; o.v = a + 2; return o._v + a; }
function viaProxy(o) { var a = o.x; o.x = a + 5; return o.x + a; }
function elems(a, b, i) { var s = a[i]; b[i] = s + 1; return a[i] + s; }
function trunc(t, i, v) { t[i] = v; return t[i] + t[i]; }
function holes(a, i) { var x = a[i]; var y = a[i]; return x === y ? String(x) : 'differ'; }
function lens(a) { var n = a.length; a.push(1); var m = a.length; return m - n + a.length; }
function deoptAfter(o, v) { o.x = v; var y = o.x; return y + o.q.z; }
function loopRead(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.x + o.y; return s; }
function loopWrite(o, n) { for (var i = 0; i < n; i++) o.x = o.x + o.y; return o.x; }
function loopCall(o, n, f) { var s = 0; for (var i = 0; i < n; i++) { s += o.x; f(o); } return s; }
function am3(a, i, n) { var c = 0; for (var k = 0; k < n; k++) { var l = a[i] & 0x3fff; var h = a[i++] >> 14; c += l + h; } return c; }
function branches(o, c) { var s = o.x; if (c) { o.y = s; } else { s += o.y; } return s + o.x + o.y; }
var buf = new ArrayBuffer(64), fa = new Float64Array(buf), fb = new Float64Array(buf), i8 = new Int8Array(4);
var big = []; for (var j = 0; j < 64; j++) big.push(j * 1000 + 17);
var prox = new Proxy(new P(1, 2), {});
var gp = new P(1, 2), gp2 = gp, gq = new P(3, 4), gs = new S(), gw = {x: 0, y: 0, q: {z: 1}};
var ga = [1, 2, 3], gb = [4, 5, 6], gh = [1, , 3], gl = [];
function freshPair(n) { var a = [0, 0, 0], b = [1, 1, 1], s = 0; for (var i = 0; i < n; i++) { a[i % 3] = i; s += b[0] + a[0]; b[i % 3] = s & 7; } return s + a.length + b.length; }
function poke(p) { p[0] = 9; }
function escCall() { var a = [1, 2, 3]; var x = a[0]; poke(a); return x + a[0]; }
function escClosure() { var a = [1, 2, 3]; var set = function (v) { a[0] = v; }; var x = a[0]; set(7); return x + a[0]; }
var gEsc;
function escGlobal() { var a = [1, 2, 3]; gEsc = a; var b = gEsc; var t = b[1]; var x = a[0]; b[0] = 4; return [x + a[0], t].join(); }
function escVar(i) { var a = [1, 2, 3]; gEsc = a; var b = gEsc; var t = b[1]; var x = b[0]; a[i] = 8; return [x + b[0], t].join(); }
function ident(p) { return p; }
function escReturn() { var a = [1, 2, 3]; var b = ident(a); var x = a[0]; b[0] = 6; return x + a[0]; }
function escField(o) { var a = [1, 2, 3]; o.f = a; var x = a[0]; var b = o.g; b[0] = x + 5; return a[0] + x; }
function constIdx(a, b) { var x = a[0]; b[1] = x + 1; return a[0] + a[1] + x; }
function lenGrow(a, b) { var n = a.length; b[b.length] = 1; return a.length - n; }
function lenFresh(a) { var n = a.length; var f = []; f[0] = n; f[1] = n; return a.length + f.length + n; }
function lenTyped(a, t) { var n = a.length; t[1] = n; return a.length + n; }
var gc1 = [1, 2, 3], gc2 = [4, 5, 6], gg1 = [], gg2 = [], gu8 = new Uint8Array(buf);
function sortBetween(a) { var x = a[0]; a.sort(function (p, q) { return p - q; }); return x * 100 + a[0]; }
function kindArms(a, c) { var s = c ? a[0] : a[1]; return s + a[2] + a.length; }
function kindArmsApart(a, c) { var s = c ? a[0] : a.k; var t = a[1]; return s > 1 ? t : s; }
function kindTypeof(f) { if (typeof f === 'function') return f.k + 1; if (typeof f === 'object' && f !== null) return f.k + 2; return 3; }
function kindNum(a, c) { var s = 0; if (c) { s = a * 2; } else { s = a * 3; } return s + a * 4; }
function kindNumApart(a, c) { var s = 0; if (c) { s = a * 2; } else { s = 1; } return s + a * 4; }
function kindImplied(a) { var s = a[0]; return s + a.k + a.length; }
var ka = [1, 2, 3], kt = new Float64Array([4, 5, 6]); ka.k = 10; kt.k = 20;
function kf() {} kf.k = 30; var ko = {k: 40}, ko2 = {0: 5, 1: 6, k: 7};
function M(v) { this.v = v; }
M.prototype.get = function () { return this.v; };
M.prototype.k = 3;
function N(v) { M.call(this, v); }
N.prototype = Object.create(M.prototype);
N.prototype.constructor = N;
function getTwice(v) { return this.v * 2; }
function getNeg() { return -this.v; }
function which(f) { return f === getTwice ? 1 : f === getNeg ? 2 : 3; }
function viaProto(o) { var f = o.get, g = o.get; return (f === g ? 100 : 0) + o.k + o.k + which(g); }
function protoWrite(o, p, f) { var a = o.get; p.get = f; var b = o.get; return which(a) * 10 + which(b); }
function protoNum(o, p, n) { var s = 0; for (var j = 0; j < 2; j++) { var a = o.k; p.k = n + j; s += a * 10 + o.k; } return s; }
function protoCall(o, g) { var a = o.k, f = o.get; g(); return a * 10 + o.k + which(f) * 100 + which(o.get) * 1000; }
function protoAdd(o, p, i) { var a = o.k; p['x' + i] = i; return a * 10 + o.k; }
function protoShadow(o, f) { var a = o.get; o.get = f; return which(a) * 10 + which(o.get); }
function protoLoop(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.k + which(o.get); return s; }
function protoLoopWrite(o, p, n) { var s = 0; for (var i = 0; i < n; i++) { s += o.k; p.k = i; } return s; }
// Each again for N's objects, whose methods two prototypes answer: a site
// of one shape each.
function viaProtoN(o) { var f = o.get, g = o.get; return (f === g ? 100 : 0) + o.k + o.k + which(g); }
function protoWriteN(o, p, f) { var a = o.get; p.get = f; var b = o.get; return which(a) * 10 + which(b); }
function protoNumN(o, p, n) { var s = 0; for (var j = 0; j < 2; j++) { var a = o.k; p.k = n + j; s += a * 10 + o.k; } return s; }
function protoCallN(o, g) { var a = o.k, f = o.get; g(); return a * 10 + o.k + which(f) * 100 + which(o.get) * 1000; }
function protoAddN(o, p, i) { var a = o.k; p['x' + i] = i; return a * 10 + o.k; }
function protoShadowN(o, f) { var a = o.get; o.get = f; return which(a) * 10 + which(o.get); }
function protoLoopN(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.k + which(o.get); return s; }
function protoLoopWriteN(o, p, n) { var s = 0; for (var i = 0; i < n; i++) { s += o.k; p.k = i; } return s; }
var gm = new M(5), gn = new N(7);
var GD = {F: 1, B: 2}, GN = 5, gg = this;
let GL = 7;
function setGN(v) { GN = v; }
function globRead(n) { var s = 0; for (var i = 0; i < n; i++) s += GD.F * 10 + GD.F + GN + GN + GL + GL; return s; }
function globWrite(n, v) { var s = 0; for (var i = 0; i < n; i++) { s += GN; GN = v + i; s += GN * 3; } return s; }
function globThisWrite(g, n) { var s = 0; for (var i = 0; i < n; i++) { s += GN; g.GN = i; s += GN * 3; } return s; }
function globLexWrite(n) { var s = 0; for (var i = 0; i < n; i++) { s += GL; GL = i; s += GL * 3; } return s; }
function globCall(f, n) { var s = 0; for (var i = 0; i < n; i++) { s += GD.F + GN; f(i); s += (GD.F + GN) * 3; } return s; }
function BC(d) { this.direction = d; this.v1 = 1; this.v2 = 2; }
function E1(d) { BC.call(this, d); this.e = 1; }
function E2(d) { BC.call(this, d); this.f = 2; this.g = 3; }
var PDir = {FORWARD: 1}, ge1 = new E1(1), ge2 = new E2(0);
function pick(o) { var s = 0; for (var i = 0; i < 2; i++) s += (o.direction == PDir.FORWARD ? o.v2 : o.v1) * 10 + (o.direction == PDir.FORWARD ? o.v1 : o.v2); return s; }
function pickWrite(o, p) { var s = 0; for (var i = 0; i < 2; i++) { var a = o.direction; p.direction = a + 1; s += a * 10 + o.direction; } return s; }
function pickCall(o, f) { var s = 0; for (var i = 0; i < 2; i++) { var a = o.direction; f(o); s += a * 10 + o.direction; } return s; }
function callTwice(o, n) { var s = 0; for (var i = 0; i < n; i++) s += o.get() * 10 + o.get(); return s; }
function callAround(o, p, f) { var s = 0; for (var i = 0; i < 2; i++) { s += o.get() * 10; p.get = f; s += o.get(); } return s; }
function globObj(o, n) { var s = 0; for (var i = 0; i < n; i++) { s += GD.F; o.F = i; s += GD.F * 3; } return s; }
function resetProto() { M.prototype.get = function () { return this.v; }; M.prototype.k = 3; }
function gvnArith(a, b, o) { var x = a * b + 1; var y = o.k; if (y > 100) y = 0; var z = b * a + 1; return x + y + z; }
function gvnInts(a, i) { var l = (a[i] & 0x3fff) + (a[i] & 0x3fff); var h = (a[i] >> 14) - (a[i] >> 14); return l * 3 + h + ((a[i] | 0) ^ (a[i] | 0)) + (a[i] >>> 3); }
function gvnEq(a, b) { var s = 0; if (a === b) s += 1; if (a === b) s += 2; if (a == b) s += 4; if (b === a) s += 8; if (a == b) s += 16; return s; }
function gvnLoop(a, b, n, f) { var c = a * b; var s = 0; for (var i = 0; i < n; i++) { s += (a * b) | 0; f(i); } return s + c; }
function gvnArms(a, b, c) { var s; if (c) { s = a - b; } else { s = (a - b) * 2; } return s + (a - b); }
function gvnZero(x, y) { var p = x * y, q = y * x; return [1 / p, 1 / q, x + y === y + x, 1 / Math.min(x, y), 1 / Math.min(y, x), 1 / Math.max(y, x)].join(); }
var gvnPairs = [[1, 1], [gp, gp], [gp, gq], ['ab', 'ab'], [null, undefined], [1, 2], [NaN, NaN], [-0, 0], ['ab', 'a' + String.fromCharCode(98)], [1, '1'], [ko, '[object Object]']];
`

// jitFactsRounds are the rounds each run makes, twice over: the first
// compiles, the rest run the code, what it met widening it. The rounds of
// arrays' elements come before the one that gives Array.prototype an
// element, after which no sort is native.
var jitFactsRounds = []string{
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(freshPair(i), escCall(), escClosure(), escGlobal(), escVar(i % 3), escReturn()); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) { var o = {f: 0, g: [0]}; if (i > 20) o.g = null; r.push(i > 20 ? 0 : escField(o)); var p = {f: 0, g: 0}; p.g = p; } for (var i = 0; i < 10; i++) { var q = {f: 0, g: 0}; Object.defineProperty(q, 'g', {get: function () { return this.f; }}); r.push(escField(q)); } return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(constIdx(gc1, i & 1 ? gc1 : gc2), constIdx(fa, i & 2 ? fa : gu8)); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(lenGrow(gg1, i & 1 ? gg1 : gg2), lenFresh(i & 1 ? gg1 : fa), lenTyped(gc1, i & 1 ? fa : i8), lenTyped(fa, fa)); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(sortBetween([3 + i % 4, 1, 2]), sortBetween(new Float64Array([5, i, 4]))); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(kindArms(ka, i & 1), kindArms(i < 20 ? ka : kt, i & 2)); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(kindArmsApart(ka, i & 1), kindArmsApart(i < 20 ? ka : ko2, 0)); return r.join(); })()`,
	`(function(){ var r = [], v = [kf, ko, null, 's', 5, kf]; for (var i = 0; i < 30; i++) r.push(kindTypeof(v[i % (i < 15 ? 2 : 6)])); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(kindNum(i < 25 ? i : 'x' + i, i & 1)); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(kindNumApart(i < 20 ? i : '3', i & 1), kindNumApart(i < 20 ? i : true, 0)); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(kindImplied(i < 20 ? ka : kt)); return r.join(); })()`,
	`(function(){ var p = gp, q = gq, r = []; for (var i = 0; i < 30; i++) { r.push(twoNames(p, q), twoNames(p, p), twoNames(p, gp2)); } return r.join(); })()`,
	`(function(){ var p = gp, r = []; for (var i = 0; i < 30; i++) r.push(forward(p, i), forward(p, 'a' + i)); return r.join(); })()`,
	`(function(){ var p = gp, r = []; for (var i = 0; i < 30; i++) r.push(viaCall(p, bump), viaCall(gp2, same)); return r.join(); })()`,
	`callBetween(gp)`, `callBetween(gp)`, `callBetween(gp2)`, `callBetween(gp)`, `callBetween(gp)`, `callBetween(gp)`, `callBetween(gp2)`, `callBetween(gp)`,
	`(function(){ var s = gs, r = []; for (var i = 0; i < 30; i++) r.push(viaSetter(s)); return r.join(); })()`,
	`(function(){ var p = gp, r = []; for (var i = 0; i < 30; i++) r.push(viaProxy(i % 5 ? p : prox)); return r.join(); })()`,
	`(function(){ var a = ga, b = gb, r = []; for (var i = 0; i < 30; i++) r.push(elems(a, b, i % 3), elems(a, a, i % 3)); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(elems(fa, fb, i % 8), elems(fa, fa, i % 8)); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(trunc(i8, i % 4, i * 37), trunc(fa, i % 8, i / 3)); return r.join(); })()`,
	`(function(){ var a = gh, r = []; for (var i = 0; i < 30; i++) r.push(holes(a, i % 4), holes(big, i)); return r.join(); })()`,
	`(function(){ Array.prototype[1] = 'proto'; var a = gh, r = []; for (var i = 0; i < 30; i++) r.push(holes(a, i % 3)); delete Array.prototype[1]; return r.join(); })()`,
	`(function(){ var a = gl, r = []; for (var i = 0; i < 30; i++) r.push(lens(a)); return r.join(); })()`,
	`(function(){ var p = gp, w = gw, r = []; for (var i = 0; i < 30; i++) r.push(deoptAfter(i < 20 ? p : w, i)); return r.join(); })()`,
	`(function(){ var p = gp, r = []; for (var i = 0; i < 10; i++) r.push(loopRead(p, 40), loopWrite(new P(i, 2), 40), loopCall(p, 20, bump), loopCall(p, 20, same)); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(am3(big, i % 32, 30)); return r.join(); })()`,
	`(function(){ var p = gp, r = []; for (var i = 0; i < 30; i++) r.push(branches(p, i & 1)); return r.join(); })()`,
	`(function(){ resetProto(); var r = []; for (var i = 0; i < 30; i++) r.push(viaProto(gm), viaProtoN(gn), protoLoop(gm, 20), protoLoopN(gn, 20)); return r.join(); })()`,
	`(function(){ M.prototype.get = getTwice; M.prototype.k = 4; var r = []; for (var i = 0; i < 30; i++) r.push(viaProto(gm), viaProtoN(gn), protoLoop(gm, 20), protoLoopN(gn, 20)); resetProto(); return r.join(); })()`,
	`(function(){ resetProto(); var p = M.prototype, r = []; for (var i = 0; i < 30; i++) r.push(protoWrite(gm, p, i & 1 ? getTwice : getNeg), protoWriteN(gn, p, i & 2 ? getNeg : getTwice), protoNum(gm, p, i), protoNumN(gn, p, i + 1)); resetProto(); return r.join(); })()`,
	`(function(){ resetProto(); var p = M.prototype, r = []; var g = function () { p.get = p.get === getTwice ? getNeg : getTwice; p.k++; }; for (var i = 0; i < 30; i++) r.push(protoCall(gm, i % 3 ? g : function () {}), protoCallN(gn, g)); resetProto(); return r.join(); })()`,
	`(function(){ resetProto(); var r = []; for (var i = 0; i < 30; i++) r.push(protoAdd(gm, M.prototype, i), protoAddN(gn, N.prototype, i)); resetProto(); return r.join(); })()`,
	`(function(){ resetProto(); var r = []; for (var i = 0; i < 30; i++) r.push(protoShadow(new M(i), getTwice), protoShadowN(new N(i), getNeg)); return r.join(); })()`,
	`(function(){ resetProto(); var r = []; for (var i = 0; i < 30; i++) r.push(protoLoopWrite(gm, M.prototype, 10), protoLoopWriteN(gn, M.prototype, i)); resetProto(); return r.join(); })()`,
	`(function(){ resetProto(); var r = []; for (var i = 0; i < 30; i++) { if (i == 15) { M.prototype.get = getNeg; delete M.prototype.k; } r.push(viaProto(gm), protoLoopN(gn, 5)); } resetProto(); return r.join(); })()`,
	`(function(){ resetProto(); var r = []; for (var i = 0; i < 30; i++) { if (i == 15) { Object.setPrototypeOf(gn, {get: getTwice, k: 9}); } r.push(viaProtoN(gn), protoLoopN(gn, 5)); } Object.setPrototypeOf(gn, N.prototype); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(pick(i & 1 ? ge1 : ge2)); ge1.direction = 0; ge2.direction = 1; for (var i = 0; i < 30; i++) r.push(pick(i & 1 ? ge1 : ge2)); ge1.direction = 1; ge2.direction = 0; return r.join(); })()`,
	`(function(){ var r = [], f = function (o) { o.direction = o.direction ? 0 : 1; }; for (var i = 0; i < 30; i++) { var a = new E1(i & 1), b = new E2(i & 2 ? 1 : 0); r.push(pickWrite(i & 1 ? a : b, i & 2 ? a : b), pickWrite(a, a), pickCall(i & 1 ? a : b, i & 4 ? f : function () {})); } return r.join(); })()`,
	`(function(){ resetProto(); var r = []; for (var i = 0; i < 30; i++) r.push(callTwice(gm, 5)); M.prototype.get = getTwice; for (var i = 0; i < 30; i++) r.push(callTwice(gm, 5)); resetProto(); for (var i = 0; i < 30; i++) r.push(callAround(gm, M.prototype, i & 1 ? getNeg : M.prototype.get)); resetProto(); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(globRead(10)); GN = 6; GD = {F: 3, B: 4}; GL = 8; for (var i = 0; i < 30; i++) r.push(globRead(10)); GN = 5; GD = {F: 1, B: 2}; GL = 7; return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) r.push(globWrite(5, i), globThisWrite(gg, 5), globLexWrite(5)); GN = 5; GL = 7; return r.join(); })()`,
	`(function(){ var r = [], f = function (i) { setGN(i); GD.F = i; }, g = function (i) { GD = {F: i, B: 0}; }; for (var i = 0; i < 30; i++) r.push(globCall(i & 1 ? f : g, 5), globObj(i & 2 ? GD : {F: 0}, 4)); GN = 5; GD = {F: 1, B: 2}; return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 30; i++) { if (i == 15) { delete gg.GN; gg.GN = 9; } r.push(globRead(5), globWrite(3, i)); } GN = 5; return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 90; i++) { var odd = i >= 30 && i < 40; r.push(gvnArith(odd ? 'x' + i : i, i + 0.5, i >= 40 && i < 45 ? ko2 : ko), gvnArms(i, i * 2, i & 1), gvnArms(odd ? 'a' + i : i, 3, i & 2)); } return r.join(); })()`,
	`(function(){ var r = [], fl = [1.5, -2.5, 1e10, -1e12, 4294967296.5]; for (var i = 0; i < 90; i++) r.push(gvnInts(big, i % 32), gvnInts(i >= 30 && i < 40 ? fl : big, i % 5), gvnInts(i >= 40 && i < 45 ? gh : fa, i % 3)); return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 90; i++) { var p = gvnPairs[i % (i >= 30 && i < 60 ? gvnPairs.length : 3)]; r.push(gvnEq(p[0], p[1])); } return r.join(); })()`,
	`(function(){ var r = []; for (var i = 0; i < 90; i++) r.push(gvnLoop(i, i >= 40 && i < 50 ? 2.5e9 : 3, 10, i & 1 ? ident : function (j) { if (j == 7) GN = j; })); GN = 5; return r.join(); })()`,
	`(function(){ var r = [], z = [[-0, 0], [0, -0], [NaN, 1], [-0, -0], [3, -4], [Infinity, -0]]; for (var i = 0; i < 90; i++) { var p = z[i % (i >= 20 && i < 60 ? z.length : 2)]; r.push(gvnZero(p[0], p[1])); } return r.join(); })()`,
}

// The values the walk finds again (knownFacts) are those the interpreter
// reads, whatever may write them between, idle and while the collector
// marks, compiled at the first call and under the stress mixes: deopts
// after a forwarded load, budgets of a few calls. A store that skips a
// kill -- of its cell's class, of every element, a call of Go's -- fails
// its round (checked by taking each out). A value numbered (gvn.go) is
// the one before it of the same operation and operands, computed as the
// interpreter computes it: commuted operands, -0 and NaN, an equality
// that exits for its strings or converts, a deopt between the two.
func TestJITFactsAgree(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := append(append([]string(nil), jitFactsRounds...), jitFactsRounds...)
	for _, marking := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "marking"}[marking], func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			var loads, shapes, kinds, holders, globals, cases, numbered int
			jitTestSwitch(t, func(jc *jitTestConfig) {
				jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
					loads += f.FactCounts.Loads
					shapes += f.FactCounts.Shapes
					kinds += f.FactCounts.Kinds
					holders += f.FactCounts.Holders
					globals += f.FactCounts.Globals
					cases += f.FactCounts.Cases
					numbered += f.FactCounts.Numbered
				}
			})
			r := jitAgreesForTest(t, jitFactsSetup, rounds...)
			for _, name := range []string{"callBetween", "am3", "loopRead", "kindArms", "kindImplied", "sortBetween", "freshPair", "escGlobal", "escField", "constIdx", "lenFresh",
				"viaProto", "protoWrite", "protoNum", "protoCall", "protoLoop", "protoLoopWrite",
				"globRead", "globWrite", "globThisWrite", "globLexWrite", "globCall", "globObj", "pick", "pickWrite", "pickCall", "callTwice", "callAround",
				"gvnInts", "gvnEq", "gvnLoop", "gvnArms"} {
				jitNativeForTest(t, r, name)
			}
			if loads == 0 || shapes == 0 || kinds == 0 || holders == 0 || globals == 0 || cases == 0 || numbered == 0 {
				t.Errorf("the walk found %d loads, %d shapes, %d kinds, %d prototypes' reads, %d globals' cells, %d reads of several shapes and %d values numbered known, want some of each",
					loads, shapes, kinds, holders, globals, cases, numbered)
			}
			for _, c := range []jitStressConfig{{threshold: true, budget: 3}, {threshold: true, budget: 3, deopt: 7}, {threshold: true, budget: 1, deopt: 2}} {
				jitAgreesForTestWith(t, c, jitFactsSetup, rounds...)
			}
		})
	}
}
