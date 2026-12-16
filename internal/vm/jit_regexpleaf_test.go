//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// RegExp.prototype's exec and test, native leaves (regexpleaf.go), are
// leaves' calls of native code (ssa.GoLeaf) where their receiver is no
// literal's: loop's exec of a RegExp it holds, its test of one neither
// global nor sticky and its test of a global one, which writes lastIndex,
// read right after (regexpNativeChecks), and esc's exec, from a native
// callee of escs's loop, are made through the VM's routine for leaves, with
// the collector idle and while it marks, each answer the interpreter's and
// Node's (regexpLeafTestWant). A literal's is a leaf's call too, which
// gives its RegExp back to the literal's pool (jitRegExpLeafGive): loop's
// /ab/.test(w) is its third test, where the stack JIT's had stayed a call
// of Go.
func TestJITRegExpLeaves(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		runtime.GC()
		release := holdCollectorNow(t)
		if marking {
			jitMarkingForTest(t)
		}
		var rounds []string
		for range 6 {
			rounds = append(rounds, "loop(200)", "escs(200)")
		}
		r := jitAgreesForTest(t, regexpLeafTestSrc, rounds...)
		exec, test := uintptr(unsafe.Pointer(r.regexpExecFn)), uintptr(unsafe.Pointer(r.regexpTestFn))
		for _, c := range []struct {
			name        string
			execs, test int
		}{{"loop", 2, 6}, {"esc", 1, 0}} {
			// loop's in its loop and the loop's peeled iteration.
			e := jitNativeCodeForTest(t, r, c.name)
			execs, tests := 0, 0
			for _, st := range e.code.GoCallStates() {
				if ssa.GoOp(st.Op&0xff) != ssa.GoLeaf {
					continue
				}
				switch st.Leaf {
				case exec:
					execs++
				case test:
					tests++
				}
			}
			if execs != c.execs || tests != c.test {
				t.Errorf("marking %v: %s's code has %d leaves' calls of exec and %d of test, want %d and %d", marking, c.name, execs, tests, c.execs, c.test)
			}
		}
		for _, c := range []struct {
			src, want string
			leaves    uint64
		}{{"loop(200)", "70347", 600}, {"escs(200)", "q&#x27;s11", 150}} {
			fast, rx := r.jit.leafFast, r.jit.rxNative
			v, err := r.Run(compileForTest(t, "''+"+c.src))
			if err != nil {
				t.Fatal(err)
			}
			if got := v.String().Go(); got != c.want {
				t.Errorf("marking %v: %s = %s, want Node's %s", marking, c.src, got, c.want)
			}
			if got := (r.jit.leafFast - fast) + (r.jit.rxNative - rx); got < c.leaves {
				t.Errorf("marking %v: %s made %d leaves' calls through the routine, want at least %d", marking, c.src, got, c.leaves)
			}
		}
		release()
	}
}

