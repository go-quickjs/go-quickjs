//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// Code judged not to pay on its first stretches (entrySlow) -- here
// invocations that do almost nothing -- is entered by Go again after
// jitNativeRetry calls the interpreter made of it, the bridge's made in
// place among them, and judged by what it does from then on
// (jitRegRetrySlow); with loops that run long it stays entered, retried or
// compiled again, which judges it afresh. Judged once, for good, it had
// stayed in the interpreter. f is compiled once its budget,
// jitInvocationsForCompile invocations, is spent, and judged at every
// jitSSAProbe-th stretch after. With the Go table each call is an entry of
// Go's, a stretch; the native handlers' bridge enters the code itself, at
// no round trip's cost, and f's stretches there are the levels Go takes
// over (jitBridgeTake), at its call of a host's function each time -- a
// body that never leaves native code has none.
func TestJITSlowCodeJudgedAgain(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name   string
		native bool
		body   string
	}{
		{"Go table", false, ""},
		{"bridge", true, "s = (s + nop()) | 0;"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			setup := `
				var o = { k: 1 }
				function f(n) { let s = o.k; ` + c.body + ` for (let i = 0; i < n; i++) s = (s * 3 + i) | 0; return s }`
			const long = `let t = 0; for (let k = 0; k < 3000; k++) t = (t + f(200)) | 0; t`
			made := func(cfg Config) *Runtime {
				r := newTestRuntime(t, cfg)
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				r.objSetOwnRaw(r.global, r.atoms.intern("nop"), Obj(r.newNativeFunc("nop", 0, func(*Runtime, Value, []Value) (Value, error) {
					return Int(1), nil
				})), propDefault)
				if _, err := r.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
				return r
			}
			r := made(Config{JIT: true}.withNative(c.native))
			if r.jitCallThreshold <= 1 {
				t.Skip("the runtime compiles eagerly (QJS_JIT_STRESS)")
			}
			cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("f")).value().Object()).closure
			short := fmt.Sprintf(`for (let k = 0; k < %d; k++) f(0)`, jitInvocationsForCompile+2*jitSSAProbe)
			if _, err := r.Run(compileForTest(t, short)); err != nil {
				t.Fatal(err)
			}
			// Its register code's state that outlives its compiles (regLearned).
			e := jitHintForTest(r, cl)
			if e == nil || !jitEntryCodeForTest(r, e) || !e.entrySlow {
				t.Fatalf("f was not judged slow on its short invocations: %+v", e)
			}
			// Declined, then retried: the declines counted where they are
			// made, by Go or by the bridge in place.
			probe := compileForTest(t, fmt.Sprintf(`for (let k = 0; k < %d; k++) f(0)`, jitSSAProbe))
			for range 2 * jitNativeRetry / jitSSAProbe {
				if e = jitHintForTest(r, cl); e == nil || e.slowBackoff != 0 {
					break
				}
				if _, err := r.Run(probe); err != nil {
					t.Fatal(err)
				}
			}
			if e == nil || e.slowBackoff == 0 {
				t.Fatalf("f not retried after its declined calls: %+v", e)
			}
			v, err := r.Run(compileForTest(t, long))
			if err != nil {
				t.Fatal(err)
			}
			wv, err := made(Config{}).Run(compileForTest(t, long))
			if err != nil || v.Number() != wv.Number() {
				t.Fatalf("= %v, interpreter %v, %v", v, wv, err)
			}
			if e = jitHintForTest(r, cl); e == nil || e.entrySlow {
				t.Errorf("f, its loops long now, was not entered again: %+v", e)
			}
		})
	}
}

