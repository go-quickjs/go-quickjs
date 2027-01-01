//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

// jitGenLoops are calls of the callback cb by a built-in or by code, a an
// array and ta a typed array of three elements, and jitGenResumes what a
// function the callback calls does to run code that asks (ask).
var (
	jitGenLoops = []struct{ name, call string }{
		{"some", "a.some(cb)"}, {"every", "a.every(cb)"}, {"forEach", "a.forEach(cb)"}, {"map", "a.map(cb).join()"},
		{"filter", "a.filter(cb).join()"}, {"find", "a.find(cb)"}, {"findIndex", "a.findIndex(cb)"}, {"findLast", "a.findLast(cb)"},
		{"reduce", "a.reduce(cb)"}, {"reduceRight", "a.reduceRight(cb, 0)"}, {"flatMap", "a.flatMap(cb).join()"}, {"sort", "a.slice().sort(cb).join()"},
		{"typedForEach", "ta.forEach(cb)"}, {"typedSome", "ta.some(cb)"}, {"typedMap", "ta.map(cb).join()"}, {"typedReduce", "ta.reduce(cb)"}, {"typedFind", "ta.find(cb)"},
		{"call", "cb.call(null, 1, 2)"}, {"apply", "cb.apply(null, [1, 2])"}, {"plain", "cb(1, 2)"},
	}
	jitGenResumes = []struct{ name, src string }{
		{"next", "function mid(k) { return G(k).next().value }"},
		{"nextInCallback", ""},
		{"forOf", "function mid(k) { var t = 0; for (var x of G2(k)) t += x; return t }"},
		{"forOfLeft", "function mid(k) { for (var x of G2(k)) return x }"},
		{"spread", "function mid(k) { return [...G2(k)].length }"},
		{"nested", "function mid(k) { return G3(k).next().value }"},
		{"async", "function mid(k) { S(k); return k }"},
		{"function", "function mid(k) { return ask(k) }"},
	}
	// jitGenAsks are what the code asks of the frames, k its argument, and
	// what is done with the answer.
	jitGenAsks = []struct{ name, src string }{
		{"caller", "function ask(k) { note(String(cb.caller && cb.caller.name) + ' ' + String(D.caller && D.caller.name)); return k }"},
		{"stack", "function ask(k) { note(lines(new Error('x').stack)); return k }"},
		{"capture", "function ask(k) { var o = {}; Error.captureStackTrace(o, ask); note(lines(o.stack)); return k }"},
		{"callSites", `function ask(k) {
			var p = Error.prepareStackTrace; Error.prepareStackTrace = (e, s) => s.map(c => c.getFunctionName() + ':' + c.getTypeName() + ':' + c.isNative() + ':' + c.getLineNumber()).slice(0, 9).join('<')
			var s = new Error('x').stack; Error.prepareStackTrace = p; note(s); return k }`},
		// Thrown out of every frame, or caught in the callback's, and the
		// loop goes on.
		{"thrown", "function ask(k) { if (turn % 7 === 3) throw new Error('t' + k); return k }"},
		{"caught", "function ask(k) { if (turn % 3 === 1) caught = true, U(); return k }"},
		// Code left for a value it had not met, a new object's shape or a
		// string for a number, below the loop, and the frames asked after.
		{"left", "function ask(k) { var o = turn % 64 === 63 ? { q: 1, v: 's' } : { v: k }; var w = o.v + 1; if (turn % 16 === 15 || typeof w === 'string') note(w + lines(new Error('x').stack) + String(cb.caller && cb.caller.name)); return k }"},
	}
)

