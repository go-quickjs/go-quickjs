//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestJITInAsksForCaller asks functions, with in and with hasOwnProperty,
// for each key a function answers before its table has it, between a read of
// values of that table and their use: the asking moves none of them.
// caller, put in the table when it was asked about, ahead of what a script
// had added, moved them all in place, and native code read each from the
// cell of the one before it.
func TestJITInAsksForCaller(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		function holder(i) { const h = function (a, b) {}; h.first = { v: 'one' + i }; h.second = { v: 'two' + i }; h.third = { v: 'three' + i }; return h }
		function inside(o, k) { return k in o }
		function owns(o, k) { return Object.prototype.hasOwnProperty.call(o, k) }
		for (let j = 0; j < 60; j++) { const o = { ['q' + j % 7]: j }; inside(o, ['q1', 'caller', j % 5][j % 3]); owns(o, ['q1', 'caller', j % 5][j % 3]) }
		function asked(h, k) { const t = h.first, u = h.second; const s = inside(h, k); return t.v + u.v + s }
		function askedOwn(h, k) { const t = h.first, u = h.second; const s = owns(h, k); return t.v + u.v + s }
		function askedMethod(h, k) { const t = h.first, u = h.second; const s = h.hasOwnProperty(k); return t.v + u.v + s }
		function each(f, k) { let s = ''; for (let i = 0; i < 24; i++) { const h = holder(i); s += f(h, k) + Object.keys(h) + ','; } return s }
	`
	for _, call := range []string{`asked, 'caller'`, `askedOwn, 'caller'`, `askedMethod, 'caller'`, `asked, 'prototype'`, `asked, 'name'`, `askedOwn, 'length'`} {
		t.Run(call, func(t *testing.T) {
			t.Parallel()
			jitTestSwitch(t, func(jc *jitTestConfig) { jc.noBaseline = true })
			_, run := jitTierRuntimeForTest(t, jitInvocationsForFeedback, setup)
			for range 8 {
				run("each(" + call + ")")
			}
		})
	}
}
