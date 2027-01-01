//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A string's replace by a template without a $, both ASCII, is made in one
// pass (regexpreplace.go) for native code's calls of replace too: run,
// compiled, replaces in its loop, with the collector idle and while it
// marks, and each answer is the interpreter's and Node's
// (replaceFlatTestWant).
func TestJITRegExpReplaceFlat(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := replaceFlatTestSrc[:strings.LastIndex(replaceFlatTestSrc, "table() +")]
	want := strings.Fields(replaceFlatTestWant)
	for _, marking := range []bool{false, true} {
		runtime.GC()
		release := holdCollectorNow(t)
		if marking {
			jitMarkingForTest(t)
		}
		r := jitAgreesForTest(t, setup, "run(500)", "others()", "run(2000)", "run(2000)", "table()")
		jitNativeForTest(t, r, "run")
		for _, c := range []struct{ src, want string }{
			{"run(500)", want[len(want)-2]}, {"run(2000)", want[len(want)-1]}, {"table()", want[0] + " " + want[1]},
			{"others()", strings.Join(want[2:len(want)-2], " ")},
		} {
			v, err := r.Run(compileForTest(t, "''+"+c.src))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != c.want {
				t.Errorf("marking %v: %s = %s, want Node's %s", marking, c.src, got, c.want)
			}
		}
		release()
	}
}

// The native routines prepare the subject before matching. A global
// literal can search its bytes without caching a second copy in UTF-16.
func TestJITRegExpWideLiteral(t *testing.T) {
	t.Parallel()
	const src = `
function replace(s, re, n) {
	var sum = 0;
	for (var i = 0; i < n; i++) sum += s.replace(re, "X").length;
	return sum;
}
function match(s, re, n) {
	var sum = 0;
	for (var i = 0; i < n; i++) sum += s.match(re).length;
	return sum;
}`
	regBothMarkingParallel(t, func(t *testing.T) {
		r := regNativeRuntimes(t, src)[0]
		r.SetJITReport(true)
		for _, name := range []string{"match", "replace"} {
			f, err := r.GetProp(Obj(r.Global()), r.Intern(name))
			if err != nil {
				t.Fatal(err)
			}
			for _, lit := range []string{"東京", "ab"} {
				re, err := r.newRegExp(lit, "g")
				if err != nil {
					t.Fatal(err)
				}
				run := func(s String, count, n int) {
					t.Helper()
					want := count * n
					if name == "replace" {
						want *= 3
					}
					v, err := r.Call(f, Undefined, []Value{Str(s), re, Int(n)})
					if err != nil || !v.IsNumber() || v.Number() != float64(want) {
						t.Fatalf("%s /%s/g: got %v, %v, want %d", name, lit, v, err, want)
					}
				}
				run(r.newString("😀"+lit), 1, 2000)
				jitNativeForTest(t, r, name)
				s := r.newString(strings.Repeat("😀"+lit, 10000))
				run(s, 10000, 2)
				if r.heap.CachedUnits16View(heap.Ref(s)) != nil {
					t.Fatalf("%s /%s/g cached the subject's UTF-16 units", name, lit)
				}
			}
		}
	})
}
