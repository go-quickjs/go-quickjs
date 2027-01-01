//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// BigInts on the heap that Go makes from native code (ssa.GoArith, GoAdd)
// given back for the next result, as the interpreter gives them back
// (bigRelease): an operator's operand that is a fresh operator's result,
// and the value of a local that holds its values alone, which the
// result is stored over (ssa.CallSite's Release, the VM's
// regSoleRegisters).
// The programs are the root package's TestBigIntGivenBack,
// TestBigIntSoleLocalPending and TestBigIntSoleLocals: what is given back
// and what may not be -- a value an array, a call, a string, a global, a
// closure, another local or an operand still to be taken holds -- each
// answer Node's, compiled at first call and as the JIT does by default.
var bigReleasePrograms = []struct{ src, want string }{
	{`(function () {
  var out = [];
  function g(v) { out.push(String(v)); return v; }
  function run(n) {
    var a = (1n << 200n) + 12345n, b = (1n << 300n) - 1n, c = 7n ** 90n, t, u, keep = [];
    for (var i = 0; i < n; i++) {
      t = a * b;                       // stored: never given back
      u = t + c;                       // t is a local's, not fresh
      keep.push(a * b + c, u - t, t);  // fresh sums go to an array
      keep.push((a * b) * (a * b) % c);
      keep.push(((a * b) + g(a * c)) - (b * c));
      keep.push((a * b) + (i & 1 ? b * b : c * c));
      try { keep.push((a * b) / (c - c)); } catch (e) { keep.push(e.constructor.name); }
      keep.push(((a << 100n) ^ (b >> 3n)) & (c | (a * 3n)));
      keep.push(String((a * b) + c) + ":" + ((a * b) - c));
      var p = 1n;
      for (var k = 0; k < 20; k++) p = p * (a + BigInt(k)) % b;
      keep.push(p, t, u);
      a = a + b * 3n;
      b = ((b * b) >> 300n) + 977n;
      c = c * 5n + (a % 1000n);
    }
    return keep;
  }
  var r = run(30).join(",");
  var h = 0;
  for (var i = 0; i < r.length; i++) h = (h * 31 + r.charCodeAt(i)) | 0;
  return out.length + " " + r.length + " " + h;
})()`, "30 54386 -538156609"},
	{`var h = 0n;
function f(n) {
  var s = (1n << 300n) + 12345n, m = (1n << 400n) + 7n, q = (1n << 450n) + 99n, t = 0n;
  for (var i = 0; i < n; i++) {
    s = s * (s = s * 3n % m, t = q * 3n % m, 5n) % m;
    q = q + t;
    h = (h * 31n + (s & 0xffffffffffffn)) % 1000000007n;
  }
  return n;
}
for (var k = 0; k < 20; k++) f(100);
String(h);`, "190683611"},
	{`var out = [], keep = [], saved = [], gk;
var B = 1n << 200n;
  BigInt.prototype.save = function () { "use strict"; saved.push(this); return 0n; };
  // Locals that hold their values alone: given back as they are assigned.
  function alone(n) {
    var sum = 0n, a = B + 5n, q = 1n, r = 7n, t = B;
    for (var i = 0; i < n; i++) {
      sum = sum + a * a;
      a = a + 3n;
      q = 10n * q * (a % 97n + 1n);
      r = (r * a + q) % (B + 1n);
      t = t * 3n >> 1n;
    }
    return [sum, a, q, r, t].join(",");
  }
  // A local's value copied to another local, pushed, stored to a global,
  // read a property of, crossing a jump, captured, or read by arguments:
  // each kept by something else, never given back.
  function copied(n) {
    var k = B, x;
    for (var i = 0; i < n; i++) {
      k = k * 3n + 1n;
      x = k;
      keep.push(x);
    }
    return n;
  }
  function pushed(n) {
    var k = B;
    for (var i = 0; i < n; i++) {
      k = k * 5n + 2n;
      keep.push(k);
    }
    return n;
  }
  function global(n) {
    var k = B;
    for (var i = 0; i < n; i++) {
      k = k * 7n + 1n;
      gk = k;
      keep.push(gk);
    }
    return n;
  }
  function method(n) {
    var k = B;
    for (var i = 0; i < n; i++) {
      k = k * 11n + 1n;
      k.save();
    }
    return n;
  }
  function jump(n, c) {
    var k = B, j = 1n;
    for (var i = 0; i < n; i++) {
      k = k * 13n + 1n;
      keep.push(c ? k : j);
    }
    return n;
  }
  function captured(n) {
    var k = B, get = function () { return k; };
    for (var i = 0; i < n; i++) {
      k = k * 17n + 1n;
      keep.push(get());
    }
    return n;
  }
  function args(n) {
    var k = B;
    for (var i = 0; i < n; i++) {
      k = k * 19n + 1n;
      keep.push(arguments.length === 1 ? k : 0n);
    }
    return n;
  }
  function shared(n) {
  var a0 = B * 3n, k;
  for (var i = 0; i < n; i++) {
    k = a0;
    for (var j = 0; j < 3; j++) k = k * 5n + 1n;
    keep.push(a0);
  }
  return n;
}
function returned(k) {
    for (var i = 0; i < 3; i++) k = k * 23n + 1n;
    return k;
  }
  function viaReturn(n) {
    var k = B;
    for (var i = 0; i < n; i++) {
      k = returned(k) + 0n;
      keep.push(returned(k));
    }
    return n;
  }
  out.push(alone(200), alone(200), copied(30), pushed(30), global(30), method(30), jump(30, true),
    captured(30), args(30), viaReturn(30), shared(30), keep.join(","), saved.join(","));
var s = out.join("|");
var h = 0;
for (var i = 0; i < s.length; i++) h = (h * 31 + s.charCodeAt(i)) | 0;
out.length + " " + s.length + " " + h;`, "13 23551 110140091"},
}

