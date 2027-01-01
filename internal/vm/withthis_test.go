package vm

import (
	"fmt"
	"testing"
)

// withThisCases are calls of names in with statements, each group's in the
// statements at says, and what this is in the function called and how many
// arguments it has, as Node has them.
var withThisCases = []struct{ at, calls, want string }{
	{"with (outer)", "m(), m?.(), m?.(1, 2), m?.(...three), m`x`, m`x${1}y`, s(), s?.(), s?.(...three), s`x`, (m)?.()",
		"outer0,outer0,outer2,outer3,outer1,outer2,outer0,outer0,outer3,outer1,outer0"},
	{"with (outer)", "g?.(), g`x`, z?.(), z?.(...three), m?.().length, m?.(1)?.length",
		"outer0,outer1,,,6,6"},
	{"with (outer)", "strict?.(), strict?.(...three), strict`x`, sloppy?.(), sloppy`x`, none?.()",
		"undefined0,undefined3,undefined1,global0,global1,"},
	{"with (outer) with (inner)", "m?.(), k?.(), m`x`, k`x`, t?.(...three), s?.(...three), m(...three), k(...three), strict?.(), sloppy`x`, s?.(1)",
		"outer0,inner0,outer1,inner1,inner3,outer3,outer3,inner3,undefined0,global1,outer1"},
	{"with (outer) with (inner) with ({})", "m?.(), k`x`, t?.(...three), strict`x`",
		"outer0,inner1,inner3,undefined1"},
	{"with (outer) with (hidden)", "m?.(), m`x`, m(), m?.(...three), k?.()",
		"outer0,outer1,outer0,outer3,"},
	{"with (outer)", "(() => m?.())(), (() => m`x`)(), (function () { return s?.(...three) })()",
		"outer0,outer1,outer3"},
	{"with (outer) { let m = strict; return [m?.(), m`x`, m?.(...three), s?.()] } with ({})", "0",
		"undefined0,undefined1,undefined3,outer0"},
}

// TestWithCallThis: a name that a with object has, called in any form a call has,
// is called with that object as this. An optional call and a tagged template were
// made as of a name found nowhere.
func TestWithCallThis(t *testing.T) {
	t.Parallel()
	src := `
		var three = [1, 2, 3], none = null;
		function name(self) { return self === undefined ? 'undefined' : self === globalThis ? 'global' : self === outer ? 'outer' : self === inner ? 'inner' : self === hidden ? 'hidden' : typeof self }
		function strict() { 'use strict'; return name(this) + arguments.length }
		function sloppy() { return name(this) + arguments.length }
		var outer = { m: sloppy, s: strict, get g() { return strict }, z: null }, inner = { k: sloppy, t: strict };
		var hidden = { [Symbol.unscopables]: { m: true }, m: strict, k: null };
		var calls = [];
		function check(i, want) {
			for (let k = 0; k < 300; k++) {
				const got = String(calls[i]());
				if (got !== want) throw new Error('call ' + k + ': ' + got + ', want ' + want);
			}
		}
`
	for _, c := range withThisCases {
		src += fmt.Sprintf("calls.push(function () { %s return [%s] });\n", c.at, c.calls)
	}
	for name, cfg := range map[string]Config{
		"native": Config{}.withNative(true), "table": Config{}.withNative(false), "jit": Config{JIT: true}.withNative(true),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, cfg)
			t.Cleanup(func() { r.Close() })
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			for i, c := range withThisCases {
				if _, err := r.Run(compileForTest(t, fmt.Sprintf(`check(%d, %q)`, i, c.want))); err != nil {
					t.Errorf("%s %s: %v", c.at, c.calls, err)
				}
			}
		})
	}
}
