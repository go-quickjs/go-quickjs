//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// escapeArraysWant is TestJITEscapeArrays's answers, a round of its calls.
const escapeArraysWant = "tupleLit=666400;newArrayFixed=1287200;dynSelect=807600;dynSelect=806839;dynSelect=806848;dynSelectMixed=641200;partialEscape=6017000:true:2:3990:2005;exitMaterialize=sum:6011000;" +
	"exitMaterialize=true:3:true:false:true:1700:1707:true:1700;pushPop=2003000;nestedMerge=4003000;edgeForms=14400;badLengths=1600;"

// TestJITEscapeArrays runs arrays escape analysis takes for candidates, in
// every form it takes: literals ([], [a, b], a shared constant [10, 20],
// strings ["ab", "cd"]), new Array(), new Array(n) up to 16 with its holes,
// and new Array(a, b, ...); reads and writes at constant indexes; reads at
// any index of arrays of one and two elements (past the end too, of mixed
// types); an array made on a rare branch only (partial escape); one made at
// an exit with its holes and the objects it holds; pushed and popped ones,
// which are made; and the forms it does not take or makes -- a length
// written, a store past the end, new Array("3"), lengths that throw a
// RangeError. Every answer pinned, the JIT's the interpreter's, idle and
// marking.
func TestJITEscapeArrays(t *testing.T) {
	// Serial: the write-barrier flag (jitMarkingForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function pairHelper(a, b) {
	return [a + b, a - b];
}
function tupleLit(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p = pairHelper(i, 3);
		var q = [10, 20];
		var r = ["ab", "cd"];
		s += p[0] + p[1] + q[0] + q[1] + p.length + r[0].length;
	}
	return s;
}
function newArrayFixed(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var empty = new Array();
		var fixed = new Array(4);
		fixed[0] = i;
		fixed[2] = i + 5;
		var multi = new Array(i, i + 1, i + 2);
		var hole = fixed[1];
		s += empty.length + fixed[0] + fixed[2] + (hole === undefined ? 1 : 100) + multi[0] + multi[2] + multi.length;
	}
	return s;
}
function dynSelect(n, idx1, idx2) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var one = [i + 10];
		var two = [i, i * 2 + 1];
		var k1 = i === idx1 ? 1 : 0;
		var k2 = i === idx2 ? 2 : (i & 1);
		var v1 = one[k1];
		var v2 = two[k2];
		s += (v1 === undefined ? -1 : v1) + (v2 === undefined ? -2 : v2);
	}
	return s;
}
function dynSelectMixed(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = [i + 0.5, "ok"];
		var b = [{ v: i }, { v: i + 3 }];
		var v = a[0];
		var o = b[i & 1];
		s += v + o.v + (a[i & 1] === "ok" ? 1 : 0);
	}
	return s;
}
var partialBox = { kept: null };
function partialEscape(n) {
	var s = 0, box = partialBox;
	for (var i = 0; i < n; i++) {
		var a = [i, i + 10];
		a[0] = i * 2;
		s += a[0] + a[1];
		if (i === n - 5) box.kept = a;
	}
	var kept = box.kept;
	return s + ":" + Array.isArray(kept) + ":" + kept.length + ":" + kept[0] + ":" + kept[1];
}
function exitMaterialize(n, deoptAt) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = new Array(3);
		a[0] = i;
		a[2] = i + 7;
		var nested = [a, { x: i }];
		if (i === deoptAt) {
			// An exit the array's uses leave by, which makes it.
			return Array.isArray(a) + ":" + a.length + ":" + (0 in a) + ":" + (1 in a) + ":" + (2 in a) + ":" + a[0] + ":" + a[2] + ":" + (nested[0] === a) + ":" + nested[1].x;
		}
		s += nested[0][0] + nested[0][2] + nested[1].x;
	}
	return "sum:" + s;
}
function pushPop(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = [];
		a.push(i);
		a.push(i + 1);
		s += a.pop() + a.length;
	}
	return s;
}
function edgeForms(n) {
	var t = 0;
	for (var i = 0; i < n; i++) {
		var a = [i, i + 1];
		a.length = 0;
		var b = [i, i + 1];
		b[3] = 7;
		var c = new Array("3");
		var d = new Array(2);
		var z = new Array(-0);
		t += a.length + b.length + (b[2] === undefined ? 1 : 0) + (2 in b ? 100 : 0) + c.length + (c[0] === "3" ? 10 : 0) + d.length + z.length;
	}
	return t;
}
function badLengths(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		try { new Array(-1); } catch (e) { s += e instanceof RangeError ? 1 : 100; }
		try { new Array(1.5); } catch (e) { s += e instanceof RangeError ? 1 : 100; }
		try { new Array(NaN); } catch (e) { s += e instanceof RangeError ? 1 : 100; }
		try { new Array(4294967296); } catch (e) { s += e instanceof RangeError ? 1 : 100; }
	}
	return s;
}
function nestedMerge(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p = (i & 1) ? [i, 1] : [1, i];
		s += p[0] * 3 + p[1];
	}
	return s;
}
`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			rts := regNativeRuntimes(t, src)
			rts[0].jitStress = jitStressConfig{}
			calls := []struct {
				name string
				args []Value
			}{
				{"tupleLit", []Value{Float(800)}},
				{"newArrayFixed", []Value{Float(800)}},
				{"dynSelect", []Value{Float(800), Float(-1), Float(-1)}},
				{"dynSelect", []Value{Float(800), Float(750), Float(-1)}},
				{"dynSelect", []Value{Float(800), Float(-1), Float(750)}},
				{"dynSelectMixed", []Value{Float(800)}},
				{"partialEscape", []Value{Float(2000)}},
				{"exitMaterialize", []Value{Float(2000), Float(-1)}},
				{"exitMaterialize", []Value{Float(2000), Float(1700)}},
				{"pushPop", []Value{Float(2000)}},
				{"nestedMerge", []Value{Float(2000)}},
				{"edgeForms", []Value{Float(800)}},
				{"badLengths", []Value{Float(400)}},
			}
			var got [2]string
			for i, r := range rts {
				for range 3 {
					for _, tc := range calls {
						fn, _ := r.GetProp(Obj(r.Global()), r.Intern(tc.name))
						v, err := r.Call(fn, Undefined, tc.args)
						got[i] += tc.name + "=" + regNativeShow(r, v, err) + ";"
					}
				}
			}
			if got[0] != got[1] {
				t.Fatalf("JIT != interp:\nJIT:    %s\ninterp: %s", got[0], got[1])
			}
			if want := strings.Repeat(escapeArraysWant, 3); got[1] != want {
				t.Fatalf("got %s\nwant %s", got[1], want)
			}
			// Verify escape analysis actually eliminated allocations for the
			// non-escaping array functions.
			r := rts[0]
			for _, name := range []string{"tupleLit", "newArrayFixed", "dynSelect", "partialEscape", "nestedMerge"} {
				code, n := regRebuiltVirtualsForTest(t, r, name)
				if !code {
					t.Fatalf("%s: not compiled", name)
				}
				if n == 0 {
					t.Errorf("%s: expected Virtuals > 0, got 0", name)
				}
			}
		})
	}
}

// TestJITEscapeArrayProtectorAndCtor verifies that a virtual array reading or
// writing holes invalidates when Array.prototype gets an indexed property
// (NoElements protector), and that new Array(...) respects Array reassignment.
func TestJITEscapeArrayProtectorAndCtor(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function readHole(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = new Array(3);
		a[0] = i;
		var h = a[1];
		s += a[0] + (h === undefined ? 0 : h);
	}
	return s;
}
function makePair(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = new Array(i, 2);
		s += a[0] + a[1];
	}
	return s;
}
`
	rts := regNativeRuntimes(t, src)
	rts[0].jitStress = jitStressConfig{}
	var got [2]string
	for i, r := range rts {
		rh, _ := r.GetProp(Obj(r.Global()), r.Intern("readHole"))
		mp, _ := r.GetProp(Obj(r.Global()), r.Intern("makePair"))
		for range 3 {
			v, err := r.Call(rh, Undefined, []Value{Float(600)})
			got[i] += regNativeShow(r, v, err) + ";"
			v, err = r.Call(mp, Undefined, []Value{Float(600)})
			got[i] += regNativeShow(r, v, err) + ";"
		}
		// Break NoElements protector by putting an element on Array.prototype[1].
		if _, err := r.Run(compileForTest(t, `Array.prototype[1] = 10;`)); err != nil {
			t.Fatal(err)
		}
		v, err := r.Call(rh, Undefined, []Value{Float(600)})
		got[i] += "afterProto=" + regNativeShow(r, v, err) + ";"
		// Reassign global Array constructor.
		if _, err := r.Run(compileForTest(t, `Array = function(a, b) { return { 0: a * 10, 1: b * 10 }; };`)); err != nil {
			t.Fatal(err)
		}
		v, err = r.Call(mp, Undefined, []Value{Float(600)})
		got[i] += "afterCtor=" + regNativeShow(r, v, err) + ";"
	}
	if got[0] != got[1] {
		t.Fatalf("JIT %q != interp %q", got[0], got[1])
	}
	if want := strings.Repeat("179700;180900;", 3) + "afterProto=185700;afterCtor=1809000;"; got[1] != want {
		t.Fatalf("got %q, want %q", got[1], want)
	}
}
