package vm

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestGoCodeHoldsWhatItReads runs testdata/held.js's cases with a collection
// at every safepoint, those of the script a built-in calls too, and the dead
// overwritten: a value only Go's memory holds over a call is gone when the
// call returns. So too where no collection reads the goroutine's stack.
func TestGoCodeHoldsWhatItReads(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("testdata/held.js")
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range regexp.MustCompile(`(?m)^C\('([^']*)'`).FindAllSubmatch(src, -1) {
		t.Run(string(m[1]), func(t *testing.T) {
			t.Parallel()
			for _, noScan := range []bool{false, true} {
				for _, native := range []bool{false, true} {
					if native && runtime.GOARCH == "wasm" {
						continue // has none; the cases take minutes there as they are
					}
					r := newTestRuntime(t, Config{test: &testConfig{noStackScan: noScan, heapChecks: &heap.Checks{
						Stress: heap.StressMajor, Poison: true,
					}}}.withNative(native))
					r.SetEvaluator(captureEvaluator)
					if strings.HasPrefix(string(m[1]), "atoms reused") {
						r.atoms.keepDead = false // as of a heap that is not stressed
					}
					if _, err := hostRun(t, r, fmt.Sprintf("const CASE = %d;\n%s", i, src)); err != nil {
						t.Fatal(err)
					}
					got, err := hostRun(t, r, "result")
					if err != nil {
						t.Fatal(err)
					}
					if got != "pass" {
						t.Errorf("stack read %v, native handlers %v: %s", !noScan, native, got)
					}
				}
			}
		})
	}
}

// TestViewsUnderCollection runs testdata/views.js: built-ins that read text
// where it lies (strFlatView), text that a conversion has made and nothing
// holds but the view, with a collection at every safepoint of what a
// conversion or a callback runs meanwhile, and the dead overwritten. That no
// view goes to Go's memory rootcheck holds (TestViewsStayOnTheStack).
func TestViewsUnderCollection(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("testdata/views.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, stress := range []heap.Stress{heap.StressMinor, heap.StressMajor} {
		for _, noScan := range []bool{false, true} {
			for _, c := range []struct {
				name string
				cfg  Config
			}{{"Go", Config{}.withNative(false)}, {"native", Config{}.withNative(true)}, {"JIT", Config{JIT: jitBuilt}.withNative(true)}} {
				t.Run(fmt.Sprintf("stress=%d/noScan=%v/%s", stress, noScan, c.name), func(t *testing.T) {
					t.Parallel()
					cfg := c.cfg
					if cfg.test == nil {
						cfg.test = &testConfig{}
					}
					cfg.test.noStackScan = noScan
					cfg.test.heapChecks = &heap.Checks{Stress: stress, Every: 1, Poison: true}
					r := newTestRuntime(t, cfg)
					if _, err := hostRun(t, r, string(src)); err != nil {
						t.Fatal(err)
					}
					if got, err := hostRun(t, r, "result"); err != nil || got != "pass" {
						t.Errorf("%v, %v", got, err)
					}
				})
			}
		}
	}
}

// TestPromiseConstructorHoldsItsPromise has a collection run in executors
// that take no parameters, and so hold neither the functions they are handed
// nor the promise: the constructor alone does, whether the executor returns
// or throws.
func TestPromiseConstructorHoldsItsPromise(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{
		Stress: heap.StressMajor, Every: 1, Poison: true,
	}}})
	if _, err := r.Run(compileForTest(t, `
		var got = [];
		function churn() { var a; for (var i = 0; i < 5; i++) a = {i}; return a }
		for (let n = 0; n < 5; n++) {
			const p = new Promise(() => { churn() });
			const q = new Promise(() => { churn(); throw 'e' + n });
			churn();
			got.push(p instanceof Promise);
			q.catch(e => got.push(e));
		}`)); err != nil {
		t.Fatal(err)
	}
	if err := r.DrainJobs(); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, "got.join()"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "true,true,true,true,true,e0,e1,e2,e3,e4"; got != want {
		t.Errorf("the promises give %q, want %q", got, want)
	}
}
