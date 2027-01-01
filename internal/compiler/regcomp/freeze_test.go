package regcomp

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// frozenProgramForTest is a program of n functions, each making another, not
// run, as a compile leaves it, and its group.
func frozenProgramForTest(n int) (*bytecode.Function, *ASTGroup) {
	text := strings.Repeat("function outer(a) { return function inner() { return a } }\n", n)
	const line, at = len("function outer(a) { return function inner() { return a } }\n"), len("function outer(a) { return ")
	script := bytecode.NewScript("s.js", text)
	g := &ASTGroup{}
	main := &bytecode.Function{Script: script, TopLevel: true}
	function := func(start, end int, inner *bytecode.Function) *bytecode.Function {
		f := &bytecode.Function{Script: script, Text: text[start:end], Start: int32(start), Name: text[start+9 : start+14], LocalCount: 1,
			Locals: []bytecode.LocalDesc{{Name: text[start+15 : start+16]}}}
		if inner != nil {
			f.Constants = []bytecode.Constant{{Kind: bytecode.ConstFunction, Fn: inner}}
		}
		f.Reg = Later(&ast.FuncLit{Kind: ast.FuncNormal, Start: start, End: end}, f, NewRecord(2), Source{Text: text, Group: g})
		return f
	}
	for i := range n {
		s := i * line
		inner := function(s+at, s+line-3, nil)
		main.Constants = append(main.Constants, bytecode.Constant{Kind: bytecode.ConstFunction, Fn: function(s, s+line-1, inner)})
	}
	return main, g
}

// waitForTest waits for ok.
func waitForTest(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after 20 s: not %s", what)
		}
	}
}

// The queue's one goroutine freezes what is queued, blocks at a time, and
// ends when there is no more; the functions a frozen one makes go with it.
func TestFreezeQueueFreezesAndEnds(t *testing.T) {
	t.Parallel()
	var q freezeQueue
	for range 2 {
		main, g := frozenProgramForTest(3000)
		q.add([]weak.Pointer[ASTGroup]{weak.Make(g)}, 0)
		waitForTest(t, "the queue empty and its goroutine done", q.idle)
		for i, c := range main.Constants {
			if !c.Fn.Frozen() {
				t.Fatalf("function %d is not frozen", i)
			}
		}
		if len(g.fns) != 0 {
			t.Errorf("%d functions left in the group", len(g.fns))
		}
		inner := main.Constants[7].Fn.Pool()[0].Fn
		if inner.Name != "inner" || inner.Text != "function inner() { return a }" || !inner.Frozen() || main.Constants[7].Fn.Frozen() {
			t.Errorf("thawed, function 7 makes %q %q, frozen %v", inner.Name, inner.Text, inner.Frozen())
		}
		runtime.KeepAlive(main)
	}
}

// The queue holds no program: one let go of while it is queued, or half
// frozen, is collected, and the goroutine goes on to the next.
func TestFreezeQueueHoldsNoProgram(t *testing.T) {
	// Serial: runs the collector, and waits for what it frees.
	var q freezeQueue
	// No goroutine yet: what is queued stays so.
	q.running = true
	queued := make([]weak.Pointer[bytecode.Function], 0, 2)
	for half := range 2 {
		main, g := frozenProgramForTest(2000)
		if half == 1 && !g.freeze(freezeBytes) {
			t.Fatal("one block froze the whole program")
		}
		q.add([]weak.Pointer[ASTGroup]{weak.Make(g)}, 0)
		queued = append(queued, weak.Make(main))
	}
	live, g := frozenProgramForTest(10)
	q.add([]weak.Pointer[ASTGroup]{weak.Make(g)}, 0)
	for _, p := range queued {
		waitForTest(t, "collected while it was queued", func() bool { runtime.GC(); return p.Value() == nil })
	}
	q.run()
	if !q.idle() {
		t.Error("the queue is not empty once its goroutine is done")
	}
	if !live.Constants[0].Fn.Frozen() {
		t.Error("the program still held is not frozen")
	}
	runtime.KeepAlive(live)
}

// A function run while its block is written keeps its body, and the functions
// it makes, which it has given out by then, are frozen each for itself.
func TestFreezeLeavesAFunctionRunMeanwhile(t *testing.T) {
	t.Parallel()
	main, g := frozenProgramForTest(1)
	f := main.Constants[0].Fn
	inner := f.Pool()[0].Fn
	x := freezable(f)
	z := newFreezer(f.Script.Text())
	at, ok := z.body(f, x)
	if !ok {
		t.Fatal("f is locked")
	}
	block := z.seal()
	held := make(chan bool)
	release := make(chan bool)
	go f.Reg.Hold(&x.body, func() { held <- true; <-release })
	<-held
	if f.Reg.Freeze(&x.body, block, at) || f.Frozen() {
		t.Error("f was frozen while another goroutine held its lock")
	}
	if _, ok := z.body(f, x); ok {
		t.Error("f was written while another goroutine held its lock")
	}
	release <- true
	if f.Pool()[0].Fn != inner {
		t.Error("f makes another function than the one it gave out")
	}
	runtime.KeepAlive(g)
}

// FreezeNow waits for a function whose lock another goroutine holds, as the
// aging of its compile does for a moment, and leaves a function that is
// frozen already as it is.
func TestFreezeNowWaitsForTheLock(t *testing.T) {
	t.Parallel()
	main, g := frozenProgramForTest(2)
	for _, c := range main.Constants {
		f := c.Fn
		held, release := make(chan bool), make(chan bool)
		go f.Reg.Hold(f.Reg.Body(), func() { held <- true; <-release })
		<-held
		time.AfterFunc(10*time.Millisecond, func() { release <- true })
		FreezeNow(f)
		if !f.Frozen() {
			t.Fatal("f is not frozen, its lock held as FreezeNow was called")
		}
		FreezeNow(f)
		if !f.Frozen() {
			t.Fatal("f, frozen already, was thawed")
		}
	}
	runtime.KeepAlive(g)
}

// A block's allocations do not grow with the functions frozen in it: a
// program of 400 functions, each making another (frozenProgramForTest),
// makes about as many as one of 200, not one or more a function more.
func TestFreezeAllocatesNothingAFunction(t *testing.T) {
	// Serial: counts allocations.
	AwaitFreezing()
	block := func(n int) uint64 {
		least := uint64(1<<64 - 1)
		for range 3 {
			main, g := frozenProgramForTest(n)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			more := g.freeze(1 << 30)
			runtime.ReadMemStats(&after)
			if more || !main.Constants[n-1].Fn.Pool()[0].Fn.Frozen() {
				t.Fatalf("%d functions: not frozen in one block", n)
			}
			least = min(least, after.Mallocs-before.Mallocs)
			runtime.KeepAlive(main)
		}
		return least
	}
	n200, n400 := block(200), block(400)
	t.Logf("a block of 200 functions: %d allocations; of 400: %d", n200, n400)
	if n400 > n200+20 {
		t.Errorf("a block of 400 functions makes %d allocations, of 200 %d", n400, n200)
	}
}
