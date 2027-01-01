package compiler

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// TestLiteralFields: a base class whose instances are given literals alone
// has a constructor that makes them itself and calls nothing; any other
// class's calls the initializer, and a class with no member of an instance's
// neither.
func TestLiteralFields(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		body           string
		derived        bool
		fields, called int
	}{
		{body: ``},
		{body: `static a = 1; static { this.b = 2 } m() {}`},
		{body: `a; b = 1; c = -1; d = "s"; e = null; f = true; #g = 0; "h i" = 1; 3 = 4`, fields: 9},
		{body: `a = []; b = [1, , [2]]; c = {}; d = { x: 1, "y": [2], 3: null }; constructor(x) { this.z = x }`, fields: 4},
		{body: `a = 1; b = f()`, called: 1},
		{body: `a = 1; b = x`, called: 1},
		{body: `a = 1; ["b"] = 2`, called: 1},
		{body: `a = 1; #m() {}`, called: 1},
		{body: `a = [...[]]`, called: 1},
		{body: `a = { get x() { return 1 } }`, called: 1},
		{body: `a = { [1]: 1 }`, called: 1},
		{body: `a = () => 1`, called: 1},
		{body: `a = /x/`, called: 1},
		{body: `a = [1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32]`, called: 1},
		{body: `a = 1`, derived: true, called: 5},
		{body: `a = 1; constructor() { super() }`, derived: true, called: 1},
	} {
		for _, debug := range []bool{false, true} {
			extends := ""
			if c.derived {
				extends = " extends Object"
			}
			src := "function f() {} class C" + extends + " { " + c.body + " }"
			_, main := compileText(t, src, debug)
			fields, called := 0, 0
			for _, w := range findNamed(main, "C").RegCode().Code {
				switch w.Op() {
				case bytecode.RDefineField, bytecode.RDefinePrivate:
					if w.A() == 1 { // this
						fields++
					}
				case bytecode.RCallMW:
					called++
				}
			}
			wantFields, wantCalled := c.fields, c.called
			if debug && wantFields != 0 {
				// A debugger stops at each field, in the initializer.
				wantFields, wantCalled = 0, 1
			}
			if fields != wantFields || called > 0 != (wantCalled > 0) {
				t.Errorf("%s (debugger %v): the constructor makes %d fields and has %d calls, want %d and %d", src, debug, fields, called, wantFields, wantCalled)
			}
		}
	}
}
