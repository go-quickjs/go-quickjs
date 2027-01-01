//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// bridgeOpsSetup is what the operations' functions read: objects read and
// written by a key, strings and arrays searched, BigInts, a typed array.
const bridgeOpsSetup = `
var o = { a: 1, b: 2, c: 3, d: 4, e: 5, f: 6, g: 7, h: 8, i: 9 };
var w = { a: 0, b: 0, c: 0, d: 0, e: 0, f: 0, g: 0, h: 0, i: 0 };
var ks = ["a", "b", "c", "d", "e", "f", "g", "h", "i"];
var arr = [0, 1, 2, 3, 4, 5, 6, 7, 8, 9];
var bs = [3n, 5n, 7n, 11n];
var str = "abcdefg" + ks.join("");
var g = { get a() { return 70 } };
var px = new Proxy({}, { has() { return true } });
var fz = Object.freeze({ a: 1 });
var dict = { a: 1, b: 2, c: 3, z: 0 }; delete dict.z;
var long = "y".repeat(200);
var shapes = [{ a: 1 }, { b: 1 }, { a: 1, c: 2 }, { d: 1, a: 2 }, { e: 1 }, { f: 1, g: 1, h: 1 }];
`

// bridgeOpsFunc is a function the bridge enters whose body, after a loop
// of its own (no leaf, which the handlers answer in place), is body.
func bridgeOpsFunc(body string) string {
	return `function f(x) { "use strict"; var t = 0; for (var k = 0; k < 4; k++) t += k; ` + body + ` }
function caller(from, n) {
	var s = "";
	for (var i = from; i < from + n; i++) {
		try { s += "," + String(f(i)) } catch (e) { s += "," + e.constructor.name + ":" + e.message }
	}
	return s
}`
}

// bridgeOpsCase is a body of f, which reads an operation of Go's that
// reads its operands alone (jitGoOperandsOnly); refuse says its operands
// make it refuse at the call x == 250, its level then taken at the exit.
type bridgeOpsCase struct {
	name, body string
	refuse     bool
}

var bridgeOpsCases = []bridgeOpsCase{
	{name: "keyed read", body: `return o[ks[x % 9]] + t`},
	{name: "array indexOf", body: `return ks.indexOf(ks[x % 9]) + t`},
	{name: "array includes", body: `return arr.includes(x % 13) ? 1 : 0`},
	{name: "array lastIndexOf", body: `return arr.lastIndexOf(x % 11)`},
	{name: "keyed write", body: `w[ks[x % 9]] = x; return w[ks[(x + 4) % 9]]`},
	{name: "in", body: `return ((ks[x % 9] in dict) ? 1 : 2) + (((x % 12) in o) ? 4 : 8) + ((ks[x % 9] in shapes[x % 6]) ? 16 : 32)`},
	{name: "delete", body: `var d = { a: 1, b: 2 }; d[ks[x % 9]] = 3; delete d[ks[x % 2]]; return d.a === undefined ? 1 : 0`},
	{name: "append", body: `var s = ""; for (var j = 0; j < x % 7; j++) s += ks[j]; return s`},
	{name: "template", body: "return `${bs[x % 4]}-${ks[x % 9]}-${t}`"},
	{name: "string add", body: `return "n" + bs[x % 4] + t`},
	{name: "BigInt", body: `return (bs[x % 4] * bs[(x + 1) % 4] + bs[x % 3]).toString()`},
	{name: "Math", body: `return Math.pow(x, 0.5) + Math.atan2(x, 3) + Math.hypot(x, 4) + Math.sin(x) + x % 3.5`},
	{name: "charCodeAt", body: `var r2 = long + ks[x % 9]; return r2.charCodeAt(x % 50) + r2.charCodeAt(r2.length - 1)`},
	{name: "new Array", body: `return new Array(x % 50 + 1).length`},
	{name: "holey store", body: `var h = []; h[3] = x; h[x % 5] = 1.5; return h.length + h[3]`},
	{name: "getter", body: `return (x === 250 ? g : o)[ks[0]] + t`, refuse: true},
	{name: "proxy has", body: `return (ks[0] in (x === 250 ? px : o)) ? 1 : 0`, refuse: true},
	{name: "frozen write", body: `(x === 250 ? fz : w)[ks[x % 9]] = x; return w[ks[(x + 4) % 9]]`, refuse: true},
	{name: "BigInt division by zero", body: `return (bs[x % 4] / (x === 250 ? 0n : 1n)).toString()`, refuse: true},
}

