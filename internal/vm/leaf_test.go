package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestNativeLeafChecksExact pins what every native leaf's check promises
// (leafChecks): where it passes, the built-in's own function, called
// without a frame, answers -- it throws nothing, which it would otherwise
// make its error for without a frame, the ordinary call then making it
// again. Each leaf is asked of every receiver and up to two arguments of a
// set of values of every kind -- numbers about every edge and every count's
// bounds, strings of every kind, booleans, undefined, null, a BigInt,
// symbols, objects and a String object, typed arrays, one detached,
// arguments objects, a function and the global object -- with no memory
// meter, as the leaves are called.
//
// Nor does one come to a collection, though each is due at the next poll:
// where a leaf refuses after all, whoever called it has only its own
// variables for the values it calls the built-in again with (callDirect).
func TestNativeLeafChecksExact(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer func() { r.Close(); r.ReleaseClosed() }()
	v, err := r.Run(compileForTest(t, `[0, 1, -1, 2, 3.7, -0, NaN, Infinity, -Infinity, 1e9, 2 ** 31, 0x10FFFF, 0x110000,
		1.9, 36.5, 37, 100.9, 101, -0.5, 1e300, "", "a", "abc", "1", "-2", "1e9", "NFC", "NFKD", "NFX", "  x  ", "\uD83D\uDE00", "\uD800", "xy".repeat(300),
		true, false, undefined, null, 5n, Symbol("s"), Symbol.for("r"), {}, [1], new String("w"), { valueOf() { return 2 } },
		/["'&<>]/, /ab/, /[a-c]/iu, /a+b/, /x/g, /y/y, Object.freeze(/z/), new (class extends RegExp {})("[w]"),
		new Uint8Array(4), (() => { const b = new ArrayBuffer(8), t = new Float64Array(b); b.transfer(); return t })(),
		(function () { return arguments })(1, 2), (function () { 'use strict'; return arguments })(1), function f(a, b) {}, globalThis]`))
	if err != nil {
		t.Fatal(err)
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.heap.PinValue(v.HeapValue())
	vals := r.objElems(v.Object())
	// The second arguments: a position, a length, a filler, of each kind.
	var seconds []Value
	for _, i := range []int{0, 1, 3, 6, 10, 21, 22, 25, 35, 38, 39, 41} {
		seconds = append(seconds, vals[i])
	}
	// Each native leaf's function, as the calls take it (funcData.native).
	fns := map[uint8]NativeFunc{}
	// RegExp's exec and test among them, which are not among the leaves
	// native code's calls of Go are asked to be of (regexpleaf.go).
	for _, o := range append(r.leafFns, r.regexpExecFn, r.regexpTestFn) {
		if fd := r.objFn(o); fd.elemOp >= elemNativeFirst {
			fns[fd.elemOp] = fd.native
		}
	}
	r.heap.SetChecks(heap.Checks{Stress: heap.StressMinor, Every: 1})
	collections := 0
	r.heap.OnBeforeMinor = func() { collections++ }
	if _, err := r.Run(compileForTest(t, `for (let i = 0; i < 10; i++) { [i].map(String) }`)); err != nil || collections == 0 {
		t.Fatalf("%d collections at a script's polls, %v", collections, err)
	}
	checked := 0
	for op := uint8(elemNativeFirst); op < elemLeafEnd; op++ {
		check, fn := leafChecks[op], fns[op]
		if check == nil || fn == nil {
			t.Fatalf("native leaf %d has no check or no function", op)
		}
		// No arguments; one, of each value; two, the second of a few.
		lists := [][]Value{nil}
		for _, a := range vals {
			lists = append(lists, []Value{a})
			for _, b := range seconds {
				lists = append(lists, []Value{a, b})
			}
		}
		for _, this := range vals {
			// What the last one's calls made: with no turn's end to
			// collect at, a megabyte a padding passes what 32 bits
			// address.
			r.heap.CollectMinor()
			for _, args := range lists {
				if !check(r, this, args) {
					continue
				}
				checked++
				collections, r.interruptCounter = 0, 1
				if _, err := fn(r, this, args); err != nil {
					t.Fatalf("native leaf %d passed its check of %v and %v, and threw: %v", op, r.describe(this), args, err)
				}
				if collections != 0 {
					t.Fatalf("native leaf %d of %v and %v made %d collections", op, r.describe(this), args, collections)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no check passed")
	}
}
