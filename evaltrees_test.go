package quickjs_test

import (
	"os"
	"os/exec"
	"testing"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// TestEvaluatedTreesAreCounted holds the heap's count of the syntax trees that
// functions of evaluated code keep until their first calls: a function's, with
// those in it, from when it is made; its own functions' once it has run; none
// once a full collection has begun, which lets go of the trees of what has not
// been called (dropEvalTrees), and what is called then answers as it did. A
// program's trees are the host's to keep, and not counted.
func TestEvaluatedTreesAreCounted(t *testing.T) {
	t.Parallel()
	const child = "QUICKJS_TEST_EVALUATED_TREES"
	if os.Getenv(child) == "" {
		// A tree goes two of the process's cycles after its compile
		// (regcomp.AgeASTs), which the tests beside this one bring on, or
		// Go's pace: in a process of its own, whose collector does not run.
		cmd := exec.Command(os.Args[0], "-test.run=^TestEvaluatedTreesAreCounted$", "-test.count=1")
		// Nor are there collections but its own, whatever the lane.
		cmd.Env = append(os.Environ(), child+"=1", "GOGC=off", "GOMEMLIMIT=off", "QJS_GC_STRESS=", "QJS_GC_STEPS=", "QJS_GC_IDLE=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%v\n%s", err, out)
		}
		return
	}
	rt := quickjs.New()
	defer rt.Close()
	vm := hostaccess.VM(rt)
	eval := func(src string) quickjs.Value {
		t.Helper()
		v, err := rt.Eval(src)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	counted := func() int64 { return int64(vm.HeapStats().RecordSideBytes) }
	kept := func(src string) int64 {
		t.Helper()
		majors := vm.HeapStats().MajorGCs
		eval(src)
		if n := vm.HeapStats().MajorGCs; n != majors {
			t.Fatalf("a full collection ran beside %.40q", src)
		}
		return counted()
	}
	eval("0")
	rt.GC()
	start := kept(`
		var body = "";
		for (var i = 0; i < 400; i++) body += "function f" + i + "(a, b) { var c = a + b, d = c * a; return g" + i + "(c, d, a, b) + d + c; function g" + i + "(x, y, z, w) { return x + y + z + w + c + d; } }\n";
		body += "return f7;";
		function never(a) { return function (b) { return a + b + a + b + a + b; }; }
		var f, g`)
	if n := kept(`function never2(a) { return function (b) { return a + b; }; }`); n != start {
		t.Errorf("a program's functions count %d bytes", n-start)
	}
	// Some 28 identifiers in each of 400, of 112 bytes.
	const least = 400 * 20 * 112
	whole := kept(`f = new Function("n", body); 0`)
	if whole-start < least {
		t.Errorf("a function that keeps its tree counts %d bytes, want %d at least", whole-start, least)
	}
	// Run, it has functions of its own, which f7's scope keeps, all of them:
	// their trees are the most of its.
	inner := kept(`g = f(1); 0`)
	if inner-start < least/2 || inner-start > (whole-start)*5/4 {
		t.Errorf("its functions count %d bytes, it counted %d", inner-start, whole-start)
	}
	rt.GC()
	if n := counted(); n-start > least/20 {
		t.Errorf("%d bytes are counted once a full collection has run, %d before", n, start)
	}
	// f7 and its g7, and f2 for the first time, are parsed again.
	if got := eval("[g(3, 4), new Function('n', body.replace('return f7;', 'return f2;'))()(3, 4)] + ''").String(); got != "91,91" {
		t.Errorf("what is called after it gives %s", got)
	}
}