// bridgeOpsRun runs caller(0, 100), with f warmed up, then caller(100, n)
// in a runtime made by cfg, the JIT's with caller kept from the
// optimizing tier, so that its calls of f are the handlers': the second
// run's answer, and over it the levels taken at an exit, the calls of Go
// that took none, and the operations of those at which Go took a level
// (a poll's, a call's); and paced, where the runtime polls at a stress's
// pace (QJS_JIT_STRESS's budget), whose first poll in a level takes it,
// before its operations may pass it over or a refusal's exit take it.
func bridgeOpsRun(t *testing.T, cfg Config, src string, n int) (ans string, took []uint64, atExit, untaken uint64, paced bool) {
	t.Helper()
	r := newTestRuntime(t, cfg)
	defer r.Close()
	if cfg.JIT {
		r.SetJITWarmUp(1, 1)
	}
	if _, err := r.Run(compileForTest(t, bridgeOpsSetup+src)); err != nil {
		t.Fatal(err)
	}
	if cfg.JIT {
		jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	}
	if _, err := r.Run(compileForTest(t, "caller(0, 100)")); err != nil {
		t.Fatal(err)
	}
	var x0, u0 uint64
	if cfg.JIT {
		x0, u0 = r.jit.bridgeTakes[1], r.jit.bridgeUntaken
		r.jitTest.takeOp = func(op uint64) { took = append(took, op) }
	}
	v, err := r.Run(compileForTest(t, fmt.Sprintf("caller(100, %d)", n)))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JIT {
		atExit, untaken = r.jit.bridgeTakes[1]-x0, r.jit.bridgeUntaken-u0
		paced = r.jitStress.budget != 0
	}
	return r.strGo(v.String()), took, atExit, untaken, paced
}

// TestBridgeOperationsTakeNothing has a function the handlers' bridge
// enters make, at each call, a call of Go of an operation that reads its
// operands alone (jitGoOperandsOnly): Go takes the level over at none of
// them (jitGoTakes), and each answer is the interpreter's. Where an
// operand makes the operation refuse -- a getter, a proxy's trap, a frozen
// object's write in strict code, a BigInt's division by zero -- the code
// leaves at the call and Go takes the level at that exit, which finishes
// the operation as the interpreter does, its answer or its error the
// interpreter's. With the collector marking too (jitMarkingForTest), and
// a stack trace read past each call (the error's).
func TestBridgeOperationsTakeNothing(t *testing.T) {
	// Serial: the write-barrier flag (jitMarkingForTest) in its marking
	// runs.
	for _, marking := range []bool{false, true} {
		for _, c := range bridgeOpsCases {
			t.Run(fmt.Sprintf("%s/marking=%v", c.name, marking), func(t *testing.T) {
				// Serial: the write-barrier flag, as above.
				if marking {
					jitMarkingForTest(t)
				}
				src := bridgeOpsFunc(c.body)
				want, _, _, _, _ := bridgeOpsRun(t, Config{}, src, 300)
				got, took, atExit, untaken, paced := bridgeOpsRun(t, Config{JIT: true}.withNative(true), src, 300)
				if got != want {
					t.Fatalf("got %.200q, want the interpreter's %.200q", got, want)
				}
				if untaken == 0 && !paced {
					countFatalf(t, "no call of Go passed a level the bridge entered over: the case tests nothing (taken at calls of %v, %d at an exit)", took, atExit)
				}
				bridgeOpsTookNone(t, took)
				if c.refuse && atExit == 0 && !paced {
					countErrorf(t, "the refusing operand's call taken at no exit")
				}
			})
		}
	}
}

