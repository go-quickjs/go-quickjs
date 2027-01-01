//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// regOpsByNameForTest is each register operation by the name of its
// constant, read from package bytecode's source.
func regOpsByNameForTest(t *testing.T) map[string]bytecode.ROp {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "bytecode", "reg.go"), nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST || len(gd.Specs) == 0 {
			continue
		}
		if id, ok := gd.Specs[0].(*ast.ValueSpec).Type.(*ast.Ident); !ok || id.Name != "ROp" {
			continue
		}
		ops := map[string]bytecode.ROp{}
		for i, s := range gd.Specs {
			vs := s.(*ast.ValueSpec)
			if len(vs.Names) != 1 || i > 0 && len(vs.Values) != 0 {
				t.Fatalf("operation %d is not one name with its place's value", i)
			}
			ops[vs.Names[0].Name] = bytecode.ROp(i)
		}
		if ops["ROpCount"] != bytecode.ROpCount || ops["RGetIndex"] != bytecode.RGetIndex || ops["RIterRest"] != bytecode.RIterRest {
			t.Fatal("the operations' values are not their places")
		}
		delete(ops, "ROpCount")
		return ops
	}
	t.Fatal("no block of operations")
	return nil
}

// pendingSource is what the package's source says of calls whose answers
// are pending: each function that sets one that is not an instruction made
// whole, by name, and the operations each function of the package names.
func pendingSource(t *testing.T, ops map[string]bytecode.ROp) (setters map[string]bool, names map[string]map[string]bool) {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	setters, names = map[string]bool{}, map[string]map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), "jitGoPending{") && name != "jit_keyedaccessor.go" {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			named := map[string]bool{}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					if id, ok := n.X.(*ast.Ident); ok && id.Name == "bytecode" {
						if _, ok := ops[n.Sel.Name]; ok {
							named[n.Sel.Name] = true
						}
					}
				case *ast.CompositeLit:
					if id, ok := n.Type.(*ast.Ident); ok && id.Name == "jitGoPending" && len(n.Elts) != 0 {
						whole := false
						for _, e := range n.Elts {
							kv := e.(*ast.KeyValueExpr)
							whole = whole || kv.Key.(*ast.Ident).Name == "whole"
						}
						if !whole {
							setters[fd.Name.Name] = true
						}
					}
				}
				return true
			})
			names[fd.Name.Name] = named
		}
	}
	return setters, names
}