func TestJITBigIntGivenBack(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, stress := range []bool{true, false} {
		for i, p := range bigReleasePrograms {
			r := newTestRuntime(t, Config{JIT: true})
			if stress {
				r.jitCallThreshold, r.jitICThreshold = 1, 1
			}
			for round := range 3 {
				got, err := r.Run(compileForTest(t, p.src))
				if err != nil {
					t.Fatal(err)
				}
				if g := r.strGo(got.String()); g != p.want {
					t.Fatalf("stress %v, program %d, round %d: %s, Node's %s", stress, i, round, g, p.want)
				}
			}
			r.Close()
			r.ReleaseClosed()
		}
	}
}

// A loop of sums and products of BigInts of 256 bits, microbench.js's
// bigint_arith, compiled: warm, its blocks are given back as it goes, as
// the interpreter gives them back, rather than allocated anew at each turn.
func TestJITBigIntGivenBackAllocs(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := newTestRuntime(t, Config{JIT: true})
	jitDefaultsForTest(r)
	defer func() { r.Close(); r.ReleaseClosed() }()
	if _, err := r.Run(compileForTest(t, `
		function arith(n) {
			var sum = 0n, a = 1n << 123n, incr = 1n
			for (var i = 0; i < n; i++) {
				sum += a * a
				a += incr
			}
			return Number(sum % 1000003n)
		}`)); err != nil {
		t.Fatal(err)
	}
	run := compileForTest(t, `arith(1000)`)
	for range 20 {
		if _, err := r.Run(run); err != nil {
			t.Fatal(err)
		}
	}
	e := jitCodeForTest(r, "arith")
	if e == nil || e.invalid {
		countSkipf(t, "arith has no code")
	}
	made, fresh := r.jit.bigLeafs, r.jit.bigLeafNew
	before := figuresOf(r)
	got, err := r.Run(run)
	after := before.since(t, r, few)
	if err != nil {
		t.Fatal(err)
	}
	// Node's.
	if g := got.Number(); g != 273446 {
		t.Fatalf("arith(1000) = %v, want 273446", g)
	}
	// 3000 operators made, by the leaf (jitBigLeaf), of 2000 BigInts of 4
	// and 5 words: in a few new blocks, not thousands.
	if n, m := r.jit.bigLeafs-made, r.jit.bigLeafNew-fresh; n < 3000 || m > 20 {
		countFatalf(t, "arith(1000): the leaf made %d operators, in %d new blocks", n, m)
	}
	// Nor anything else allocated, where the build allocates as an ordinary
	// one does.
	if n := after.mallocs; n > 200 && allocsOrdinary() {
		countFatalf(t, "arith(1000) allocated %d times", n)
	}
}

