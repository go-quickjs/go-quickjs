//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// slotPlaceSrc's go calls six small functions a level, each inlined in its
// code, and itself.
const slotPlaceSrc = `
function V(x, y) { this.x = x; this.y = y }
V.prototype.add = function (o) { return new V(this.x + o.x, this.y + o.y) }
V.prototype.scale = function (k) { return new V(this.x * k, this.y * k) }
function go(n, p) {
	if (n === 0) return p
	var q = p.add(new V(1, 2)).scale(0.5)
	return go(n - 1, q).add(q).scale(0.5).add(new V(n, 1)).scale(0.25)
}
function warm() { for (var i = 0; i < 3000; i++) go(30, new V(0, 0)) }
function deep(n) { var v = go(n, new V(0, 0)); return v.x + ',' + v.y }
`

// A recursion whose code inlines callees at several calls reaches 3,000
// levels in the VM's default stack, its answer the interpreter's: the
// frame of a level holds what its deepest callees need, not every
// callee's slots, with which it had ended in a RangeError past 1,670.
func TestJITInlinedSiblingsDeep(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rts := regNativeRuntimes(t, slotPlaceSrc)
	regDeepCall(t, rts, "warm")
	for range 3 {
		if got := regDeepCall(t, rts, "deep", Float(3000)); got != "857.178231292517,0.4380952380952381" {
			t.Fatalf("deep(3000) = %s", got)
		}
	}
}

// slotSiblingsSrc's callees hold values of every kind across a call of
// probe, a recursive function no code inlines, which answers, throws, reads
// the stack, runs the code again deeper, or answers a kind the code was not
// compiled for, so that it leaves inside the callee after the call. They are
// called several times by one caller, at several depths, in a loop's
// callback, with an object their caller does not make live, and by a call
// that hands its arguments on; and loops follow them whose own callbacks
// leave, one of them reading its arguments.
const slotSiblingsSrc = `
var depth = 0
function probe(how, k) {
	if (k > 1000) return probe(how, k - 1000)
	if (how === 1 && k % 3 === 0) throw new Error('at ' + k)
	if (how === 2) return new Error('s').stack.split('\n').slice(0, 12).join(';')
	if (how === 3 && depth < 3) { depth++; try { return top(k % 3, k, {p: 'r', o: null}) } finally { depth-- } }
	if (how === 4) return k % 2 ? {toString() { return 'obj' + k }} : k / 4
	if (how === 5) return undefined
	return k
}
function a(how, k, o) { var x = o.p + k, y = [x], z = probe(how, k); return String(x) + y.length + z + y[0] + o.p }
function b(how, k, o) { var y = {q: o.p, r: k}, w = k * 2, z = probe(how, k + 1); return y.q + '|' + w + z + typeof w + (y.r + w) }
function c(how, k, o) { var s = a(how, k, o), t = b(how, k, o), u = a(0, k, o); return s + t + u }
function add(how, k) { var z = probe(how, k); return z + k * 0.5 }
function sum(how, k) { var p = {x: k, y: k + 1}, s = add(how, k) + add(how, k + 1); p.x += k; return s + p.x * p.y + add(how, p.y) }
function top(how, k, o) { var l = {m: k, n: 'n' + k}, s = c(how, k, o); s += b(how, k, o); s += a(how, k, o); s += sum(how, k); return s + l.m + l.n }
function each(how, k, o) {
	var s = a(how, k, o), arr = [1, 2, 3]
	arr.forEach(function (e) { s += b(how, e + k, o) })
	return s + b(how, k, o) + arr.map(function (e) { return e * k + add(0, k) })
}
function kept(how, k, o) { return arguments.length + a(how, k, o) + arguments[1] }
function hands() { return kept.apply(this, arguments) }
function handed(how, k, o) { return hands(how, k, o) + b(how, k, o) + hands(how, k + 1, o) }
function made(how, k, o) { function M(v) { this.v = v; this.z = probe(how, v) } var m = new M(k), n = new M(k + 1); return a(how, k, o) + m.v + m.z + n.v + n.z + b(0, k, o) }
function some(how, k) { return [{v: k}, {v: k + 1}, how === 4 ? {w: 1, v: 'z' + k} : how === 1 ? null : how === 5 ? {v: 0.5} : {v: k + 2}, {v: 7}] }
function loops(how, k, o) {
	var s = a(0, k, o), es = some(how, k)
	var m = es.map(function (e) { 'use strict'; var n = arguments.length, v = e.v; return v * 2 + n + arguments[1] + arguments.length })
	es.forEach(function (e, i) { o.n = e.v + i })
	var f = es.filter(function (e) { 'use strict'; return arguments[0].v > k && arguments[1] < 4 }), r = es.reduce(function (x, e) { return x + e.v }, how)
	return s + m + o.n + f.length + r + b(0, k, o)
}
function drive(f, how, from, n) {
	var h = 0, o = {p: 'p', o: null}, fn = globalThis[f]
	for (var i = from; i < from + n; i++) {
		var s
		try { s = String(fn(i % 5 ? 0 : how, i, o)) } catch (e) { s = 'threw ' + e.message + e.stack }
		for (var j = 0; j < s.length; j++) h = (h * 31 + s.charCodeAt(j)) | 0
	}
	return h + ' ' + s
}
`