// bridgeOpsTookNone fails t where Go took a level the bridge entered over
// at a call of Go of an operation that reads its operands alone.
func bridgeOpsTookNone(t *testing.T, took []uint64) {
	t.Helper()
	for _, op := range took {
		if !jitGoTakes(op) {
			t.Errorf("a level taken at a call of operation %d, which reads its operands alone (of %d taken: %v)", op&0xff, len(took), took)
			return
		}
	}
}

// TestBridgeOperationsStackTrace has a function the bridge enters read a
// property by a key Go reads (no take), then throw: the error's stack
// names it, read from the frame its throw's exit makes, below no frame
// of an earlier call's.
func TestBridgeOperationsStackTrace(t *testing.T) {
	t.Parallel()
	src := `function f(x) { "use strict"; var t = 0; for (var k = 0; k < 4; k++) t += k;
	t += o[ks[x % 9]]; if (x === 250) throw new Error("at " + t); return t }
function caller(from, n) {
	var s = "";
	for (var i = from; i < from + n; i++) {
		try { s += "," + f(i) } catch (e) { s += "," + e.message + "|" + e.stack.split("\n").slice(0, 3).map(l => l.trim().split(" ")[1]).join("<") }
	}
	return s
}`
	want, _, _, _, _ := bridgeOpsRun(t, Config{}, src, 300)
	got, took, _, untaken, paced := bridgeOpsRun(t, Config{JIT: true}.withNative(true), src, 300)
	if got != want || !strings.Contains(got, "f<caller") {
		t.Fatalf("got %.300q, want the interpreter's %.300q, naming f and its caller", got, want)
	}
	if untaken == 0 && !paced {
		countErrorf(t, "no call of Go passed a level the bridge entered over: the test tests nothing")
	}
	bridgeOpsTookNone(t, took)
}

// TestBridgeOperationsMemoryLimit has the operations that allocate --
// a string's +=, a template, an object literal's pool -- reach the
// runtime's memory limit in a function the bridge enters: with the
// memory meter on, each refuses (jitGoAppend, jitGoConcat, the pool's
// refill), the level taken at its exit, where the interpreter's
// instruction meets the limit and stops the script as the interpreter
// does, with its error.
func TestBridgeOperationsMemoryLimit(t *testing.T) {
	t.Parallel()
	collectSeldom(t, 3000) // of a heap near its 48 MB
	for _, body := range []string{
		`var s = "x"; for (var j = 0; j < 40; j++) s += s + ks[j % 9]; return s.length`,
		"var s = `x`; for (var j = 0; j < 40; j++) s = `${s}${s}${j}`; return s.length",
		`var a = []; for (var j = 0; j < 1e7; j++) a.push({ p: j, q: x }); return a.length`,
	} {
		t.Run(body[:24], func(t *testing.T) {
			t.Parallel()
			src := bridgeOpsFunc(`if (x < 250) return t + o[ks[x % 9]]; ` + body)
			run := func(cfg Config) error {
				cfg.MemoryLimit = 48 << 20
				r := newTestRuntime(t, cfg)
				defer r.Close()
				if cfg.JIT {
					r.SetJITWarmUp(1, 1)
				}
				if _, err := r.Run(compileForTest(t, bridgeOpsSetup+src)); err != nil {
					t.Fatal(err)
				}
				if cfg.JIT {
					jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
				}
				_, err := r.Run(compileForTest(t, "caller(0, 300)"))
				return err
			}
			want, got := run(Config{}), run(Config{JIT: true}.withNative(true))
			if want == nil || got == nil || got.Error() != want.Error() {
				t.Fatalf("got %v, want the interpreter's %v", got, want)
			}
		})
	}
}

