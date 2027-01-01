//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITLoopFrameReceiver has a stack trace taken where Go makes the frame
// of a built-in native code makes a loop of, its callback or what it calls
// left: the frame is named for the loop's array, a subclass's by its class,
// as the interpreter names it, whatever the loop's slots hold while the code
// below runs still.
func TestJITLoopFrameReceiver(t *testing.T) {
	t.Parallel()
	const setup = `
var names = {}
function ask(k) {
  if (k % 7) return k
  var at = new Error('x').stack.split('\n').filter(s => /\.(forEach|map|reduce|some|find)\b/.test(s))
  for (var s of at) { var n = s.trim().split(' ')[1]; names[n] = (names[n] || 0) + 1 }
  return k
}
function left(k) { var o = k % 64 == 63 ? {q: 1, v: 's'} : {v: k}; return o.v }
function F(x) { left(x); return ask(x) }
function* G(x) { left(x); yield ask(x) }
function H(x) { try { if (x % 5 == 0) throw x; return F(x) } catch (e) { return ask(x + 1) } }
class Sub extends Array {}
class TSub extends Int32Array {}
var a = [1, 2, 3, 4], ta = new Int32Array(a), n = 0
var m = Sub.from(a), tm = TSub.from(a)
function times(f) { names = {}; for (var i = 0; i < 300; i++) f(i); return Object.keys(names).sort().join() }
function is(got, want) { if (got !== want) throw new Error(got + ', want ' + want); return got }
`
	for _, body := range []string{"F(x)", "H(x)", "G(x).next()"} {
		for _, c := range []struct{ call, want string }{
			{"a.forEach(function (x) { n++; x += i; %s })", "Array.forEach"},
			{"a.map(function (x) { n++; x += i; %s; return x })", "Array.map"},
			{"a.reduce(function (s, x) { n++; x += i; %s; return s + x }, 0)", "Array.reduce"},
			{"a.some(function (x) { n++; x += i; %s; return false })", "Array.some"},
			{"a.find(function (x) { n++; x += i; %s; return false })", "Array.find"},
			{"ta.forEach(function (x) { n++; x += i; %s })", "Int32Array.forEach"},
			{"ta.map(function (x) { n++; x += i; %s; return x })", "Int32Array.map"},
			{"ta.reduce(function (s, x) { n++; x += i; %s; return s + x }, 0)", "Int32Array.reduce"},
			{"(i %% 9 < 5 ? a : m).forEach(function (x) { n++; x += i; %s })", "Array.forEach,Sub.forEach"},
			{"(i %% 9 < 5 ? a : m).reduce(function (s, x) { n++; x += i; %s; return s + x }, 0)", "Array.reduce,Sub.reduce"},
			{"(i %% 9 < 5 ? a : m).some(function (x) { n++; x += i; %s; return false })", "Array.some,Sub.some"},
			{"(i %% 9 < 5 ? ta : tm).forEach(function (x) { n++; x += i; %s })", "Int32Array.forEach,TSub.forEach"},
		} {
			for _, stress := range []string{"threshold", "threshold,deopt=5", "threshold,budget=3,deopt=7"} {
				t.Run(body+"/"+c.want+"/"+stress, func(t *testing.T) {
					t.Parallel()
					src := setup + "function run(i) { " + fmt.Sprintf(c.call, body) + " }"
					round := fmt.Sprintf("is(times(run),'%s')", c.want)
					jitAgreesForTestIn(t, Config{}, parseJITStress(stress), src, round, round, round)
				})
			}
		}
	}
}
