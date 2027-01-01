//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// frameKindSrc's functions call lv, whose callee reads the stack, and then a
// built-in whose callback reads it: the built-in's frame is at the depth
// lv's was at.
const frameKindSrc = `
function names() { return new Error('s').stack.split('\n').slice(1, 9).map(function (l) { return l.trim().split(' ').slice(1, 3).join(' ') }).join('/') }
function trace(x, y) { return x % y ? 'n' : names() }
function lv(x, y) { var s = ''; for (var i = 0; i < 1; i++) s += trace(x + i, y); return s }
function each(x, y) { var s = lv(x, y), a = [x]; a.forEach(function (e) { s += '|' + trace(e, y) }); return s }
function mapped(x, y) { var s = lv(x, y); return s + [x, 2 * y].map(function (e) { return trace(e, y) }).join('|') }
function sorted(x, y) { var s = lv(x, y); [x, x + y].sort(function (a, b) { s += '|' + trace(a, y); return a - b }); return s }
function replaced(x, y) { var s = lv(x, y); 'abc'.replace(/b/, function (m) { s += '|' + trace(x, y); return m }); return s }
function stepped(x, y) { var s = lv(x, y), g = (function* () { yield trace(x, y) })(); return s + '|' + g.next().value }
function drive(f, n, y) { var g = globalThis[f], all = []; for (var i = 0; i < n; i++) all.push(g(i, y)); return all.join('\x01') }
`

// frameKindRun is what drive answers of f, n calls, each y-th of which reads
// the stack.
func frameKindRun(t *testing.T, r *Runtime, f string, n, y int) []string {
	t.Helper()
	fn, err := r.GetProp(Obj(r.Global()), r.Intern("drive"))
	if err != nil {
		t.Fatal(err)
	}
	v, err := r.Call(fn, Undefined, []Value{Str(r.newString(f)), Float(float64(n)), Float(float64(y))})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(r.StrCopyGo(v.String()), "\x01")
}

// TestJITBuiltinFrameHasNoKind has a stack trace name the receiver of a
// built-in whose frame is at the depth of a native callee's level Go made
// the frame of: the built-in's own, as the interpreter names it. The frame's
// kind had been the level's, and the receiver read of the level's window,
// where another value was.
func TestJITBuiltinFrameHasNoKind(t *testing.T) {
	t.Parallel()
	for _, f := range []string{"each", "mapped", "sorted", "replaced", "stepped"} {
		for _, c := range []struct {
			n, y int
			// handlers keeps names to the native handlers.
			handlers bool
		}{{200, 1, true}, {4000, 97, false}, {8000, 1009, false}} {
			t.Run(fmt.Sprintf("%s/%d,%d", f, c.n, c.y), func(t *testing.T) {
				t.Parallel()
				rts := regNativeRuntimes(t, frameKindSrc)
				if c.handlers {
					rts[0].SetJITWarmUp(1, 1)
					jitClosureOfForTest(t, rts[0], "names").closureCode.jitRegRefused = true
				}
				got, want := frameKindRun(t, rts[0], f, c.n, c.y), frameKindRun(t, rts[1], f, c.n, c.y)
				wrong := 0
				for i := range want {
					if got[i] != want[i] {
						if wrong++; wrong == 1 {
							t.Errorf("call %d: %s, want %s", i, got[i], want[i])
						}
					}
				}
				if wrong != 0 {
					t.Errorf("%d of %d answers wrong", wrong, len(want))
				}
				if c.handlers && rts[0].runNative && rts[0].jit.jitInMadeLevels == 0 {
					t.Error("no frame made of a level whose callee the handlers run")
				}
			})
		}
	}
}

// TestTraceReceiverHasPointer has a stack trace of a frame whose receiver is
// a word tagged an object with no pointer, which no value is, fail in a
// test's runtime.
func TestTraceReceiverHasPointer(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	raw := Obj(0)
	each, err := r.GetProp(Obj(r.proto.array), r.Intern("forEach"))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.nativeFrame(each.Object(), r.objFn(each.Object()), raw, nil, Undefined); err != nil {
		t.Fatal(err)
	}
	defer func() {
		r.frameDepth--
		if e := recover(); e != "vm: a frame's receiver is an object with no pointer" {
			t.Errorf("the trace: %v", e)
		}
	}()
	r.captureTrace(0, false)
}

// TestJITContextFrameKinds reads stacks in the callbacks of built-ins after
// calls of functions with frames of other sizes, in a realm made a context,
// whose traces look at each receiver: the answers are the interpreter's.
func TestJITContextFrameKinds(t *testing.T) {
	t.Parallel()
	for _, live := range []int{7, 10, 13, 16} {
		t.Run(fmt.Sprint(live), func(t *testing.T) {
			t.Parallel()
			prog, drive := compileForTest(t, contextKindSrc(live)), compileForTest(t, "drive()")
			var got [2]string
			for i := range got {
				r := newTestRuntime(t, Config{JIT: i == 0})
				defer r.Close()
				r.contextify(r.Realm, r.newObj(r.proto.object, ClassObject))
				if _, err := r.Run(prog); err != nil {
					t.Fatal(err)
				}
				v, err := r.Run(drive)
				if err != nil {
					t.Fatal(err)
				}
				got[i] = r.StrCopyGo(v.String())
			}
			if got[0] != got[1] {
				t.Errorf("got %.400s, want %.400s", got[0], got[1])
			}
		})
	}
}

// contextKindSrc is a program whose big keeps live values across the calls
// of a built-in, its callers' frames of 24 sizes. Its functions are a
// closure's, not the global object's, whose calls a context's realm leaves
// to Go.
func contextKindSrc(live int) string {
	var b strings.Builder
	b.WriteString(`var drive = (function () {
function names() { return new Error('s').stack }
function trace(x) { return x % 23 ? '' : names() }
function lv(x) { var s = ''; for (var i = 0; i < 1; i++) s += trace(x + i); return s }
function get(o, k) { return o[k] }
var smalls = []
`)
	for m := range 24 {
		b.WriteString("smalls.push(function (x, o) { var a = [x")
		for q := range m * 2 {
			fmt.Fprintf(&b, ", get(o, 'k%d') + x", q)
		}
		b.WriteString("]; return a.length + lv(x) })\n")
	}
	b.WriteString("function big(x, o) {\n")
	for i := range live {
		fmt.Fprintf(&b, "var v%d = get(o, 'k%d')\n", i, i)
	}
	b.WriteString("var s = ''; [x, x].forEach(function (e) { s += trace(e) })\nvar t = lv(x + 1)\nreturn s + t")
	for i := range live {
		fmt.Fprintf(&b, " + v%d.a + (v%d === o)", i, i)
	}
	b.WriteString(`
}
return function () {
	var o = {}, h = 0, last = ''
	for (var i = 0; i < 60; i++) o['k' + i] = i % 3 == 2 ? 'str' + i : {a: i}
	for (var i = 0; i < 9000; i++) {
		var s = smalls[(i / 23 | 0) % 24](i, o) + big(i, o)
		for (var j = 0; j < s.length; j++) h = h * 31 + s.charCodeAt(j) | 0
		if (s.length > last.length) last = s
	}
	return h + ' ' + last
}
})()
`)
	return b.String()
}