// TestBridgeOperationsInterrupt has a function the bridge enters loop
// on operations that take no level (a keyed read and a search) and
// nothing else, its context cancelled while it loops: the loop's poll,
// which takes the level (jitGoTakes), sees it and stops the script in
// time, as the interpreter's loop does.
func TestBridgeOperationsInterrupt(t *testing.T) {
	t.Parallel()
	src := bridgeOpsFunc(`var n = x < 250 ? 3 : 1e15; for (var j = 0; j < n; j++) t += o[ks[j % 9]] + ks.indexOf(ks[j % 9]); return t`)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, bridgeOpsSetup+src)); err != nil {
		t.Fatal(err)
	}
	jitClosureOfForTest(t, r, "caller").closureCode.jitRegRefused = true
	if _, err := r.Run(compileForTest(t, "caller(0, 100)")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.SetContext(ctx)
	defer r.SetContext(context.Background())
	u0 := r.jit.bridgeUntaken
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	_, err := r.Run(compileForTest(t, "caller(100, 300)"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled loop ended with %v, want %v", err, context.Canceled)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("the loop stopped %v after it began, its context cancelled after 50ms", d)
	}
	if r.jit.bridgeUntaken == u0 && r.jitStress.budget == 0 {
		countErrorf(t, "no call of Go passed a level the bridge entered over: the test tests nothing")
	}
}

// TestBridgeOperationsCollect has the collector run, marking, through
// long stretches of a function the bridge enters that allocate by
// operations that take no level -- strings, templates, arrays -- its
// level never taken: the answers the interpreter's.
func TestBridgeOperationsCollect(t *testing.T) {
	// Serial: forces collections, and the write-barrier flag
	// (jitMarkingForTest).
	jitMarkingForTest(t)
	src := bridgeOpsFunc(`var s = ""; var a = new Array(x % 30 + 1); for (var j = 0; j < 400; j++) { s += ks[j % 9]; a[j % a.length] = ` + "`${j}:${x}`" + `; } return s.length + a[x % a.length].length`)
	want, _, _, _, _ := bridgeOpsRun(t, Config{}, src, 300)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				runtime.GC()
			}
		}
	}()
	got, took, _, untaken, paced := bridgeOpsRun(t, Config{JIT: true}.withNative(true), src, 300)
	close(done)
	wg.Wait()
	if got != want {
		t.Fatalf("got %.200q, want the interpreter's %.200q", got, want)
	}
	if untaken == 0 && !paced {
		countErrorf(t, "no call of Go passed a level the bridge entered over: the test tests nothing")
	}
	bridgeOpsTookNone(t, took)
}

// TestGoOpsSorted holds every operation of Go (ssa.GoOp, read from its
// declaration) to one side: one that reads its operands alone and takes
// no level the bridge entered (jitGoOperandsOnly), or one that takes them
// -- so that a new operation is sorted by whoever adds it.
func TestGoOpsSorted(t *testing.T) {
	t.Parallel()
	takes := []string{"GoCall", "GoPoll", "GoClosure", "GoClose", "GoCompare", "GoNumber", "GoEqual", "GoCells",
		"GoLeaf", "GoArgument", "GoHost", "GoIterResult", "GoIterClose", "GoAwait", "GoTailTo"}
	file, err := parser.ParseFile(token.NewFileSet(), "../jit/ssa/build.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range file.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST || len(gd.Specs) == 0 {
			continue
		}
		if vs := gd.Specs[0].(*ast.ValueSpec); len(vs.Names) != 1 || vs.Names[0].Name != "GoAdd" {
			continue
		}
		for _, sp := range gd.Specs {
			// Not goOps, which is past the last.
			if name := sp.(*ast.ValueSpec).Names[0].Name; name != "goOps" {
				names = append(names, name)
			}
		}
	}
	if len(names) < 40 {
		t.Fatalf("found %d operations of Go in ssa's declaration", len(names))
	}
	if len(names) >= 64 {
		t.Errorf("%d operations of Go: jitGoOperandsOnly holds 64", len(names))
	}
	for i, name := range names {
		op := uint64(i + 1) // GoAdd is 1 + iota
		only, take := !jitGoTakes(op), slices.Contains(takes, name)
		if only == take {
			t.Errorf("%s (%d): in jitGoOperandsOnly %v, listed as taking %v: want one", name, op, only, take)
		}
	}
	for _, name := range takes {
		if !slices.Contains(names, name) {
			t.Errorf("%s, listed as taking, is no operation of Go", name)
		}
	}
}
