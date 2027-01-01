//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// arrowPoolSetup's functions make closures that capture none of their
// locals, in code whose captured locals are in its frame (ir.Program's
// Cells false): an arrow reading the this of a method called natively, as
// AWFY Havlak's findSet does; the same function called plainly, sloppy and
// strict, its this the global object and undefined; an arrow capturing
// its maker's own captured binding, called where it is made, which is
// then not made at all.
const arrowPoolSetup = `
	class Node { constructor(v) { this.v = v; this.parent = this } link(p) { this.parent = p } find(list) { list.forEach((x) => x.link(this.parent)); return this.v } }
	function each(a, f) { for (let i = 0; i < a.length; i++) f(a[i]) }
	var nodes = []; for (let i = 0; i < 8; i++) nodes.push(new Node(i))
	function finds(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + nodes[i & 7].find([nodes[(i + 1) & 7]])) | 0; return s }
	function sloppy() { return (() => this === globalThis)() }
	function strict() { 'use strict'; return (() => this === undefined)() }
	function sloppies(n) { let s = 0; for (let i = 0; i < n; i++) s += sloppy() ? 1 : 0; return s }
	function stricts(n) { let s = 0; for (let i = 0; i < n; i++) s += strict() ? 1 : 0; return s }
	function outer(k) { return function inner(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + (() => k * 2)() + i) | 0; return s } }
	var inner = outer(5)
`

// A closure that captures none of its maker's locals is taken from its
// pool natively (mir's closureTake) in code whose captured locals are in
// its frame as well, not only in code with cells of its own; an arrow's
// this is the context's This, which Go's entry writes for such code
// (jitEntry's lexThis). Each answer is the interpreter's, and the pools
// grow, as only native code's taking makes them.
func TestJITPooledArrowsWithoutCells(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	rounds := []string{}
	for range 8 {
		rounds = append(rounds, `finds(200)`, `sloppies(100)`, `stricts(100)`, `inner(100)`)
	}
	r := jitAgreesForTest(t, arrowPoolSetup, rounds...)
	for _, name := range []string{"find", "inner", "sloppy", "strict"} {
		var e *jitEntry
		var prog *ir.Program
		// Its register code's: the program it was compiled from, and
		// the closures' pools, which its state that outlives its
		// compiles holds (jitRegClosureLiteral).
		if re := jitRegEntryNamedForTest(r, name); re != nil {
			e, prog = re.life, re.p
		}
		if e == nil || prog == nil || prog.Cells {
			t.Errorf("%s has no code with its captured locals in its frame: %+v", name, e)
			continue
		}
		if name == "inner" || name == "sloppy" {
			// The arrow it calls where it makes it, which its code inlines
			// and does not make (ssa's called.go) -- sloppy's reading its
			// this, the function's own, the global object (ssa.InlineSite's
			// LexThis).
			if called, _, _, _ := jitCalledForTest(r, name); called == 0 {
				t.Errorf("%s makes the arrow it only calls", name)
			}
			continue
		}
		// A pool grows past its first size only as native code takes
		// from it (jitRefillPool). Under stress a collection takes what no
		// code has taken before the pool ever runs out, and none grows
		// (drainPool).
		pools := 0
		for _, l := range e.literals {
			if r.templateOf(l.tmpl) == nil {
				continue
			}
			pools++
			if l.pool.Size <= abi.PoolSize {
				countErrorf(t, "%s's closures at %d were not taken from their pool: its size is %d", name, l.pc, l.pool.Size)
			}
		}
		if pools == 0 {
			t.Errorf("%s makes no closure from a pool", name)
		}
	}
}

// A closure native code takes from its pool, made unplanned, is planned
// at its first use as a built-in's callback (regCallbackOf): a sort calls
// it kept ready (regCallback), as it calls one the interpreter made.
// Unplanned, the comparator a loop running natively made at each turn and
// gave a BigInt64Array's sort -- Go's sort -- was called through
// callDirect and regEnterW at every comparison, to code judged slow and
// declined there: typed_i64_sort a third slower once its loop ran
// natively.
func TestJITPooledClosuresPlanned(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function sorts(n) {
			var r = new BigInt64Array(16), s = 0n
			for (var i = 0; i < n; i++) {
				for (var k = 0; k < 16; k++) r[k] = BigInt((k * 7) % 16)
				r.sort((a, b) => (a < b ? -1 : a > b ? 1 : 0))
				s += r[0] + r[15]
			}
			return s
		}
	`
	rounds := []string{}
	for range 8 {
		rounds = append(rounds, `sorts(200)`)
	}
	r := jitAgreesForTest(t, setup, rounds...)
	re := jitRegEntryNamedForTest(r, "sorts")
	if re == nil || re.life == nil {
		t.Fatal("sorts has no code")
	}
	pools, checked := 0, 0
	for _, l := range re.life.literals {
		if r.templateOf(l.tmpl) == nil {
			continue
		}
		pools++
		if l.pool.Size <= abi.PoolSize {
			countErrorf(t, "the comparators were not taken from their pool: its size is %d", l.pool.Size)
		}
		for i := range int(l.pool.Count) {
			o := Object(l.pool.Refs[i])
			cb := r.regCallbackOf(Obj(o), Undefined)
			if cb == nil {
				t.Fatalf("pooled comparator %d is not called kept ready: %+v", i, r.objFn(o))
			}
			cb.end()
			if fd := r.objFn(o); !fd.planned || fd.regCall == nil {
				t.Fatalf("pooled comparator %d unplanned after its use: %+v", i, fd)
			}
			checked++
		}
	}
	if pools == 0 {
		t.Errorf("sorts makes no comparator pool")
	} else if checked == 0 {
		countErrorf(t, "sorts makes no comparator from a pool: %d pools, %d comparators in them", pools, checked)
	}
}