// TestJITGeneratorUnderLoopFrames holds that the frame of a built-in whose
// loop calls a function natively is there -- to a function's caller, a
// stack trace, a call site, an error thrown through it -- while a generator
// or an async function resumed below the callback calls Go, as it is where
// none is resumed: as the interpreter answers. Array.prototype.some and a
// typed array's reduce meet every question, the other loops one each in
// turn, some besides with a callback too large to inline and with its code
// left often.
func TestJITGeneratorUnderLoopFrames(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var got = {}, turn = 0, caught = false
		function note(s) { got[s] = (got[s] || 0) + 1 }
		function lines(s) { return s.split('\n').slice(1, 9).map(l => l.trim().split(' ')[1]).join('<') }
		function U() { note(lines(new Error('u').stack)); throw 1 }
		function* G(k) { yield ask(k) }
		function* G2(k) { yield ask(k); yield k + 1 }
		function* G3(k) { for (var x of G2(k)) yield x }
		async function S(k) { try { ask(k) } catch (e) { note('S' + lines(e.stack || '')) } }
		var a = [3, 1, 2], ta = new Int32Array([3, 1, 2])
		function times(n) {
			got = {}
			var t = 0
			for (var i = 0; i < n; i++) {
				turn = i
				try { t = t * 31 + String(D()).length | 0 } catch (e) { note('T' + e.message + lines(e.stack || '')) }
			}
			return t + ' ' + Object.keys(got).map(k => k + '=' + got[k]).join(' | ')
		}
		`
	var big strings.Builder
	for range 60 {
		big.WriteString("v = (v * 3 + 7) & 1023; if (v === 2000) v = got[v]; ")
	}
	for li, loop := range jitGenLoops {
		for ri, res := range jitGenResumes {
			t.Run(loop.name+"/"+res.name, func(t *testing.T) {
				t.Parallel()
				for ai, ask := range jitGenAsks {
					if loop.name != "some" && loop.name != "typedReduce" && ai != (li+ri)%len(jitGenAsks) {
						continue
					}
					more := loop.name == "some" && ri < 2
					for _, large := range []bool{false, true} {
						if large && !more {
							continue
						}
						mid, call := res.src, "mid(x)"
						if mid == "" {
							call = "G(x).next().value"
						}
						pad := ""
						if large {
							pad = "var v = 5; " + big.String()
						}
						src := setup + ask.src + "\n" + mid + `
							function cb(x) { ` + pad + `try { ` + call + ` } catch (e) { if (!caught) throw e; caught = false } return x & 1 }
							function D() { return ` + loop.call + ` }`
						jitAgreesForTestIn(t, Config{}, jitStressConfig{threshold: true}, src, "times(150)", "times(150)")
						if more {
							jitAgreesForTestIn(t, Config{}, jitStressConfig{threshold: true, budget: 3, deopt: 7}, src, "times(150)", "times(150)")
						}
					}
				}
			})
		}
	}
}

// TestJITGeneratorUnderLoopDepth recurses through a built-in's loop, its
// callback and a generator to the limit of the calls' depth: the
// RangeError comes at the depth the interpreter's does, the built-in's
// frame counted.
func TestJITGeneratorUnderLoopDepth(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var a = [1], ta = new Int32Array(a), most = 0
		function leaf(k) { most = k > most ? k : most; return Object(k) }
		function times(n, f) { var s = ''; for (var i = 0; i < n; i++) { most = 0; try { f(0) } catch (e) { s += e.name + ' ' + most + ',' } } return s }
		function warm(f, down) { limit = down; for (var i = 0; i < 300; i++) f(0); limit = 1e9 }
		var limit = 1e9
		`
	for _, c := range []struct{ name, src string }{
		{"forEach/generator", "function* G(k) { yield leaf(k), R(k + 1) } function R(k) { if (k < limit) a.forEach(function (x) { G(k).next() }) }"},
		{"map/generator", "function* G(k) { yield leaf(k), R(k + 1) } function R(k) { if (k < limit) a.map(function (x) { return G(k).next().value }) }"},
		{"typed/generator", "function* G(k) { yield leaf(k), R(k + 1) } function R(k) { if (k < limit) ta.some(function (x) { G(k).next(); return false }) }"},
		{"forEach/function", "function G(k) { leaf(k); R(k + 1) } function R(k) { if (k < limit) a.forEach(function (x) { G(k) }) }"},
		{"generator", "function* G(k) { yield leaf(k), R(k + 1) } function R(k) { if (k < limit) G(k).next() }"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			jitAgreesForTestIn(t, Config{}, jitStressConfig{threshold: true}, setup+c.src+"\nwarm(R, 5)", "times(3, R)", "times(3, R)")
		})
	}
}