// Each operation whose call's answer may be pending (regPending) is named
// in regFinishCall's switch, which says what register the answer goes to,
// or here with what finishes it instead. An operation left to the switch's
// default has its answer written to R[B], a register it only reads.
func TestJITFinishCallOps(t *testing.T) {
	t.Parallel()
	ops := regOpsByNameForTest(t)
	setters, names := pendingSource(t, ops)
	// The functions that set a pending answer regFinishCall writes, and
	// which operations each does for: those it names, or an operation
	// another of them named, whose call it goes on with.
	const own, others = true, false
	known := map[string]bool{
		"jitRegGoCallMadeOf": own, "jitRegStepMade": others, "jitRegStepCallMade": others,
		"jitRegSpreadCall": others, "jitRegSuperMade": others, "jitRegForwardMade": others,
		"jitRegIterMade": own, "jitRegOpMade": own, "jitRegBuiltinMade": others,
		"jitRegDefineMade": own, "jitRegIterCallMade": others,
		// Callees native code called or inlined, by the instruction their
		// caller called them at.
		"jitRegGoCallInlined": others, "jitRegUnwindFrom": others, "jitRegTopExit": others,
		"jitRegStretchEnd": others, "jitUnwindBegin": others, "jitUnwindTopBegin": others,
		"jitUnwindCaller": others, "jitUnwindRoot": others, "jitInEnd": others, "jitLazyLeft": others,
		// An operator's, whichever operation's: its answer made whole, a
		// throw alone left to regFinishCall.
		"jitRegOperatorDone": others, "jitOperatorPending": others,
		// A callee left with its answer, handed on.
		"pending": others,
	}
	for fn := range setters {
		if _, ok := known[fn]; !ok {
			t.Errorf("%s sets a pending answer: say here for which operations", fn)
		}
	}
	// What an operation's answer is made of where regFinishCall has none.
	elsewhere := map[string]string{
		"RNewClass":      "made whole, or a throw",
		"RCopyDataProps": "made whole, or a throw",
		"RForInStart":    "made whole",
	}
	pending := map[string]bool{}
	for fn, is := range known {
		if !setters[fn] {
			t.Errorf("%s sets no pending answer", fn)
		}
		if is == own {
			for op := range names[fn] {
				pending[op] = true
			}
		}
	}
	// And the element read whose getter native code calls.
	for op := range names["keyedAccessorAt"] {
		pending[op] = true
	}
	finished := names["regFinishCall"]
	if !pending["RGetIndex"] || !pending["RCallW"] || len(finished) == 0 {
		t.Fatalf("read %v and %v of the source", pending, finished)
	}
	for op := range pending {
		if finished[op] == (elsewhere[op] != "") {
			t.Errorf("%s's call may be pending: named by regFinishCall %v, finished elsewhere %q", op, finished[op], elsewhere[op])
		}
	}
	for op := range elsewhere {
		if !pending[op] {
			t.Errorf("%s's call is never pending", op)
		}
	}

	// Each named operation's answer goes to the register its description
	// (RegCode.Format) says it writes, the first it names, and to no other.
	// get_method_w writes the receiver past it; a write, a field's definition
	// or a cursor's close gives no answer; and
	// call_spread's, described by its operands as they lie, is R[B].
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	if _, err := r.Run(compileForTest(t, `function f() {}`)); err != nil {
		t.Fatal(err)
	}
	f := &frame{cl: jitGlobalClosureForTest(r, "f")}
	const a, b, c, regs = 3, 6, 8, 12
	first := regexp.MustCompile(`\br(\d+)\b`)
	for op := range finished {
		var x uint8
		if op == "RLit" {
			x = bytecode.RLitCall
		}
		code := []bytecode.RInstr{bytecode.MakeR(ops[op], x, a, b, c)}
		rc := &bytecode.RegCode{Code: code}
		want := map[int]string{}
		switch op {
		case "RSetProp", "RSetPrivate", "RAddProp", "RAddPropI", "RDefineField", "RDefinePrivate", "RIterClose":
		case "RCallSpread":
			want[b] = "answer"
		default:
			m := first.FindStringSubmatch(rc.Format(0))
			if m == nil {
				t.Errorf("%s: no register in %q", op, rc.Format(0))
				continue
			}
			var d int
			fmt.Sscan(m[1], &d)
			want[d] = "answer"
			if op == "RGetMethodW" {
				want[a+1] = fmt.Sprintf("register %d", b)
			}
		}
		const wb = 5
		for i := range regs {
			r.stack[wb+i] = Str(r.newString(fmt.Sprintf("register %d", i)))
		}
		next, ok, err := r.regFinishCall(f, &regCode{code: unsafe.Pointer(&code[0]), rc: rc}, wb, 0, Str(r.newString("answer")), nil)
		if next != 1 || !ok || err != nil {
			t.Errorf("%s: on at %d, %v, %v", op, next, ok, err)
		}
		for i := range regs {
			w := want[i]
			if w == "" {
				w = fmt.Sprintf("register %d", i)
			}
			if got := r.strGo(r.stack[wb+i].String()); got != w {
				t.Errorf("%s: register %d holds %q, want %q (%s)", op, i, got, w, rc.Format(0))
			}
			r.stack[wb+i] = 0
		}
	}
}

// finishCallSetup's functions read an element by a key whose site has met
// one key's getter: in a compound assignment, a logical one, a read and a
// write, and a read whose value is used, in a function, a generator and an
// async function, each telling what it read, what the object's variable
// holds after it, and what the write was made on. The getter, at its read
// cutAt, has the reader's code let go and leaves its own native code.
const finishCallSetup = `
	var reads = 0, cutAt = -1, answer = 0, throws = false, log = [], odd = { w: 0, x: 0, v: 1 }, even = { v: 1 }
	function leaves(o) { return o.v }
	function get() {
		reads++
		if (reads === cutAt) { cut(name); leaves(odd); if (throws) throw new RangeError("read " + reads); return answer }
		leaves(even)
		return 1
	}
	function set(v) { log.push(this === target ? "target" : typeof this, typeof v === "object" ? v === answer : v) }
	var bound = get.bind(undefined), arrow = () => get()
	var name = ""
	var target = {}
	function make(g) { target = {}; Object.defineProperty(target, "a-b", { get: g, set: set, configurable: true }) }
	function said(v, o) { return (o === target) + " " + (v === answer ? "answer" : typeof v + " " + String(v)) }
	function mul(o, k) { const v = (o[k] *= 2); return said(v, o) }
	function mulNamed(o) { const v = (o["a-b"] *= 2); return said(v, o) }
	function nullish(o, k) { const v = (o[k] ??= 5); return said(v, o) }
	function readWrite(o, k) { const v = o[k]; o[k] = v; return said(v, o) }
	function read(o, k) { const v = o[k]; return said(v, o) }
	function readTemp(p, k) { return said(p.o[k], p.o) }
	function caught(o, k) { let v = "none"; try { v = o[k] } catch (e) { return said(e.message, o) } return said(v, o) }
	function* genBody(o, k) { yield 0; const v = (o[k] ??= 5); yield said(v, o) }
	function gen(o, k) { const g = genBody(o, k); g.next(); return g.next().value }
	gen.body = "genBody"
	var told = ""
	async function asyncBody(o, k) { const v = (o[k] *= 2); told = said(v, o); await 0; return v }
	function async(o, k) { told = "none"; asyncBody(o, k).catch(() => {}); return told }
	async.body = "asyncBody"
	function drive(f, n, at, a, t) {
		log = []; answer = a; throws = t; reads = 0; cutAt = at; name = f.body || f.name
		const out = []
		for (let i = 0; i < n; i++) {
			let s
			try { s = f(f === readTemp ? { o: target } : target, "a-b") } catch (e) { s = e.name + ": " + e.message }
			if (i === n - 1 || reads >= at && at > 0) out.push(s)
		}
		return out.join() + " / " + log.slice(-6).join() + " / " + log.length
	}
	var object = { valueOf() { return 21 }, toString() { return "object" } }`

