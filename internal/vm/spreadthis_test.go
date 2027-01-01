package vm

import (
	"fmt"
	"strings"
	"testing"
)

// spreadThisCases are calls whose arguments go in an array, a spread's or more
// than a call's window has room for, and what this is in the function called, as
// Node has it: undefined for a function of no object, where it is strict, and the
// global object where it is not.
var spreadThisCases = []struct{ call, want string }{
	{`strict?.(...three)`, "undefined 3"},
	{`strict?.(1, ...three)`, "undefined 4"},
	{`strict?.(...three, 1)`, "undefined 4"},
	{`strict?.(...new Set(three))`, "undefined 3"},
	{`strict(...three)`, "undefined 3"},
	{`sloppy?.(...three)`, "global 3"},
	{`sloppy(...three)`, "global 3"},
	{`(0, o.strict)?.(...three)`, "undefined 3"},
	{`(0, o.sloppy)?.(...three)`, "global 3"},
	{`(() => strict)()?.(...three)`, "undefined 3"},
	{`none?.(...three)`, "undefined"},
	{`strict?.(MANY)`, "undefined 300"},
	{`sloppy?.(MANY)`, "global 300"},
	{`strict(MANY)`, "undefined 300"},
	{"strict`TAGGED`", "undefined 301"},
	{"sloppy`TAGGED`", "global 301"},
	{"o.strict`TAGGED`", "o 301"},
	{`o?.strict(...three)`, "o 3"},
	{`o.strict?.(...three)`, "o 3"},
	{`o?.strict?.(...three)`, "o 3"},
	{`o?.['strict'](...three)`, "o 3"},
	{`o['strict']?.(...three)`, "o 3"},
	{`(o?.strict)(...three)`, "o 3"},
	{`(o?.strict)?.(...three)`, "o 3"},
	{`(o.strict)?.(...three)`, "o 3"},
	{`o?.strict(MANY)`, "o 300"},
	{`o.strict?.(MANY)`, "o 300"},
	{`o.none?.(...three)`, "undefined"},
	{`none?.strict(...three)`, "undefined"},
	{`p.supers(three)`, "p 3,p 3,p 300"},
	{`p.privates(three)`, "p 3,p 3,p 300"},
}

// TestSpreadCallThis: a call with its arguments in an array hands the function the
// this it has with them apart. An optional call of a function that is no property,
// and a tagged template of 255 substitutions or more, handed it what a call before
// had left in the register: f?.(...args) had another call's argument for this, or an
// array of the engine's own. So the calls run right after others that fill the
// registers.
func TestSpreadCallThis(t *testing.T) {
	t.Parallel()
	many := strings.TrimSuffix(strings.Repeat("1,", 300), ",")
	tagged := strings.Repeat("${1}", 300)
	var b strings.Builder
	b.WriteString(`
		const three = [1, 2, 3];
		function named(self) { return self === undefined ? 'undefined' : self === globalThis ? 'global' : self === o ? 'o' : self === p ? 'p' : typeof self + ' ' + String(self) }
		function strict() { 'use strict'; return named(this) + ' ' + arguments.length }
		function sloppy() { return named(this) + ' ' + arguments.length }
		const o = { strict, sloppy };
		class Base { strict() { return strict.apply(this, arguments) } }
		class P extends Base {
			#strict() { return strict.apply(this, arguments) }
			supers(three) { return [super.strict?.(...three), super.strict(...three), super.strict?.(MANY)].join() }
			privates(three) { return [this.#strict?.(...three), this?.#strict(...three), this.#strict?.(MANY)].join() }
		}
		const p = new P;
		var none;
		function fill(...x) { return x[0] }
		const calls = [`)
	for _, c := range spreadThisCases {
		fmt.Fprintf(&b, "(a, b) => { const x = [a + 1, fill(b, a, 7), {}], y = fill(o, p, x) ; return [x, y, a * b, %s][3] },\n", c.call)
	}
	b.WriteString(`];
		function check(i, want) {
			for (let k = 0; k < 400; k++) {
				const got = String(calls[i](k, k + 1));
				if (got !== want) throw new Error('call ' + k + ': this and the arguments are ' + got + ', want ' + want);
			}
		}`)
	src := strings.NewReplacer("MANY", many, "TAGGED", tagged).Replace(b.String())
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
			for i, c := range spreadThisCases {
				if _, err := r.Run(compileForTest(t, fmt.Sprintf(`check(%d, %q)`, i, c.want))); err != nil {
					t.Errorf("%s: %v", c.call, err)
				}
			}
		})
	}
}
