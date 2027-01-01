//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// storedPlaces are the places an operation's answer, @, is stored: each a
// function of v that answers what the place holds after --l, which leaves
// native code warm with another kind of v, has run.
var storedPlaces = []struct{ name, src string }{
	{"cell", `let l = v, c = 0; const get = () => c; c = @; --l; return get()`},
	{"twoCells", `let l = v, c = 0, d = 0; const get = () => [c, d]; c = @; d = c; --l; return get()[1]`},
	{"outerCell", `let l = v, c = 0; const get = () => c; (() => { c = @ })(); --l; return get()`},
	{"byValue", `let l = v; const c = @; const get = () => c; --l; return get()`},
	{"parameter", `let l = v; v = @; --l; return v`},
	{"parameterCell", `let l = v; const get = () => v; v = @; --l; return get()`},
	{"argument", `let l = v; v = @; --l; return arguments[0]`},
	{"local", `let l = v, c = 0; c = @; --l; return c`},
	{"loop", `let l = v, c = 0; const get = () => c; for (let i = 0; i < 4; i++) c = @; --l; return get()`},
	{"turnsCells", `let l = v; const g = []; for (let i = 0; i < 3; i++) { let c = 0; g.push(() => c); c = @; --l } return g[1]()`},
	{"generator", `return [...(function* () { let l = v, c = 0; const get = () => c; yield 1; c = @; --l; yield get(); yield c })()][1]`},
	{"generatorLocal", `return [...(function* () { let l = v, c = 0; yield 1; c = @; --l; yield 2; yield c })()][2]`},
	{"object", `let l = v, o = { c: 0 }; o.c = @; --l; return o.c`},
	{"element", `let l = v, o = [0, 1]; o[0] = @; --l; return o[0]`},
	{"private", `return new (class { #c = 0; m() { let l = v; this.#c = @; --l; return this.#c } })().m()`},
	{"inlined", `const g = (v) => { let l = v, c = 0; c = @; --l; return c }; return g(v)`},
	{"inlinedCell", `const g = (v) => { let l = v, c = 0; const get = () => c; c = @; --l; return get() }; return g(v)`},
	{"catchVariable", `let l = v; try { throw 0 } catch (c) { const get = () => c; c = @; --l; return get() }`},
	{"finally", `let l = v, c = 0; const get = () => c; try { c = @; --l } finally { return get() }`},
	{"callback", `return [v, v].map((v) => { let l = v, c = 0; const get = () => c; c = @; --l; return get() })[1]`},
	{"callbackOuter", `let c = 0, l = v; const get = () => c; [v].forEach((v) => { c = @; --l }); return get()`},
	{"pattern", `let l = v, c = 0; const get = () => c; [c] = [@]; --l; return get()`},
}

// storedAnswers are operations and what each answers for storedValues.
var storedAnswers = []struct{ src, want string }{
	{`typeof v`, `number bigint string number object undefined object boolean`},
	{`typeof (0, v)`, `number bigint string number object undefined object boolean`},
	{`'' + v`, `3 7 a 1.5 null undefined 4 true`},
	{`v == 7`, `false true false false false false false false`},
	{`v instanceof Object`, `false false false false false false true false`},
	{`!v`, `false false false false true true false false`},
	{`String(v).charCodeAt(0)`, `51 55 97 49 110 117 91 116`},
}

// storedRun calls each function warm with one kind of value and then with
// every other, at the sites it is warm at, and gives the wrong answers.
const storedRun = `
	const storedValues = [3, 7n, 'a', 1.5, null, undefined, { valueOf() { return 4 } }, true];
	function stored(name, make, want) {
		const wrong = [];
		for (const w of [0, 1, 2]) {
			const f = make();
			const ask = (j) => {
				const x = f(storedValues[j]);
				if (String(x) !== want[j] && wrong.length < 3) wrong.push(name + ' after ' + typeof storedValues[w] + ' of ' + typeof storedValues[j] + ': ' + typeof x + ' ' + String(x) + ', want ' + want[j]);
			};
			for (let i = 0; i < 24; i++) ask(w);
			for (let j = 0; j < want.length; j++) for (let i = 0; i < 6; i++) ask(j);
		}
		return wrong.map(s => s + '\n').join('');
	}
	let out = '';`

// What an operation answers is where the program put it, whichever way it
// is read back: a variable a closure captures is its cell, which the
// closure reads when it is called and Go when it runs the rest of the
// function, not the register alone that the operation gives its answer in.
// typeof's went to the register, and the closure read what the variable had
// held before.
func TestJITStoredAnswers(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, mode := range scopeModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			if mode.set != nil {
				jitTestSwitch(t, mode.set)
			}
			r := newTestRuntime(t, mode.cfg)
			defer r.Close()
			if mode.cfg.JIT {
				r.jitStress = jitStressConfig{}
				r.SetJITWarmUp(8, 8)
				r.SetJITBackground(mode.background)
			}
			var src strings.Builder
			src.WriteString(storedRun)
			for _, p := range storedPlaces {
				for _, a := range storedAnswers {
					fmt.Fprintf(&src, "\nout += stored(%q, () => function (v) { %s }, %q.split(' '));",
						p.name+", "+a.src, strings.ReplaceAll(p.src, "@", "("+a.src+")"), a.want)
				}
			}
			src.WriteString("\nout")
			got, err := r.Run(compileForTest(t, src.String()))
			if err != nil {
				t.Fatal(err)
			}
			if s := r.strGo(got.String()); s != "" {
				t.Errorf("answers that are not the operation's:\n%s", s)
			}
			if mode.cfg.JIT && !r.jitTest.baselineOnly && r.RegNativeStats().Entries == 0 {
				t.Error("no native code ran")
			}
		})
	}
}