// A frame native code left that Go goes on with in the interpreter
// (jitRegLeft) has each register an operator gives back the BigInt of
// (regOwnedDest) that is dead there undefined (jitRegOwnedDead): the
// interpreter reads that register's old value at the operator, to give
// its BigInt back, and no state names a dead register, so its slot held
// the value the interpreter last wrote, which native code may have
// replaced since, or, in a frame a native call enters with its parameters
// alone, what the stack held. The release programs and a loop whose owned
// local is dead between its last read and the operator, at which a guard
// fails, under the stress's deoptimizations: every frame Go goes on with
// has its dead owned registers undefined, and the answers are Node's.
func TestJITOwnedRegistersDeadUndefined(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	programs := append(bigReleasePrograms[:len(bigReleasePrograms):len(bigReleasePrograms)], struct{ src, want string }{`
var big = (1n << 200n) + 12345n;
function f(n, at) {
  var t = big * 3n, s = 0, out = [];
  for (var i = 0; i < n; i++) {
    var u = t + 1n;
    s += (i === at ? 'x' : 1);
    t = big * BigInt(i + 7);
    out.push(u % 1000n);
  }
  return out.length + ':' + out[n - 1] + ':' + s;
}
var r = [];
for (var j = 0; j < 4; j++) r.push(f(300, j * 70 + 10));
r.join(',')`, ""})
	checked, owned := 0, 0
	bad := ""
	note := func(r *Runtime, e *jitRegEntry, wb, pc int) {
		checked++
		ipc := e.ipc(pc)
		for _, reg := range e.owned {
			if ipc < 0 || e.p.LiveAt(ipc, int(reg)) {
				continue
			}
			owned++
			if v := r.stack[wb+int(reg)]; !v.IsUndefined() && bad == "" {
				bad = fmt.Sprintf("register %d dead at register pc %d holds %s", reg, pc, regNativeShow(r, v, nil))
			}
		}
	}
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.leftNote = note })
	for i, p := range programs {
		if p.want == "" {
			// The interpreter's answer.
			want := newTestRuntime(t, Config{})
			t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
			v, err := want.Run(regBigCompile(t, p.src))
			if err != nil {
				t.Fatal(err)
			}
			p.want = want.strGo(v.String())
		}
		r := regBigRuntime(t)
		regStressForTest(r, regStressConfigs[0])
		prog := regBigCompile(t, p.src)
		for round := range 3 {
			got, err := r.Run(prog)
			if err != nil {
				t.Fatal(err)
			}
			if g := r.strGo(got.String()); g != p.want {
				t.Fatalf("program %d, round %d: %s, want %s", i, round, g, p.want)
			}
		}
	}
	if bad != "" {
		t.Error(bad)
	}
	if owned == 0 {
		t.Fatalf("no frame Go went on with had an owned register dead (%d frames): the test no longer reaches it", checked)
	}
}

// The functions that write a native level's state into its frame for Go
// -- an exit's description applied (exitScratch.Apply), a call's state
// expanded (jit.ExpandCall), records written (jitRegApplyRecords) -- are
// these, each going on with the frame through jitRegLeft, directly or by
// the function named, which makes the frame whole for the interpreter
// (jitRegOwnedDead). A new one fails here until it is listed with the way
// it goes on, so that no frame native code left reaches the interpreter
// without it.
func TestJITFramesGoOnThroughLeft(t *testing.T) {
	t.Parallel()
	known := map[string]string{
		"jitRegStretchEnd":     "the stretch's end, its rest (jitDriveRest)",
		"jitRegFinishLevel":    "jitRegLeft",
		"jitRegUnwindFrom":     "jitRegFinishLevel",
		"jitRegUnwindLevelsTo": "jitRegUnwindFrom's levels, finished by jitRegFinishLevel or jitUnwindFinish",
		"jitRegTopBegin":       "the top's level, finished by jitRegTopExit or jitUnwindFinish",
		"jitRegTopExit":        "jitRegFinishLevel",
		"jitUnwindTopBegin":    "the stretch's end, then jitUnwindFinish",
		"jitUnwindBegin":       "the stretch's end, then jitUnwindFinish",
		"jitUnwindCaller":      "jitUnwindFinish, or native code where it goes on",
		"jitUnwindFinish":      "jitRegLeft",
		"jitUnwindRoot":        "the stretch's end (nativeJITExitEnd), its rest (jitDriveRest)",
		"jitLazyLeft":          "the exit's level, finished by jitRegFinishLevel or the stretch's end",
		"jitRegExpandLevel":    "its callers' levels, jitRegUnwind's and jitUnwindCaller's, finished by jitRegFinishLevel or jitUnwindFinish",
	}
	writes := func(call *ast.CallExpr) bool {
		switch fn := call.Fun.(type) {
		case *ast.SelectorExpr:
			switch fn.Sel.Name {
			case "jitRegApplyRecords", "ExpandCall", "ApplyExit":
				return true
			case "Apply":
				if x, ok := fn.X.(*ast.SelectorExpr); ok && x.Sel.Name == "exitScratch" {
					return true
				}
			}
		}
		return false
	}
	fset := token.NewFileSet()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	leftWrites := false
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if writes(call) {
						found[fd.Name.Name] = true
					}
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok && fd.Name.Name == "jitRegLeftOn" && sel.Sel.Name == "jitRegOwnedDead" {
						leftWrites = true
					}
				}
				return true
			})
		}
	}
	for fn := range found {
		if _, ok := known[fn]; !ok {
			t.Errorf("%s writes a native level's state for Go: list it with the way it goes on through jitRegLeft", fn)
		}
	}
	for fn := range known {
		if !found[fn] {
			t.Errorf("%s no longer writes a native level's state: take it off the list", fn)
		}
	}
	if !leftWrites {
		t.Error("jitRegLeft no longer makes the frame whole for the interpreter (jitRegOwnedDead)")
	}
}

