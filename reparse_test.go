package quickjs_test

import (
	"runtime"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// A function first called after the collector has run long enough for its
// AST to be let go of (the compiler's regcomp.AgeASTs) parses its text
// again: it answers as it would have, its text (Function.prototype.toString)
// is the same, and what the first parse rejected stays rejected.
func TestFunctionsCalledAfterTheirASTsAreLetGo(t *testing.T) {
	// Serial: runs the collector, which ages every compile's ASTs.
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval(`"use strict";
		function outer(a, b = a + 1) {
			const K = 3;
			let s = "";
			for (let i = 0; i < a; i++) s = s + i;
			const arrow = (x, {y = x} = {}) => x + y + K;
			function inner() { return typeof this }
			class C { m() { return K } static f = () => 7 }
			try { return [s, b, arrow(1), inner(), new C().m(), C.f()].join() } finally { s = "" }
		}
		var gen = function* (n) { yield n; yield* [n + 1] };
		var text = outer.toString();
	`); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		runtime.GC()
		runtime.Gosched()
	}
	v, err := rt.Eval(`[outer(3), [...gen(1)].join(), outer.toString() === text].join("|")`)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := v.String(), "012,4,5,undefined,3,7|1,2|true"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if _, err := rt.Eval(`function late() { return () => { let x; let x } }`); err == nil {
		t.Error("a redeclaration in a function not called is not a SyntaxError")
	}
}