// A call left to Go (jitCallDone), decided from what it met at its fourth
// call of Go -- a host's Go function, which native code calls only through
// Go -- is decided again when the code is compiled again (regCallSites),
// from what the caches know then: the plain function it calls now, called
// natively or inlined. The callee is a host's function because nothing
// native code may come to call another way is: a script's callee native
// code does not call in place (a bound function's, a proxy's) is no call
// of Go to settle once native code makes it a generic call.
func TestJITCallLeftToGoDecidedAgain(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	if r.jitCallThreshold <= 1 {
		t.Skip("the runtime compiles eagerly (QJS_JIT_STRESS)")
	}
	r.objSetOwnRaw(r.global, r.atoms.intern("hostAdd"), Obj(r.newNativeFunc("hostAdd", 2, func(r *Runtime, _ Value, args []Value) (Value, error) {
		return Float(args[0].Number() + args[1].Number()), nil
	})), propDefault)
	const setup = `
		function add(a, b) { let s = a; for (let i = 0; i < 2; i++) s = (s + b) | 0; return s }
		var fn = hostAdd
		var o = { k: 1 }
		function h(n, j) { let s = 0; for (let i = 0; i < n; i++) { s = fn(s, i) | 0; if (j) s = (s + o.k) | 0 } return s }`
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		if _, err := r.Run(compileForTest(t, `h(200, 0)`)); err != nil {
			t.Fatal(err)
		}
	}
	cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("h")).value().Object()).closure
	// Its register code's state that outlives its compiles (regLearned),
	// its call sites by register pc.
	e := jitHintForTest(r, cl)
	if e == nil || !jitEntryCodeForTest(r, e) || !slices.Contains(e.callSites, jitCallDone) {
		t.Fatalf("h's call of a host's function was not left to Go: %+v", e)
	}
	// The plain function from now on, and a count that is a string, a
	// speculation h is compiled again for if nothing else has it so.
	serial := e.ssaSerial
	if v, err := r.Run(compileForTest(t, `fn = add; for (let k = 0; k < 12; k++) h('200', 0); h(200, 0)`)); err != nil || v.Number() != 39800 {
		t.Fatalf("= %v, %v, want 39800", v, err)
	}
	e = jitHintForTest(r, cl)
	if e == nil || e.ssaSerial == serial {
		t.Fatalf("h not compiled again: %+v", e)
	}
	if !slices.ContainsFunc(e.nativeCalls, func(x jitInline) bool { return x.closure() != nil && x.closure().fn.Name == "add" }) &&
		!slices.ContainsFunc(e.inlines, func(x jitInline) bool { return x.closure() != nil && x.closure().fn.Name == "add" }) {
		t.Errorf("h's call, left to Go, not decided again for add: reopts %d callSites %v nativeCalls %d inlines %d failed %v", e.reopts, e.callSites, len(e.nativeCalls), len(e.inlines), e.failed)
	}
}

// A native callee's call of a function native callers no longer call
// (notNative) is Go's, native code going on after it (mir's call):
// no native level is unwound, where Go had run the callee from its start
// and made and finished the frame of every native level
// below -- AWFY's Json, its readValue native, at each null, eight levels
// deep. Each answer is the interpreter's.
func TestJITCallsOfNotNativeCalleesAreGos(t *testing.T) {
	// Serial: holds the collector off (holdCollectorNow).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	defer holdCollectorNow(t)()
	const setup = `
		function leaf(x) { return String(x).length + x }
		function mid(x) { let s = 0; for (let j = 0; j < 2; j++) s = (s + leaf(x + j)) | 0; return s }
		function outer(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + mid(i)) | 0; return s }`
	want := newTestRuntime(t, Config{})
	t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
	r := jitRuntimeForTest(t, Config{JIT: true})
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, setup+`; outer(300); outer(300)`)); err != nil {
			t.Fatal(err)
		}
	}
	// Their register code's states that outlive their compiles, and the
	// links native callers call them through.
	leaf := jitHintForTest(r, r.objFn(r.objGetOwn(r.global, r.atoms.intern("leaf")).value().Object()).closure)
	mid := jitHintForTest(r, r.objFn(r.objGetOwn(r.global, r.atoms.intern("mid")).value().Object()).closure)
	leafLink, midLink := jitEntryLinkForTest(leaf), jitEntryLinkForTest(mid)
	if !jitEntryCodeForTest(r, leaf) || leafLink == nil || !jitEntryCodeForTest(r, mid) || midLink == nil || midLink.in == 0 {
		t.Skipf("mid not called natively, or leaf without code: %+v %+v", mid, leaf)
	}
	leaf.notNative, leafLink.entry, leaf.nativeRetry = true, 0, 0
	r.jitBridgeWordsForTest()
	unwound, goCalls := r.jit.unwound, r.jit.goCalls
	wv, err := want.Run(compileForTest(t, `outer(300)`))
	if err != nil {
		t.Fatal(err)
	}
	gv, err := r.Run(compileForTest(t, `outer(300)`))
	if err != nil || gv.Number() != wv.Number() {
		t.Fatalf("outer(300) = %v, %v; interpreter %v", gv, err, wv)
	}
	if n := r.jit.unwound - unwound; n != 0 || r.jit.goCalls == goCalls {
		t.Errorf("leaf's calls unwound %d native levels, Go made %d", n, r.jit.goCalls-goCalls)
	}
}