// A getter native code calls for an element read by a key gives its answer
// to the register the read writes where the reader's code cannot go on
// after it -- let go while the getter ran --, and Go finishes the read: a
// getter Go called, one native code called that Go finished, and one that
// throws. The object's register keeps the object, so a compound
// assignment's write is made on it.
func TestJITKeyedGetterFinishedByGo(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		for _, mode := range []string{"both tiers", "optimizing tier", "background"} {
			for _, getter := range []string{"get", "bound", "arrow"} {
				t.Run(fmt.Sprintf("%s/%s/marking=%v", mode, getter, marking), func(t *testing.T) {
					t.Parallel()
					if marking {
						jitMarkingForTest(t)
					}
					setTestSwitch(t, func(c *testConfig) { c.jit.noBaseline = mode == "optimizing tier" })
					for _, fn := range []string{"mul", "mulNamed", "nullish", "readWrite", "read", "readTemp", "caught", "gen", "async"} {
						for _, answer := range []string{"undefined, false", "7, false", "object, false", "null, false", "0, true"} {
							finishCallAgrees(t, fn, getter, answer, mode == "background")
						}
					}
				})
			}
		}
	}
}

// finishCallAgrees runs finishCallSetup's fn over an object whose getter
// is getter, answer (and whether it throws) what the getter gives at the
// read fn's code is let go at, each answer the interpreter's. The runs are
// short: code that leaves at its write each time is soon not what is run.
func finishCallAgrees(t *testing.T, fn, getter, answer string, background bool) {
	t.Helper()
	want := newTestRuntime(t, Config{})
	defer func() { want.Close(); want.ReleaseClosed() }()
	r := jitRuntimeForTest(t, Config{JIT: true})
	defer func() { r.Close(); r.ReleaseClosed() }()
	r.SetJITBackground(background)
	cuts := 0
	for _, rt := range []*Runtime{want, r} {
		rt.objSetOwnRaw(rt.global, rt.atoms.intern("cut"), Obj(rt.newNativeFunc("cut", 1,
			func(rt *Runtime, _ Value, args []Value) (Value, error) {
				if rt != r {
					return Undefined, nil
				}
				cl := jitGlobalClosureForTest(rt, rt.strGo(args[0].String()))
				if e := jitRegEntryOfForTest(rt, cl); e != nil && e.code != nil && !e.invalid {
					rt.jitRegInvalidate(cl, e, "test", jitTierSite{nil, -1, -1})
					cuts++
				}
				return Undefined, nil
			})), propDefault)
		if _, err := rt.Run(compileForTest(t, finishCallSetup+"\nmake("+getter+")")); err != nil {
			t.Fatal(err)
		}
	}
	for i, at := range []int{-1, -1, -1, 5, -1, 11, 2} {
		src := fmt.Sprintf(`drive(%s, 12, %d, %s)`, fn, at, answer)
		wv, werr := want.Run(compileForTest(t, src))
		gv, gerr := r.Run(compileForTest(t, src))
		if werr != nil || gerr != nil {
			t.Fatalf("round %d (%s): %v; interpreter %v", i, src, gerr, werr)
		}
		if r.strGo(gv.String()) != want.strGo(wv.String()) {
			t.Errorf("%s, round %d (%s): %s; interpreter %s", getter, i, src, r.strGo(gv.String()), want.strGo(wv.String()))
		}
	}
	if cuts == 0 && !background {
		t.Errorf("%s, %s, %s: the reader had no code to let go", fn, getter, answer)
	}
}
