//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Where parked code is found invalid as its function is called again, what the
// function had learned is back though the code is not, and the last step of a mark in
// steps hears of it: it names here the code of a generator function that has died.
func TestLearningBackWithoutItsCodeIsTold(t *testing.T) {
	// Serial: holds Go's collector, which would free the function the learning names.
	holdCollector(t)
	jitFlushForTest(t)
	r := jitRuntimeForTest(t, Config{JIT: true, test: &testConfig{
		heapChecks: &heap.Checks{Poison: true}, heapSteps: &heap.StepMode{On: true, Every: 1, Objects: 100000, Hold: 8}}})
	r.SetJITBackground(false)
	r.SetEvaluator(captureEvaluator)
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`function sum(g) { let s = 0; for (const x of g(5)) s += x; return s }
		var gen = new Function("return function* (n) { for (let i = 0; i < n; i++) yield i }")();
		for (let i = 0; i < 5000; i++) sum(gen)`)
	r.jitDrain()
	s := r.jit
	key := r.jitRegKeyOf(jitGlobalClosure(r, "sum"))
	e := s.regCache[key]
	if e == nil || e.life == nil || len(e.life.genSteps) == 0 {
		t.Fatalf("sum has learned no step of a generator: %v", e)
	}
	s.regGoMark = jitRegGoMark{} // as the next code to call Go would leave it
	s.jitRegPark()
	if s.regParked[key] != e {
		t.Fatal("sum's code is not parked")
	}
	run(`gen = null`)
	for range 3 {
		run(`0`)
	}
	past := false
	for was, n := r.heap.Steps().Finished, 0; !past; past = s.look.done == s.majorTraceGen && r.heap.MarkOpen() {
		r.heap.CollectMinor()
		if n++; n == mostCollections || r.heap.Steps().Finished > was+3 {
			t.Fatalf("no look ahead was done in %d minor collections: %+v", n, r.heap.Steps())
		}
	}
	e.invalid = true
	if s.jitRegUnpark(e) {
		t.Fatal("invalid code is back")
	}
	if n := len(s.regLearned[key].genSteps); n == 0 {
		t.Fatal("what sum had learned is not back")
	}
	defer func() {
		if p := recover(); p != nil {
			r.heap.EndCollections()
			t.Error(fmt.Sprint(p))
		}
	}()
	if err := endMark(r); err != nil {
		t.Fatal(err)
	}
}