// A RegExp the matcher matches is a leaf's call of native code too, for a
// string: find's exec of a pattern with groups is made through the VM's
// routine for leaves; and where the match fails, spending the step budget,
// the leaf's call errs with nothing made, the code leaves the call to Go,
// which makes it with a frame and throws the interpreter's SyntaxError.
func TestJITRegExpLeafMatcher(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `var re = /(\w+)@(\w+)\.com/, bad = /(a+)+b/;
function find(n) { var c = 0; for (var i = 0; i < n; i++) { var m = re.exec('mail bob' + (i % 10) + '@example.com now'); c += m[2].length + m.index } return c }
function boom(s) { try { return String(bad.exec(s)) } catch (e) { return e.name + ': ' + e.message } }
function booms(n) { var out = []; for (var i = 0; i < n; i++) out.push(boom(i === n - 1 ? 'a'.repeat(32) + 'cb' : 'aab')); return out[0] + '|' + out[n - 1] + '|' + out.length }`
	var rounds []string
	for range 4 {
		rounds = append(rounds, "find(200)", "booms(100)")
	}
	r := jitAgreesForTest(t, setup, rounds...)
	exec := uintptr(unsafe.Pointer(r.regexpExecFn))
	leaves := 0
	for _, st := range jitNativeCodeForTest(t, r, "find").code.GoCallStates() {
		if ssa.GoOp(st.Op&0xff) == ssa.GoLeaf && st.Leaf == exec {
			leaves++
		}
	}
	// In find's loop, which reads re from a global at every turn, a load,
	// and is not peeled (ssa's decidePeel).
	if leaves != 1 {
		t.Fatalf("find's code has %d leaves' calls of exec, want 1", leaves)
	}
	fast, rx := r.jit.leafFast, r.jit.rxNative
	v, err := r.Run(compileForTest(t, `''+find(200) + ' ' + booms(100)`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := v.String().Go(), "2400 aab,aa|SyntaxError: regular expression is too complex|100"; got != want {
		t.Errorf("= %s, want %s", got, want)
	}
	if got := (r.jit.leafFast - fast) + (r.jit.rxNative - rx); got < 200 {
		t.Errorf("%d leaves' calls through the routine, want at least 200", got)
	}

	// find's exec, of a global's RegExp, is compiled a leaf's call from
	// the first (jitRegFeedback's Leaf), not learned at a call of Go and
	// compiled again for.
	r = jitAgreesForTest(t, setup, "find(200)", "find(200)", "find(200)")
	leaves = 0
	for _, st := range jitNativeCodeForTest(t, r, "find").code.GoCallStates() {
		if ssa.GoOp(st.Op&0xff) == ssa.GoLeaf && st.Leaf == uintptr(unsafe.Pointer(r.regexpExecFn)) {
			leaves++
		}
	}
	if leaves != 1 || r.jit.compiled != 1 {
		t.Errorf("find compiled %d times, its code with %d leaves' calls of exec; want once, with 1", r.jit.compiled, leaves)
	}
}

// A site of exec or test that meets RegExps global, sticky and neither --
// Octane RegExp's Exec, re.lastIndex = 0 and then re.exec(string) for every
// pattern of the suite -- is a leaf's call for all three (regexpNativeChecks)
// rather than refused at each global or sticky one, which left native code
// for Go, the rest of the invocation the interpreter's: 10,000 such calls
// below made 10,000 exits. A frozen RegExp's lastIndex, or one made
// read-only, which the match's write would throw for, and a match spending
// the step budget, are still the call's with a frame, as is their answer.
// Each answer is the interpreter's (and Node's), with the collector idle
// and while it marks.
func TestJITRegExpLeafStateful(t *testing.T) {
	// run(10000), as the interpreter and Node have it.
	const regexpStatefulWant = "74500"
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `var res = [/a(b)/, /a(b)/g, /a(b)/y, /(?:)/g, /x*/y]
function Exec(re, string) { var sum = 0; re.lastIndex = 0; var array = re.exec(string);
  if (array) { for (var i = 0; i < array.length; i++) { var substring = array[i]; if (substring) sum += substring.length; } } return sum + re.lastIndex }
function Test(re, string, li) { re.lastIndex = li; return (re.test(string) ? 1 : 0) + re.lastIndex * 2 }
function run(k) { var s = 0; for (var i = 0; i < k; i++) { var re = res[i % 5]; s += Exec(re, i & 1 ? "xxab" + i : "abq"); s += Test(re, "zab ab", i % 4) } return s }
function frozen() { var f = Object.freeze(/a/g), w = /a/y; Object.defineProperty(w, 'lastIndex', { value: 0, writable: false });
  var out = []; for (var re of [f, w]) { try { out.push(re.exec('aa')) } catch (e) { out.push(e.name) } try { out.push(re.test('ba')) } catch (e) { out.push(e.name) } }
  return out.join() }
function costly() { var g = /(a+)+b/g; try { return Exec(g, 'a'.repeat(30) + 'c') } catch (e) { return e.name + ':' + g.lastIndex } }`
	for _, marking := range []bool{false, true} {
		runtime.GC()
		release := holdCollectorNow(t)
		if marking {
			jitMarkingForTest(t)
		}
		r := jitAgreesForTest(t, setup, "run(500)", "run(500)", "run(2000)", "frozen()", "frozen()", "run(2000)")
		before := r.JITStats()
		fast, rx := r.jit.leafFast, r.jit.rxNative
		v, err := r.Run(compileForTest(t, "''+run(10000)"))
		if err != nil {
			t.Fatal(err)
		}
		after := r.JITStats()
		if got, want := v.String().Go(), regexpStatefulWant; got != want {
			t.Errorf("marking %v: run(10000) = %s, want the interpreter's (and Node's) %s", marking, got, want)
		}
		if exits := after.Hosts - before.Hosts; exits != 0 || after.Interpreted != before.Interpreted {
			t.Errorf("marking %v: %d exits to Go, %d invocations finished in the interpreter; want none", marking, exits, after.Interpreted-before.Interpreted)
		}
		if got := (r.jit.leafFast - fast) + (r.jit.rxNative - rx); got < 20000 {
			t.Errorf("marking %v: %d leaves' calls through the routine, want 20,000", marking, got)
		}
		release()
	}
	if testing.Short() {
		return
	}
	jitAgreesForTest(t, setup, "run(500)", "run(500)", "costly()", "costly()", "run(500)")
}
