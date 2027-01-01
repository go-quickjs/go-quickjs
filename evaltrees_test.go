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
// once they are dead. A program's trees are the host's to keep, and not counted.
func TestEvaluatedTreesAreCounted(t *testing.T) {
	t.Parallel()
	const child = "QUICKJS_TEST_EVALUATED_TREES"
	if os.Getenv(child) == "" {
		// A tree goes two of the process's cycles after its compile
		// (regcomp.AgeASTs), which the tests beside this one bring on, or
		// Go's pace: in a process of its own, whose collector does not run.
		cmd := exec.Command(os.Args[0], "-test.run=^TestEvaluatedTreesAreCounted$", "-test.count=1")
		cmd.Env = append(os.Environ(), child+"=1", "GOGC=off", "GOMEMLIMIT=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%v\n%s", err, out)
		}
		return
	}
	rt := quickjs.New()
	defer rt.Close()
	vm := hostaccess.VM(rt)
	kept := func(src string) int64 {
		t.Helper()
		if _, err := rt.Eval(src); err != nil {
			t.Fatal(err)
		}
		rt.GC()
		return int64(vm.HeapStats().RecordSideBytes)
	}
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
	if n := kept(`f = g = undefined; 0`); n-start > least/20 {
		t.Errorf("%d bytes are counted once all is dead, %d before", n, start)
	}
}
