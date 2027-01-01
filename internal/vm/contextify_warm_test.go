package vm

import (
	"fmt"
	"strings"
	"testing"
)

// contextifyAfterRunning is Contextify of a realm whose code has run, which
// no public path makes (NewRealm makes a context as it makes the realm, and
// the verifier's build panics at Contextify after code of the realm has
// been prepared to run): for the tests of what code compiled, or sites
// learned, before the context do once it is made. The realm is marked so
// (Realm's warmContext): the check of a fixed global that failed once may
// fail again in it, at the context's scope (jitRegSiteDeopted).
func (r *Runtime) contextifyAfterRunning(re *Realm, sandbox Object) {
	re.warmContext = true
	r.contextify(re, sandbox)
}

// contextifyWarmSrc is global code whose functions run, each often enough
// that its sites and its code know where the realm's globals are, before
// the realm becomes a context.
const contextifyWarmSrc = `
var K = 1, W = 1, D = 1;
globalThis.E = 1;
function g() { return 1 }
function read(n) { var s = 0; for (var i = 0; i < n; i++) s += K; return s }
function write(n) { for (var i = 0; i < n; i++) W = i; return W }
function type(n) { var s = 0; for (var i = 0; i < n; i++) s += typeof K === 'number' ? 1 : 0; return s }
function absent(n) { var s = 0; for (var i = 0; i < n; i++) s += typeof later === 'undefined' ? 1 : 0; return s }
function call(n) { var s = 0; for (var i = 0; i < n; i++) s += g(); return s }
function del() { return delete E }
function show() { return [read(100), write(100), type(100), absent(100), call(100)].join() }
function cold() { return [K, W, typeof K, typeof later, g()].join() }
`

// TestContextifyAfterRunning makes a realm a context after its code has run,
// whose sites had found its globals in the global object: the sandbox's
// names answer from then on -- read, written, asked the type of, deleted and
// called -- in the interpreter's code and in both tiers', as in a function
// that had not run.
func TestContextifyAfterRunning(t *testing.T) {
	t.Parallel()
	for _, m := range []struct {
		name string
		cfg  Config
		tier func(r *Runtime)
	}{
		{"table", Config{}.withNative(false), nil},
		{"native", Config{}.withNative(true), nil},
		{"baseline", Config{JIT: true}.withNative(true), func(r *Runtime) { r.SetJITBaselineFirst(true) }},
		{"optimizing", Config{JIT: true}.withNative(true), nil},
	} {
		for _, warm := range []int{0, 1, 400} {
			t.Run(m.name+"/"+map[int]string{0: "cold", 1: "once", 400: "hot"}[warm], func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, m.cfg)
				defer r.Close()
				if m.tier != nil {
					m.tier(r)
				}
				run := func(code string) string {
					t.Helper()
					v, err := r.Run(compileForTest(t, code))
					if err != nil {
						t.Fatalf("%s: %v", code, err)
					}
					return r.strGo(v.String())
				}
				run(contextifyWarmSrc + "''")
				if warm != 0 {
					if got, want := run(strings.Replace("var j = 0, last; for (; j < N; j++) last = show(); last", "N", map[int]string{1: "1", 400: "400"}[warm], 1)), "100,99,100,100,100"; got != want {
						t.Fatalf("before: %s, want %s", got, want)
					}
				}
				sandbox, err := r.Run(compileForTest(t, "({ K: 2, W: 5, E: 3, later: 1, g: function () { return 7 } })"))
				if err != nil {
					t.Fatal(err)
				}
				box := sandbox.Object()
				global := r.Global()
				// After its code has run, on purpose: what that code's
				// sites and compiled code do once the sandbox answers.
				r.contextifyAfterRunning(r.Realm, box)
				own := func(o Object, name string) string {
					t.Helper()
					i := r.objFindOwn(o, r.Intern(name))
					if i < 0 {
						return "absent"
					}
					return fmt.Sprint(r.objVals(o)[i].Number())
				}
				was := own(global, "W")
				for range 2 {
					if got, want := run("show()"), "200,99,100,0,700"; got != want {
						t.Errorf("%s, want the sandbox's %s", got, want)
					}
					if got, want := run("cold()"), "2,99,number,number,7"; got != want {
						t.Errorf("cold: %s, want the sandbox's %s", got, want)
					}
				}
				if got := own(box, "W"); got != "99" {
					t.Errorf("the sandbox's W is %s, want 99", got)
				}
				if got := own(global, "W"); got != was {
					t.Errorf("the realm's W is %s, want %s as it was", got, was)
				}
				if got := run("'' + del()"); got != "true" || own(box, "E") != "absent" {
					t.Errorf("delete E: %s, the sandbox's E then %s", got, own(box, "E"))
				}
			})
		}
	}
}

// TestContextsCountOnceEach holds that a context made of a new realm, as a
// host makes them, moves the count the sites' globals are held by
// (globalEpoch) once: past jitGlobalEpochs of them the optimizing tier reads
// every global with more checks.
func TestContextsCountOnceEach(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	sandbox, err := r.Run(compileForTest(t, "({})"))
	if err != nil {
		t.Fatal(err)
	}
	was := r.shapes.globalEpoch
	for range 5 {
		r.Contextify(keepRealm(t, r), sandbox.Object())
	}
	if n := r.shapes.globalEpoch - was; n != 5 {
		t.Errorf("5 contexts moved the count by %d, want 5", n)
	}
}

// TestContextifyAfterCodePanics holds the verifier's build to what the JIT's
// fixed globals take of Contextify (ssa's fixedRefails): it makes a context
// of a realm before any code of the realm runs, and panics after.
func TestContextifyAfterCodePanics(t *testing.T) {
	t.Parallel()
	if !verifyShapes {
		t.Skip("a check of the verifier's build (quickjs_verify)")
	}
	r := newTestRuntime(t, Config{})
	defer r.Close()
	box, err := r.Run(compileForTest(t, "({ K: 2 })"))
	if err != nil {
		t.Fatal(err)
	}
	r.Contextify(keepRealm(t, r), box.Object())
	msg := func() (msg string) {
		defer func() { msg = fmt.Sprint(recover()) }()
		r.Contextify(r.Realm, box.Object())
		return ""
	}()
	if !strings.Contains(msg, "after its code has run") {
		t.Errorf("a context made of a realm whose code has run: %q, want the panic", msg)
	}
}