// slotSiblingsCheck runs slotSiblingsSrc with the JIT and without it.
func slotSiblingsCheck(t *testing.T) {
	shared := 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.ssaOptimized = func(fn *bytecode.Function, f *ssa.Func) {
			// What the frame keeps for its callees' frames is what the
			// deepest chain of them a call is made from takes.
			want, all := 0, map[int]bool{}
			for _, blk := range f.Blocks {
				for _, v := range blk.Values {
					if v.Op != ssa.OpCall || v.State == nil || v.State.Inline == nil {
						continue
					}
					end, looped := f.Locals+f.StackSize, false
					for in := v.State.Inline; in != nil; in = in.Parent {
						end += in.Locals
						all[in.Base] = true
						looped = looped || f.Loops
					}
					if !looped {
						want = max(want, end)
					}
				}
			}
			if want == 0 || f.Loops {
				return
			}
			if f.InlineCallsEnd > want && fn.Name != "drive" {
				t.Errorf("%s keeps %d slots for its inlined callees' frames, its deepest calls' take %d", fn.Name, f.InlineCallsEnd, want)
			}
			if len(all) > 1 {
				shared++
			}
		}
	})
	rts := regNativeRuntimes(t, slotSiblingsSrc)
	for _, f := range []string{"a", "b", "c", "top", "sum", "each", "handed", "made", "loops"} {
		for how := range 6 {
			for _, at := range [][2]int{{0, 400}, {997, 40}, {0, 100}} {
				var got [2]string
				for i, r := range rts {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern("drive"))
					v, err := r.Call(fn, Undefined, []Value{Str(r.newString(f)), Float(float64(how)), Float(float64(at[0])), Float(float64(at[1]))})
					got[i] = regNativeShow(r, v, err)
				}
				if got[0] != got[1] {
					t.Fatalf("%s, how %d, from %d: with the JIT %.600q, without %.600q", f, how, at[0], got[0], got[1])
				}
			}
		}
	}
	if shared == 0 {
		t.Error("no code calls from two callees inlined in it")
	}
}

// Callees inlined at different calls of one function have one place in its
// frame, where Go makes their frames as an exit leaves inside them, or while
// a call made from them runs: every answer, error and stack trace is the
// interpreter's.
func TestJITInlinedSiblingsShareSlots(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	slotSiblingsCheck(t)
}

// TestJITInlinedSiblingsShareSlots with the collector marking, and
// collecting, all the while.
func TestJITInlinedSiblingsShareSlotsMarking(t *testing.T) {
	// Serial: the collector's marking.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regDeepMarking(t, func(t *testing.T) { slotSiblingsCheck(t) })
}
