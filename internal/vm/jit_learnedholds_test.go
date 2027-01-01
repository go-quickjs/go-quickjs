//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"testing"
)

// TestJITSharedLiteralKeepsNoClosure: a pool of a literal of constants,
// whose arrays share them (jitRegSharedLiteral), kept by its function's
// learned state, reads its site's cache through the template's shared
// state, not through the closure the code was compiled with: once the
// program lets go of that closure, what it captured is collected while the
// function's learned state, and the pool in it, stays.
func TestJITSharedLiteralKeepsNoClosure(t *testing.T) {
	// Serial: forces collections (collect).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = jitStressConfig{threshold: true}
	callReleaseHooks(r)
	if _, err := r.Run(compileForTest(t, `
		function maker(big) { return function f(i) { var a = [1, 2, 3]; return a[i % 3] + big.n } }
		var held = { n: 1 }; track(held);
		var g = maker(held); held = undefined`)); err != nil {
		t.Fatal(err)
	}
	gv, err := r.GetProp(Obj(r.Global()), r.Intern("g"))
	if err != nil {
		t.Fatal(err)
	}
	cl := r.objFn(gv.Object()).closure
	for i := range 40 {
		if res := r.RegNativeCall(gv, []Value{Float(float64(i))}, false); res.Err != nil {
			t.Fatal(res.Err)
		}
	}
	life := r.jit.regLearned[r.jitRegKeyOf(cl)]
	if life == nil {
		t.Fatal("f has no learned state")
	}
	pools := 0
	for i := range life.literals {
		if l := &life.literals[i]; l.shared && l.pool != nil && l.pool.Source != nil && (*jitPoolSource)(l.pool.Source).sharedOf != nil {
			pools++
		}
	}
	if pools == 0 {
		t.Fatal("f's literal of constants has no shared pool in its learned state")
	}
	key := r.jitRegKeyOf(cl)
	cl, gv = nil, Undefined
	if _, err := r.Run(compileForTest(t, `g = undefined`)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, `collect(); alive()`))
	if err != nil {
		t.Fatal(err)
	}
	if v.BoolValue() {
		t.Error("what f's closure captured survived two collections: the learned state's shared-literal pool held the closure")
	}
	if r.jit.regLearned[key] == nil {
		t.Error("f's learned state went with its closure")
	}
}

// TestJITTwinLearningKeepsNoHeap: what a typed function's twin learned of
// the module's functions it calls (asmTwin, jitLearn) holds no template of
// them: a template of a twin is a copy of its function whose code is the
// module's typed code, which holds the module's heap. With the module's
// code let go of by the cache and its learned state kept, the heap is
// collected once the program lets go of the module.
func TestJITTwinLearningKeepsNoHeap(t *testing.T) {
	// Serial: forces collections (collect).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	callReleaseHooks(r)
	if _, err := r.Run(compileForTest(t, `
		function M(stdlib, foreign, heap) {
			"use asm";
			var h = new stdlib.Int32Array(heap);
			function g(a) { a = a | 0; h[((a & 7) << 2) >> 2] = a; return h[((a & 7) << 2) >> 2] | 0 }
			function f(a) { a = a | 0; var s = 0, i = 0; for (i = 0; (i | 0) < 64; i = (i + 1) | 0) s = (s + (g((a + i) | 0) | 0)) | 0; return s | 0 }
			return { f: f }
		}
		var buf = new ArrayBuffer(65536); track(buf);
		var m = M(globalThis, {}, buf); buf = undefined`)); err != nil {
		t.Fatal(err)
	}
	// The module's calls in a script of their own, which learns of m.f,
	// not of M.
	if _, err := r.Run(compileForTest(t, `var t = 0; for (var i = 0; i < 2000; i++) t = (t + m.f(i)) | 0; t`)); err != nil {
		t.Fatal(err)
	}
	mv, err := r.Run(compileForTest(t, `m.f`))
	if err != nil || !mv.IsObject() {
		t.Fatalf("m.f: %v, %v", mv, err)
	}
	cl := r.objFn(mv.Object()).closure
	tc := cl.regTyped
	if tc == nil || tc.typedExt().twin == nil {
		t.Fatal("f has no typed code and twin")
	}
	twin := tc.typedExt().twin
	life := r.jit.regLearned[r.jitRegKeyOf(twin)]
	if life == nil || life.jitLearned == nil {
		t.Fatal("f's twin has no learned state")
	}
	calls := 0
	for _, list := range [2][]jitInline{life.inlines, life.nativeCalls} {
		for i := range list {
			calls++
			if list[i].tmpl != nil {
				t.Errorf("f's twin learned a call at %d with a template", list[i].pc)
			}
		}
	}
	if calls == 0 {
		t.Fatal("f's twin learned no call of g")
	}
	// The cache lets go of every function's code, their learned state
	// kept, as a flush that keeps it would.
	for key, e := range r.jit.regCache {
		r.jit.dropReg(key, e)
	}
	cl, tc, twin, mv = nil, nil, nil, Undefined
	if _, err := r.Run(compileForTest(t, `m = undefined; M = undefined`)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, `collect(); alive()`))
	if err != nil {
		t.Fatal(err)
	}
	if v.BoolValue() {
		t.Error("the module's heap survived two collections with its code let go of: the learned state held it")
	}
}
