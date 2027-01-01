package vm

import (
	"fmt"
	"strings"
	"testing"
)

// TestCalledCallsGiveTheirWindowsBack: calls of a call's value -- f(1)(2), f`a`(2),
// f(1)[k](2) -- have one window after another in the same registers, and each is made in
// its turn, of what the one before gave, with its own arguments and receiver.
func TestCalledCallsGiveTheirWindowsBack(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	// Each call notes its receiver and its arguments, and gives a function of its own.
	runForTest(t, r, `
		var log, made;
		function make() {
			"use strict";
			const id = made++;
			const f = function (...args) {
				log.push((this === undefined ? "" : this.id + ".") + id + "(" + args.map(a => Array.isArray(a) ? "<" + a.raw.join() + ">" : a) + ")");
				return make();
			};
			f.id = id; f.m = f;
			return f;
		}
		function key(k) { log.push("key"); return k }
		function arg(a) { log.push("arg"); return a }
		function begin() { log = []; made = 0; return make() }`)
	for name, c := range map[string]struct {
		link string // after f, and after itself
		once string // one link's notes, N the function called
	}{
		"call":          {`(1)`, "N(1)"},
		"arguments":     {`(1, arg(2), 3)`, "arg N(1,2,3)"},
		"none":          {`()`, "N()"},
		"template":      {"`a${1}b`", "N(<a,b>,1)"},
		"method tag":    {".m`a`", "N.N(<a>)"},
		"computed":      {`[key("m")](1)`, "key N.N(1)"},
		"computed tag":  {"[key('m')]`a${arg(1)}`", "key arg N.N(<a,>,1)"},
		"spread":        {`(...[1, arg(2)])`, "arg N(1,2)"},
		"more spread":   {`(0, ...[1, 2])`, "N(0,1,2)"},
		"optional call": {`?.(1)`, "N(1)"},
	} {
		regs := 0
		for _, n := range []int{2, 3, 8} {
			fn := compileForTest(t, `"use strict"; var f = begin(); f`+strings.Repeat(c.link, n)+`; log.join(" ")`)
			v, err := r.Run(fn)
			if err != nil {
				t.Fatalf("%s, %d: %v", name, n, err)
			}
			var want []string
			for i := range n {
				want = append(want, strings.ReplaceAll(c.once, "N", fmt.Sprint(i)))
			}
			if got, want := r.strGo(v.String()), strings.Join(want, " "); got != want {
				t.Errorf("%s, %d: %s, want %s", name, n, got, want)
			}
			got := firstReg(fn).rc.NumRegs
			if regs == 0 {
				regs = got
			}
			// A receiver of a computed key's method keeps the register below it.
			if most := regs + n; got > regs && (!strings.Contains(c.link, "m") || got > most) {
				t.Errorf("%s: %d registers for %d, %d for 2", name, got, n, regs)
			}
		}
	}
}
