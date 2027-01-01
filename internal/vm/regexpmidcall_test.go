package vm

import (
	"strings"
	"testing"
)

// regexpMidCallSrc has functions that each call a RegExp's test or exec once,
// which run hook on the way: as the argument is evaluated, once the method has
// been found; as it is made a string, or lastIndex a number, in the method; and
// in a subclass's exec, which test has called. warm calls one until it is on its
// fastest path, and changed has hook change RegExp.prototype, once, and calls it
// three times.
const regexpMidCallSrc = `var log = [], origExec = RegExp.prototype.exec
function myExec(s) { log.push('exec'); return origExec.call(this, s) }
function myTest(s) { log.push('test'); return 'mine' }
class Sub extends RegExp { exec(s) { log.push('sub'); hook(); return super.exec(s) } }
var hook = function () {}, held = /b/, sub = new Sub('b')
var text = { toString() { hook(); return 'ab' } }, zero = { valueOf() { hook(); return 0 } }
function literalArgument() { return /b/.test((hook(), 'ab')) }
function literalExecArgument() { return /b/.exec((hook(), 'ab')) + '' }
function heldArgument() { return held.test((hook(), 'ab')) }
function literalToString() { return /b/.test(text) }
function heldToString() { return held.test(text) }
function execToString() { return /b/.exec(text) + '' }
function lastIndex() { var r = /b/g; r.lastIndex = zero; return r.test('ab') }
function subclass() { return sub.test('ab') }
var changes = {
  exec() { RegExp.prototype.exec = myExec },
  test() { RegExp.prototype.test = myTest },
  getter() {
    Object.defineProperty(RegExp.prototype, 'exec', { get() {
      log.push('get'); RegExp.prototype.test = myTest; return myExec
    } })
  },
  gone() { delete RegExp.prototype.exec },
}
function once(f) { try { return String(f()) } catch (e) { return e.constructor.name } }
function warm(f) { for (var i = 0; i < 300; i++) once(f); return once(f) }
function changed(f, change) {
  log = []
  hook = function () { hook = function () {}; changes[change]() }
  return once(f) + ' ' + once(f) + ' ' + once(f) + ' ' + log.join()
}`

// regexpMidCallCases are changed's answers, by the call and the change, which
// are Node's (v26.12.1).
var regexpMidCallCases = []struct{ call, change, want string }{
	{"literalArgument", "exec", "true true true exec,exec,exec"},
	{"literalArgument", "test", "true mine mine test,test"},
	{"literalArgument", "getter", "true mine mine get,exec,test,test"},
	{"literalArgument", "gone", "true true true "},
	{"literalExecArgument", "exec", "b b b exec,exec"},
	{"literalExecArgument", "test", "b b b "},
	{"literalExecArgument", "getter", "b b b get,exec,get,exec"},
	{"literalExecArgument", "gone", "b TypeError TypeError "},
	{"heldArgument", "exec", "true true true exec,exec,exec"},
	{"heldArgument", "test", "true mine mine test,test"},
	{"heldArgument", "getter", "true mine mine get,exec,test,test"},
	{"heldArgument", "gone", "true true true "},
	{"literalToString", "exec", "true true true exec,exec,exec"},
	{"literalToString", "test", "true mine mine test,test"},
	{"literalToString", "getter", "true mine mine get,exec,test,test"},
	{"literalToString", "gone", "true true true "},
	{"heldToString", "exec", "true true true exec,exec,exec"},
	{"heldToString", "test", "true mine mine test,test"},
	{"heldToString", "getter", "true mine mine get,exec,test,test"},
	{"heldToString", "gone", "true true true "},
	{"execToString", "exec", "b b b exec,exec"},
	{"execToString", "test", "b b b "},
	{"execToString", "getter", "b b b get,exec,get,exec"},
	{"execToString", "gone", "b TypeError TypeError "},
	{"lastIndex", "exec", "true true true exec,exec"},
	{"lastIndex", "test", "true mine mine test,test"},
	{"lastIndex", "getter", "true true mine get,exec,test"},
	{"lastIndex", "gone", "true true true "},
	{"subclass", "exec", "true true true sub,exec,sub,exec,sub,exec"},
	{"subclass", "test", "true mine mine sub,test,test"},
	{"subclass", "getter", "true mine mine sub,get,exec,test,test"},
	{"subclass", "gone", "TypeError TypeError TypeError sub,sub,sub"},
}

// regexpMidCall runs a case in a runtime of its own, whose RegExp.prototype no
// other has changed; warmed looks at it before the change.
func regexpMidCall(t *testing.T, r *Runtime, call, change, want string, warmed func()) {
	t.Helper()
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		return r.strGo(v.String())
	}
	run(regexpMidCallSrc + "\n''")
	before := "true"
	if strings.Contains(call, "xec") {
		before = "b"
	}
	if got := run("warm(" + call + ")"); got != before {
		t.Fatalf("%s: before the change %q, want %q", call, got, before)
	}
	if !r.objShape(r.proto.regexp).pristine {
		t.Errorf("%s: RegExp.prototype is not pristine before the change", call)
	}
	warmed()
	if got := run("changed(" + call + ", '" + change + "')"); got != want {
		t.Errorf("%s, %s changed in it: %q, want %q", call, change, got, want)
	}
}

// TestRegExpChangedInACall: a call of test or exec asks several times whether
// RegExp.prototype is the realm's still. What the script changes of it between
// two of them -- its exec, its test, a getter that changes more, its exec deleted
// -- the next finds, and the calls after do.
func TestRegExpChangedInACall(t *testing.T) {
	t.Parallel()
	for _, c := range regexpMidCallCases {
		regexpMidCall(t, newTestRuntime(t, Config{}), c.call, c.change, c.want, func() {})
	}
}
