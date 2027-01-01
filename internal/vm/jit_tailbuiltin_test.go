//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
)

const tailBuiltinSetup = `"use strict";
var root = Math.sqrt;
function glyph(c) { return String.fromCharCode(c) }
function method(n) { return Math.sqrt(n) }
function plain(n) { return root(n) }
function leaf(n) { return Number.isFinite(n) }
function deep(n, c) { if (n) return deep(n - 1, c); return glyph(c) }
function run(n) {
  var sum = 0;
  for (var i = 0; i < n; i++) sum += glyph(i & 255).charCodeAt(0) + method(i * i) + plain(i * i) + leaf(i);
  return sum;
}`

// Tail calls use the same built-in target feedback as ordinary calls,
// both live and in a background snapshot.
func TestJITTailBuiltinFeedback(t *testing.T) {
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.SetJITWarmUp(65535, 65535)
	if _, err := r.Run(compileForTest(t, tailBuiltinSetup+`run(10)`)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"glyph", "method", "plain", "leaf"} {
		cl := jitGlobalClosureForTest(r, name)
		p, err := jitcompile.LowerRegInline(cl.reg.rc, cl.fn)
		if err != nil {
			t.Fatal(err)
		}
		fb := r.jitRegFeedbackFor(cl, p)
		snap := jitRegSnapshotOf(fb, p)
		found := false
		for pc, in := range p.Code {
			if !in.Tail || !in.Window {
				continue
			}
			found = true
			want := bytecode.RCallMWT
			if name == "plain" {
				want = bytecode.RCallWT
			}
			if op := cl.reg.rc.Code[p.Origin[pc]].Op(); op != want {
				t.Fatalf("%s: got %v, want %v", name, op, want)
			}
			if name == "glyph" {
				x, ok := fb.FromCharCode(pc)
				y, saved := snap.FromCharCode(pc)
				if !ok || !saved || x == 0 || x != y {
					t.Fatalf("%s: missing live or saved character intrinsic", name)
				}
			} else if name == "leaf" {
				x, ok := fb.Leaf(pc)
				y, saved := snap.Leaf(pc)
				if !ok || !saved || x == 0 || x != y {
					t.Fatalf("%s: missing live or saved leaf", name)
				}
			} else {
				x, ok := fb.Intrinsic(pc)
				y, saved := snap.Intrinsic(pc)
				if !ok || !saved || x != y {
					t.Fatalf("%s: missing live or saved math intrinsic", name)
				}
			}
		}
		if !found {
			t.Fatalf("%s: no tail call", name)
		}
	}
}

func TestJITTailBuiltinGuards(t *testing.T) {
	jitMarkingForTest(t)
	jitDifferential(t, tailBuiltinSetup+`
var result = [];
for (var k = 0; k < 4; k++) result.push(run(3000));
result.push(glyph(0x3042), glyph(-1), glyph(65.75));
result.push(glyph({valueOf() { return 66 }}), method({valueOf() { return 81 }}));
result.push(leaf(Infinity), leaf('3'), leaf({valueOf() { return 3 }}));
result.push(deep(10000, 67));
try { glyph(Symbol()) } catch (e) { result.push(e instanceof TypeError) }
String.fromCharCode = function (n) { return '<' + n + '>' };
Math.sqrt = function (n) { return n + 3 };
root = function (n) { return n + 7 };
Number.isFinite = function (n) { return n === 3 };
result.push(glyph(65), method(9), plain(9), leaf(3), run(30));
result.join('|')`)
}

// TestJITDeepTailLeafViaGeneric verifies deep (> tailCallDepth) tail calls to
// non-reentrant built-in leaves/substrings/via-leaves, monomorphic Function.prototype.call
// targets (t.Via), and megamorphic JS targets (genericWindowTailJump) — including
// FrameArgs callees, varying parameter counts, guard misses, and both idle and
// marking collector states.
func TestJITDeepTailLeafViaGeneric(t *testing.T) {
	t.Parallel()
	const src = `"use strict";
const hasOwn = Object.prototype.hasOwnProperty;
const re = /^[a-z]+$/;

function tailTest(s) { return re.test(s); }
function tailCharAt(s, i) { return s.charAt(i); }
function tailHasOwn(o, k) { return hasOwn.call(o, k); }

function viaTarget(a, b) { return this.v + a * 3 + (b === undefined ? 100 : b); }
function tailVia(o, a, b) { return viaTarget.call(o, a, b); }

function viaArgsTarget(a) { return this.v + a + arguments.length * 10 + (arguments[1] || 0); }
function tailViaArgs(o, a, b) { return viaArgsTarget.call(o, a, b); }

class N0 { constructor(v) { this.v = v; } visit() { return this.v; } }
class N1 { constructor(v) { this.v = v; } visit(a) { return this.v + a; } }
class N2 { constructor(v) { this.v = v; } visit(a, b) { return this.v + a + b; } }
class N3 { constructor(v) { this.v = v; } visit(a, b, c) { return this.v + a + b + (c === undefined ? 7 : c); } }
class N4 { constructor(v) { this.v = v; } visit(a, b, c, d) { return this.v + a + b + (c === undefined ? 11 : c) + (d === undefined ? 13 : d); } }
class NArgs { constructor(v) { this.v = v; } visit(a) { return this.v + a + arguments.length * 100 + arguments[1]; } }
class NChain { constructor(v, next) { this.v = v; this.next = next; } visit(a, b) { return this.next.visit(a + this.v, b); } }

function tailGeneric(node, a, b) { return node.visit(a, b); }

function sink(depth, fn, a, b, c) {
	if (depth > 0) return sink(depth - 1, fn, a, b, c) + 0;
	return fn(a, b, c);
}

const obj = { v: 5, a: 1 };
const nodes = [
	new N0(1), new N1(2), new N2(3), new N3(4), new N4(5),
	new NArgs(6), new NChain(7, new N2(8))
];

function warm(reps) {
	let sum = 0;
	for (let i = 0; i < reps; i++) {
		if (sink(40, tailTest, (i & 1) ? "abc" : "123")) sum += 1;
		sum += sink(40, tailCharAt, "abcdef", i % 6).charCodeAt(0);
		if (sink(40, tailHasOwn, obj, (i & 1) ? "a" : "z")) sum += 2;
		sum += sink(40, tailVia, obj, i & 7, (i & 1) ? undefined : 4);
		sum += sink(40, tailViaArgs, obj, i & 7, 9);
		sum += sink(40, tailGeneric, nodes[i % nodes.length], i & 7, 3);
	}
	return sum;
}
`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			jitDeepTailLeafViaGenericRun(t, src)
		})
	}
}

