package quickjs_test

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// TestASTsGoWithTheEnginesCycles has the syntax trees of a large program's
// functions that nothing calls let go of, and collected, while a script runs
// that allocates on the engine heap alone: Go's own cycles, which nothing it
// allocates brings about, are not waited for. The cycle for them is asked for once
// the worker that freezes the functions is done, on a goroutine of its own, and the
// script runs on until they are gone. Another may come before that, which the heap
// asks for: the race detector slows the worker, not the loop, whose code is native.
// And one comes in the end though nobody asks for theirs, some thousands of turns
// later, so that the turns after the worker's end with none under way are counted.
// What is left at the end is a count under
// stress: the engine makes as many major collections there as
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
	text, more := `var kept; for (let i = 0; i < 25000000; i++) kept = {i, next: null}`, `for (let i = 0; i < 1000000; i++) kept = {i, next: null}`
	if os.Getenv("QJS_GC_STRESS") != "" {
		// A collection at each turn or each few goes over the program's functions: as much
		// is allocated in few turns, or it does not end in an hour.
		text, more = `var kept; for (let i = 0; i < 100; i++) kept = new Array(100000).fill(i)`, `for (let i = 0; i < 10; i++) kept = new Array(100000).fill(i)`
	}
	const most = 90 << 20 // without the trees
	counted := os.Getenv("QJS_GC_STRESS") == "" && os.Getenv("QJS_HEAP_POISON") == ""
	begun, start, turns := gopace.Begun(), time.Now(), 0
	for asked := false; !asked || gopace.Collecting() || counted && figure(objects) > most; asked = gopace.Begun() != begun {
		if _, err := rt.Eval(text); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) > time.Minute {
			countErrorf(t, "%d cycles of Go's were asked for in %v of a script that runs on after a large program's load", gopace.Begun()-begun, time.Since(start))
			break
		}
		if regcomp.Frozen() && !gopace.Collecting() {
			turns++
		}
		if counted && turns > 500 {
			t.Errorf("Go's objects take %d MB, the trees were let go of %d turns ago, and no cycle is under way", figure(objects)>>20, turns)
			break
		}
		// In short calls: with one processor the worker goes on between two of them.
		text = more
		runtime.Gosched()
	}
	after := figure(objects)
	t.Logf("Go's objects: %d MB once the program is loaded, %d MB after the loop, %d turns of it with the worker done and no cycle under way", loaded>>20, after>>20, turns)
	regcomp.AwaitFreezing() // a cycle may have come before the worker had let go of all
	runtime.GC()
	settled := figure(objects)
	if settled > most {
		t.Errorf("Go's objects take %d MB after the loop and two collections: the trees are held", settled>>20)
	}
	// Before the loop, by how often Go collects (GOGC), there may be little of
	// them left to go.
	if after > settled+max(16<<20, (loaded-min(loaded, settled))/2) && os.Getenv("QJS_HEAP_POISON") == "" {
		countErrorf(t, "Go's objects take %d MB after a loop that allocates none, %d MB before it and %d once collected", after>>20, loaded>>20, settled>>20)
	}
}
