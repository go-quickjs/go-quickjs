package quickjs_test

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// TestASTsGoWithTheEnginesCycles has the syntax trees of a large program's
// functions that nothing calls let go of, and collected, while a script runs
// that allocates on the engine heap alone: Go's own cycles, which nothing it
// allocates brings about, are not waited for. What is left at the end is a
// count under stress: the engine makes as many major collections there as
// without it, but whether Go has collected what the last of them let go of
// goes by when its own cycle came, and stress and its checks bring those about
// at other times. So is it with what is dead poisoned: the heap lists its
// objects then, in Go's memory, which the loop was to allocate none of. That the
// trees are gone once Go has collected holds always.
func TestASTsGoWithTheEnginesCycles(t *testing.T) {
	// Serial: measures Go's heap
	figure := func(name string) uint64 {
		s := []metrics.Sample{{Name: name}}
		metrics.Read(s)
		return s[0].Value.Uint64()
	}
	if figure("/gc/gogc:percent") == math.MaxUint64 {
		t.Skip("Go's collector is off")
	}
	var src strings.Builder
	for i := range 40000 {
		fmt.Fprintf(&src, "function f%d(a, b, c) { let x = a + b * c, y = x - a; if (x > y) { x = b + c; y = x * a } return x + y + a + b + c }\n", i)
	}
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval(src.String()); err != nil {
		t.Fatal(err)
	}
	src.Reset()
	const objects = "/memory/classes/heap/objects:bytes" // Go's alone: the trees are
	loaded := figure(objects)
	turns := 25_000_000
	if strings.HasPrefix(os.Getenv("QJS_GC_STRESS"), "major") {
		turns /= 1000 // each some turns marks the program whole: an hour was not enough
	}
	if _, err := rt.Eval(fmt.Sprintf(`var kept; for (let i = 0; i < %d; i++) kept = {i, next: null}`, turns)); err != nil {
		t.Fatal(err)
	}
	after := figure(objects)
	t.Logf("Go's objects: %d MB once the program is loaded, %d MB after the loop", loaded>>20, after>>20)
	runtime.GC()
	runtime.GC()
	settled := figure(objects)
	if settled > 90<<20 {
		t.Errorf("Go's objects take %d MB after the loop and two collections: the trees are held", settled>>20)
	}
	// Before the loop, by how often Go collects (GOGC), there may be little of
	// them left to go.
	if after > settled+max(16<<20, (loaded-min(loaded, settled))/2) && os.Getenv("QJS_HEAP_POISON") == "" {
		countErrorf(t, "Go's objects take %d MB after a loop that allocates none, %d MB before it and %d once collected", after>>20, loaded>>20, settled>>20)
	}
}