// Such an operator that met an object is made for native code on its
// operands' values (abi.GoCallOperate), of no register, and gives nothing
// back: its destination's slot holds what the interpreter or native code
// last kept there, which may be something else's by then. t = o * 3n, o's
// valueOf a call of Go: the answers are the interpreter's.
func TestJITOperatorOwnedDestination(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
var big = (1n << 200n) + 12345n;
var o = { valueOf: function () { return peek() } };
function h(n) {
  var t = big * 2n, s = 0n;
  for (var i = 0; i < n; i++) {
    s = s + t % 7n;
    t = o * 3n;
  }
  return s;
}`
	var answers [2]string
	made := 0
	for k, jit := range []bool{false, true} {
		r := newTestRuntime(t, Config{JIT: jit})
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		if jit {
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(false)
		}
		var five Value
		peek := r.NewFunction("peek", 0, func(r *Runtime, this Value, args []Value) (Value, error) {
			if r.reuseQuiet == 0 {
				// Not a run for native code.
				return five, nil
			}
			for d := range r.frameDepth {
				f := &r.frames[d/frameBlockSize][d%frameBlockSize]
				if f.cl == nil || f.cl.reg == nil || f.cl.fn.Name != "h" {
					continue
				}
				c := f.cl.reg
				for _, w := range c.rc.Code {
					if _, ok := regOwnedDest(w); ok {
						made++
					}
				}
			}
			return five, nil
		})
		if err := r.SetProp(Obj(r.Global()), r.Intern("peek"), peek); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		var err error
		if five, err = r.Run(compileForTest(t, "5n")); err != nil {
			t.Fatal(err)
		}
		var out []string
		for range 4 {
			v, err := r.Run(compileForTest(t, "h(200)"))
			out = append(out, regNativeShow(r, v, err))
		}
		answers[k] = strings.Join(out, ",")
	}
	if answers[0] != answers[1] {
		t.Errorf("with the JIT %q, without %q", answers[1], answers[0])
	}
	if made == 0 {
		t.Error("native code had Go make no owned operator")
	}
}

// A result that is stored over a value nothing else holds is made in that
// value's block where none of its room has been given back: of numbers of a size
// new to the runtime, a loop's sums take one new block, not one more for the
// turn after the first, when the first sum's is not back yet.
func TestJITBigLeafOwnBlock(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	run := func(src string) string {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		return r.strGo(v.String())
	}
	run(`function sums(a, k, n) { var s, m = 0; for (var i = 0; i < n; i++) { s = a + k; m += Number(s % 1000003n) } return m }
		for (var i = 0; i < 50; i++) sums(1n << 130n, 1n << 70n, 100); ''`)
	jitNativeForTest(t, r, "sums")
	for _, bits := range []string{"510", "830"} {
		run("var a = 1n << " + bits + "n, k = 5n << 100n; ''")
		made, fresh := r.jit.bigLeafs, r.jit.bigLeafNew
		if got := run("var got = sums(a, k, 100); String(got === 100 * Number((a + k) % 1000003n))"); got != "true" {
			t.Errorf("100 sums past 2^%s come to %s", bits, run("String(got)"))
		}
		if n, m := r.jit.bigLeafs-made, r.jit.bigLeafNew-fresh; n != 200 || m != 1 {
			t.Errorf("of 200 operators past 2^%s the leaf made %d, in %d new blocks, want 200 and 1", bits, n, m)
		}
	}
}