// An inlined callee's concat (ir.StringConcat) joins its own parts: its
// Extra counts them, which the inliner does not move as it moves the
// callee's slots past the caller's (ssa's shifted). Moved, the concat read
// its parts that far past them -- the caller's slots, or past every slot,
// which panicked: test262's decodeURI tests, decimalToPercentHexString
// inlined into their loops, here as test262 has them. The runtime has no
// memory limit: under jitDifferential's, the JIT's budget refuses the
// script's top level (jitCompiles), and nothing is inlined into its loops.
func TestJITInlinedConcat(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		function Test262Error(m) { this.message = m }
		function decimalToHexString(n) {
		  var hex = "0123456789ABCDEF";
		  n >>>= 0;
		  var s = "";
		  while (n) {
		    s = hex[n & 0xf] + s;
		    n >>>= 4;
		  }
		  while (s.length < 4) {
		    s = "0" + s;
		  }
		  return s;
		}

		function decimalToPercentHexString(n) {
		  var hex = "0123456789ABCDEF";
		  return "%" + hex[(n >> 4) & 0xf] + hex[n & 0xf];
		}
		var errorCount = 0;
		var count = 0;
		var indexP;
		var indexO = 0;

		for (var indexB = 0xE0; indexB <= 0xEF; indexB++) {
		  count++;
		  var hexB = decimalToPercentHexString(indexB);
		  var result = true;
		  for (var indexC = 0xC0; indexC <= 0xFF; indexC++) {
		    var hexC = decimalToPercentHexString(indexC);
		    try {
		      decodeURI(hexB + "%A0" + hexC);
		    } catch (e) {
		      if ((e instanceof URIError) === true) continue;
		    }
		    result = false;
		  }
		  if (result !== true) {
		    if (indexO === 0) {
		      indexO = indexB;
		    } else {
		      if ((indexB - indexP) !== 1) {
		        if ((indexP - indexO) !== 0) {
		          var hexP = decimalToHexString(indexP);
		          var hexO = decimalToHexString(indexO);
		          throw new Test262Error('#' + hexO + '-' + hexP + ' ');
		        }
		        else {
		          var hexP = decimalToHexString(indexP);
		          throw new Test262Error('#' + hexP + ' ');
		        }
		        indexO = indexB;
		      }
		    }
		    indexP = indexB;
		    errorCount++;
		  }
		}

		if (errorCount > 0) {
		  if ((indexP - indexO) !== 0) {
		    var hexP = decimalToHexString(indexP);
		    var hexO = decimalToHexString(indexO);
		    throw new Test262Error('#' + hexO + '-' + hexP + ' ');
		  } else {
		    var hexP = decimalToHexString(indexP);
		    throw new Test262Error('#' + hexP + ' ');
		  }
		  throw new Test262Error('Total error: ' + errorCount + ' bad Unicode character in ' + count + ' ');
		}
		errorCount + ':' + count`
	for _, c := range []jitStressConfig{
		{threshold: true},
		{threshold: true, budget: 1},
		{threshold: true, budget: 3, deopt: 7},
	} {
		r := newTestRuntime(t, Config{JIT: true})
		r.jitCallThreshold, r.jitICThreshold = 1, 1
		r.jitStress = c
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
		if s, err := r.ToString(v); err != nil || r.strGo(s) != "0:16" {
			t.Errorf("%+v: %v %v, want 0:16", c, s, err)
		}
		if r.JITStats().SSAEntries == 0 {
			t.Errorf("%+v: the script did not run natively", c)
		}
		r.Close()
	}
}

// A native call of a function its code calls natively, which native
// callers no longer call (notNative), is Go's, and teaches the caller
// nothing: no target to learn, no code to compile again (jitRegKnownCallee
// answers it). It counts toward the callee's being called natively again
// (jitRegRetryNative), which it is after jitNativeRetry
// such calls. Each answer is the interpreter's.
func TestJITKnownNotNativeCalleeCounted(t *testing.T) {
	// Serial: holds the collector off (holdCollectorNow).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	defer holdCollectorNow(t)()
	jitNoInlineForTest(t, "leaf")
	const setup = `
		function leaf(x) { return String(x).length + x }
		function mid(x) { let s = 0; for (let j = 0; j < 2; j++) s = (s + leaf(x + j)) | 0; return s }
		function outer(n) { let s = 0; for (let i = 0; i < n; i++) s = (s + mid(i)) | 0; return s }`
	want := newTestRuntime(t, Config{})
	t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
	r := jitRuntimeForTest(t, Config{JIT: true})
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, setup+`; outer(300); outer(300)`)); err != nil {
			t.Fatal(err)
		}
	}
	fnOf := func(name string) *closure {
		return r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
	}
	// Their register code's states that outlive their compiles, and the
	// links native callers call them through.
	leaf, mid := jitHintForTest(r, fnOf("leaf")), jitHintForTest(r, fnOf("mid"))
	leafLink, midLink := jitEntryLinkForTest(leaf), jitEntryLinkForTest(mid)
	if !jitEntryCodeForTest(r, leaf) || leafLink == nil || !jitEntryCodeForTest(r, mid) || midLink == nil || midLink.in == 0 ||
		!slices.ContainsFunc(mid.nativeCalls, func(x jitInline) bool { return x.cl.is(fnOf("leaf")) }) {
		t.Skipf("mid not called natively, or not calling leaf so: %+v %+v", mid, leaf)
	}
	leaf.notNative, leaf.nativeRetry, leaf.nativeBackoff = true, 0, 2
	r.jitBridgeWordsForTest()
	leafLink.clearCode()
	code, targets := jitEntryRegCodeForTest(r, mid).code, len(mid.nativeCalls)
	midCode := func() *jit.SSACode {
		if c := jitEntryRegCodeForTest(r, mid); c != nil {
			return c.code
		}
		return nil
	}
	wv, err := want.Run(compileForTest(t, `outer(300)`))
	if err != nil {
		t.Fatal(err)
	}
	run := func() {
		t.Helper()
		gv, err := r.Run(compileForTest(t, `outer(300)`))
		if err != nil || gv.Number() != wv.Number() {
			t.Fatalf("outer(300) = %v, %v; interpreter %v", gv, err, wv)
		}
	}
	run()
	if !leaf.notNative || leaf.nativeRetry == 0 {
		t.Fatalf("leaf's 600 calls: notNative %v, counted %d", leaf.notNative, leaf.nativeRetry)
	}
	if midCode() != code || len(mid.nativeCalls) != targets || mid.inlineReopt || mid.reopt {
		t.Fatalf("mid learned from calls of a known target: code kept %v, targets %d -> %d, inlineReopt %v, reopt %v",
			midCode() == code, targets, len(mid.nativeCalls), mid.inlineReopt, mid.reopt)
	}
	for i := 0; leaf.notNative; i++ {
		if i == 10 {
			t.Fatalf("leaf not called natively again after 6,600 calls: counted %d", leaf.nativeRetry)
		}
		run()
	}
}