// jitDeepTailLeafViaGenericRun is TestJITDeepTailLeafViaGeneric's run of
// src: its answers against the interpreter's, and no exit once warm.
func jitDeepTailLeafViaGenericRun(t *testing.T, src string) {
	// Differential check including guard misses and throwing coercions.
	jitDifferential(t, src+`
const out = [warm(400), warm(200)];
try { sink(40, tailTest, { toString() { throw new RangeError("badstr"); } }); } catch (e) { out.push(e.name + ":" + e.message); }
try { sink(40, tailHasOwn, null, "a"); } catch (e) { out.push(e.name); }
out.push(sink(40, tailCharAt, "xyz", 99));
out.push(sink(40, tailGeneric, { visit(a, b) { return a * 10 + b; } }, 4, 5));
out.join("|");
`)

	// Verify zero warm host exits on each deep tail-call path (both non-tail sink and tail sink).
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, src+`
function sinkNoTail(depth, fn, a, b, c) {
	if (depth > 0) return sinkNoTail(depth - 1, fn, a, b, c) + 0;
	let r = fn(a, b, c);
	return r;
}
warm(500);
for (let i = 0; i < 500; i++) {
	sinkNoTail(40, tailTest, "abc");
	sinkNoTail(40, tailCharAt, "abcdef", i % 6);
	sinkNoTail(40, tailHasOwn, obj, "a");
	sinkNoTail(40, tailVia, obj, i & 7, 4);
	sinkNoTail(40, tailViaArgs, obj, i & 7, 9);
	sinkNoTail(40, tailGeneric, nodes[i % nodes.length], i & 7, 3);
}
`)); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		code string
	}{
		{"tailTest", `for (let i = 0; i < 200; i++) sinkNoTail(40, tailTest, "abc");`},
		{"tailCharAt", `for (let i = 0; i < 200; i++) sinkNoTail(40, tailCharAt, "abcdef", i % 6);`},
		{"tailHasOwn", `for (let i = 0; i < 200; i++) sinkNoTail(40, tailHasOwn, obj, "a");`},
		{"tailVia", `for (let i = 0; i < 200; i++) sinkNoTail(40, tailVia, obj, i & 7, 4);`},
		{"tailViaArgs", `for (let i = 0; i < 200; i++) sinkNoTail(40, tailViaArgs, obj, i & 7, 9);`},
		{"tailGeneric", `for (let i = 0; i < 200; i++) sinkNoTail(40, tailGeneric, nodes[i % nodes.length], i & 7, 3);`},
		{"sinkGenericTail", `warm(200);`},
	}
	for _, tc := range cases {
		before := r.JITStats()
		if _, err := r.Run(compileForTest(t, tc.code)); err != nil {
			t.Fatal(err)
		}
		after := r.JITStats()
		if dH, dG := after.Hosts-before.Hosts, after.Guards-before.Guards; dH != 0 || dG != 0 {
			t.Errorf("%s: warm deep tail calls made %d host exits and %d guard exits, want 0", tc.name, dH, dG)
		}
	}
}

// TestJITTailAsks: a call in tail position Go made for the stack's depth
// asks for its callee's compile for native callers only while the callee
// has no code and was not refused (jitRegTailAsks); asked from any other
// call of Go, it asks; and the deep calls' answers are the interpreter's.
func TestJITTailAsks(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `"use strict";
function callee(x) { return x + 1 }
function fresh(x) { return x * 2 }
function deep(n, x) { if (n === 0) return callee(x); return deep(n - 1, x) }
function drive(m) { let s = 0; for (let i = 0; i < m; i++) s += deep(100, i); return s }`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			both := jitBothForTest(t, src)
			for range 4 {
				both.agree(t, "drive(300)")
			}
			r := both.jit
			closureOf := func(name string) *closure {
				f, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
				return r.objFn(f.Object()).closure
			}
			fresh := closureOf("fresh")
			if fresh.closureCode.jitReg != nil {
				t.Fatal("fresh, never called, has code")
			}
			r.jit.tailSeen = true
			asks := r.jitRegTailAsks(fresh)
			fresh.closureCode.jitRegRefused = true
			refused := r.jitRegTailAsks(fresh)
			fresh.closureCode.jitRegRefused = false
			r.jit.tailSeen = false
			if !asks || refused {
				t.Errorf("a tail exit's ask of a function with no code %v, of one refused %v; want true, false", asks, refused)
			}
			if !r.jitRegTailAsks(fresh) {
				t.Errorf("an ask from no tail exit refused")
			}
			if c := closureOf("deep"); c.closureCode.jitReg != nil {
				r.jit.tailSeen = true
				asked := r.jitRegTailAsks(c)
				r.jit.tailSeen = false
				if asked {
					t.Errorf("a tail exit asked for deep's compile, which has code")
				}
			}
		})
	}
}
