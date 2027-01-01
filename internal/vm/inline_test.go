package vm

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// intendedInlining is the functions of package vm the interpreter's hot
// paths call that must stay small enough for Go's inliner (a cost of 80):
// one that grows past it is a call where it was a few instructions, which
// no test fails and a benchmark shows only as a few per cent here and
// there. Each is inlinable in this package's builds with and without the
// JIT, and on main as of 2026-11 where main has it. Several had been lost
// to changes that grew them or what they call -- the prototype moved into
// the shape made Object.proto bigger, and plainArray, chainHasProxy,
// protoValue and ctorRoot, which call it, went over -- and were found only
// by diffing -gcflags=-m's "can inline" lines between builds.
var intendedInlining = []string{
	// Every call of a built-in: some 13 instructions of it where it is a call.
	"(*Runtime).callNative",
	// Inlined, it leaves a typed array's first values on its caller's stack.
	"(*Runtime).newTypedSource",
	// Inlined, they leave the view of an array on the method's stack.
	"(*Runtime).viewReceiver",
	"(*Runtime).viewArrayLike",
	"literalPrefix",
	// What the register interpreter's handlers, callObject and runFD call
	// for every property, element and call under the engine heap.
	"(*Runtime).objClass",
	"(*Runtime).objFlags",
	"(*Runtime).objShape",
	"(*Runtime).objWritten",
	"(*Runtime).objValAt",
	"(*Runtime).objCacheShape",
	"(*Runtime).objShapeIndex",
	"(*Runtime).objNoteApart",
	// The same of a header its caller has read, for the paths that ask one
	// object more than one thing.
	"(*Runtime).head",
	"(*Runtime).headShape",
	"(*Runtime).headVal",
	"(*Runtime).headSlot",
	"(*Runtime).headKeys",
	"(*Runtime).headProto",
	"(*Runtime).headElems",
	"(*Runtime).headTyped",
	"(*shape).growRoom",
	// An append's look at an array as a literal makes it.
	"(*Runtime).chainWatched",
	"(*Runtime).objIsExtensible",
	// An array method's read of an element, a handler's store into a captured
	// variable, an index's conversion, and a window's raise of the high water.
	"(*arrayLike).dense",
	"(*Runtime).setUpval",
	"(*Runtime).toInteger",
	"(*Runtime).stackWritten",
	"isHole",
	"remember",
	"ownOf",
	"megaSet",
	"(*Runtime).tick",
	"(*Runtime).checkDue",
	"(*Runtime).countWalk",
	"copyJoinPart",
	"(*Runtime).intString",
	"(*Runtime).keyFind",
	"(*Runtime).jitOn",
	"Value.IsObject",
	"Value.Object",
	"Obj",
	"Float",
	// A construction's root (constructWithTarget, pureConstruct).
	"(*shapeTree).siteRoot",
	"(*Runtime).orRoot",
	"(*shape).roomFor",
	"(*shape).noteBuilt",
	"(*funcData).ctorShape",
	// The gate of the first literal's lookup of its shared root.
	"(*Runtime).regLiteralKeyedRoot",
	// String keeping and prototype lookup.
	"(*Runtime).kept",
	// A callback's or a condition's boolean.
	"(*Runtime).Truthy",
	"(*Runtime).ownText",
	// Whether RegExp.prototype is the realm's still, which a call of test
	// asks four times over.
	"(*Runtime).pristine",
	// An ASCII subject's piece, cut where a replace writes it.
	"(*subject).slice",
	"(*Runtime).protoValue",
	// The register loop's typed array elements, in get_index's and
	// set_index's cases: past the budget, each is a call with the pc
	// live across it.
	"regTypedAt",
	"regTypedStore",
	// The register interpreter's handlers' jump and truthiness, which
	// keep a compare-and-branch's handler a leaf, and the state a frame
	// takes, keeps its pc in and gives back.
	"regJump",
	"(*Runtime).regTruthy",
	"(*regState).at",
	"(*regState).done",
	"(*Runtime).regEnter",
	"(*Runtime).regLeave",
	// An append's mark, its test of the JIT inline and its call behind
	// it: inlined, a runtime without the JIT makes no call for it.
	"(*regState).stringSeen",
	// What a call of the host's code, either way, says of the calls below it.
	"(*Runtime).sayHost",
	"(*Runtime).HostCode",
	"(*Runtime).HostBack",
	"(*Runtime).levelBegin",
	"(*Runtime).levelEnd",
	"(*Runtime).SayEntry",
	"(*Runtime).compiledBelow",
}

// intendedInlining64 are those of a 64-bit machine alone: elsewhere a payload
// is found by more steps, past the inliner's budget.
var intendedInlining64 = []string{
	"(*Runtime).objElems",
	"(*Runtime).objData",
	"(*Runtime).objFn",
	"(*Runtime).proxyOf",
	// A BigInt operation's operands.
	"(*Runtime).heapParts",
	"(*Runtime).iterCursor",
	"(*Runtime).cursorOf",
}

// intendedInlinedHeap is the heap's functions the package's calls of must be in
// line: an append's look for room and its store.
var intendedInlinedHeap = []string{"heap.(*Refs).ElemsEnd", "heap.AppendElem"}

// intendedInliningJIT is intendedInlining's of the build with the JIT:
// the reads and writes of a native level's frame words (jitLevel), each a
// field's load or store where it is inlined, which the JIT's side of Go
// makes at every exit and call it finishes.
var intendedInliningJIT = []string{
	"jitLevelOf",
	"jitLevel.Locals",
	"jitLevel.SetLocals",
	"jitLevel.Stack",
	"jitLevel.SetStack",
	"jitLevel.Base",
	"jitLevel.SetBase",
	"jitLevel.Index",
	"jitLevel.SetIndex",
	"jitLevel.Live",
	"jitLevel.SetLive",
	"jitLevel.Code",
	"jitLevel.SetCode",
	// A routine's call of Go (jit_gostub.go), the stubs' way in and out,
	// inlined in each stub: called instead -- jitStubCall taking the
	// context by address, jitStubDone grown with the views' work -- they
	// had made the stub-heavy micro-benchmarks, prop_create, prop_delete
	// and the destructuring rows among them, 6 to 35% slower.
	"jitStubCall",
	"jitStubDone",
	// Whether a generator is among a level's levels, one test of its depth
	// word at every call of Go of a native callee's and every exit.
	"(*Runtime).jitRegGensIn",
	// Whether a level's context is made, one compare at every start of code
	// that inlines and every call of Go from a native callee.
	"(*Runtime).jitContextsFor",
	// The walk's read of a record's continuation, in jitRegWalk at every
	// level a walk reads.
	"jitSlotWord",
	// The tier's mark, taken at each budget's start and each check that
	// moves it, and the test's hook beside it, a load and a test where no
	// test is watching.
	"jitRegTierMark",
	"(*Runtime).jitMarkTaken",
	// The count of a call Go declines for its code's verdict, made at each:
	// called instead, it made each call of a callback judged slow a tenth
	// dearer (map, forEach, reduce).
	"(*Runtime).jitRegDeclines",
	// The run calls of Go are of and the clock its code went on at, set at
	// each stretch and each call of Go (jitRunMark): a store or two each.
	"(*Runtime).jitRunBegin",
	"(*Runtime).jitRunSet",
	"(*Runtime).jitRunOn",
	"(*Runtime).jitRegRunOn",
	// The block of a BigInt operator the leaf makes, off the free lists.
	"jitLeafAlloc",
}

// intendedOnStack is what the JIT's calls of Go keep on the goroutine's
// stack, each a variable or a parameter of a function of package vm, which
// the build with the JIT's -gcflags=-m must not report "moved to heap" or,
// for a parameter, "leaking param": a call of Go from a native callee's
// level (jitRegGoCallFromRun) holds its state in a jitNestedCall, which
// had gone to the heap at every such call -- a quarter of a million
// objects in a render of the server-side React benchmark -- for a test
// hook was given the level's pointer through a function value
// (levelReadCheck), and jitRegPushLevel's parameter leaked with it.
var intendedOnStack = []struct{ fn, v string }{
	{"(*Runtime).jitRegGoCallFromRun", "n"},
	{"(*Runtime).jitRegGoCallNested", "n"},
	{"(*Runtime).jitRegTopExit", "n"},
	{"(*Runtime).jitInMakeFrames", "n"},
	{"(*Runtime).jitRegMakeLazy", "l"},
	{"(*Runtime).jitRegPushLevel", "l"},
	{"(*Runtime).jitRegNestedBeginRun", "n"},
	{"(*Runtime).jitRegNestedEnter", "n"},
}

// funcsByLine is, of the package's Go files, each function's name, as
// -gcflags=-m names it ("(*Runtime).f", "f"), by file and line.
func funcsByLine(t *testing.T) map[string][]funcSpan {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	out := map[string][]funcSpan{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			fn := fd.Name.Name
			if fd.Recv != nil && len(fd.Recv.List) == 1 {
				switch x := fd.Recv.List[0].Type.(type) {
				case *ast.StarExpr:
					if id, ok := x.X.(*ast.Ident); ok {
						fn = "(*" + id.Name + ")." + fn
					}
				case *ast.Ident:
					fn = x.Name + "." + fn
				}
			}
			out[name] = append(out[name], funcSpan{fn, fset.Position(fd.Pos()).Line, fset.Position(fd.End()).Line})
		}
	}
	return out
}

// funcSpan is a function's name and its lines.
type funcSpan struct {
	fn         string
	first, end int
}

// jitHostBuilds says whether a build for this host with the quickjs_jit
// tag has the JIT, as its files' build constraint says.
func jitHostBuilds() bool {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "linux/amd64", "windows/amd64", "darwin/arm64", "linux/arm64":
		return true
	}
	return false
}

// TestIntendedInlining builds the package with -gcflags=-m, plain and with
// the quickjs_jit tag, and fails for each function of intendedInlining the
// compiler does not report it can inline, as Go's own
// cmd/compile/internal/test's TestIntendedInlining does. Each build compiles
// the package anew unless the build cache has it -- some 25 seconds for the
// two then, under one second from the cache -- so it is skipped under
// -short; CI's go test ./... steps run it.
func TestIntendedInlining(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the package twice with -gcflags=-m")
	}
	gotool := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(gotool); err != nil {
		if gotool, err = exec.LookPath("go"); err != nil {
			t.Skip("no go command")
		}
	}
	can := regexp.MustCompile(`: can inline (\S+)`)
	// The two builds run at once, beside the package's other parallel tests.
	t.Parallel()
	for _, tags := range []string{"", "quickjs_jit"} {
		t.Run("tags="+tags, func(t *testing.T) {
			t.Parallel()
			args := []string{"build", "-gcflags=github.com/go-quickjs/go-quickjs/internal/vm=-m"}
			if tags != "" {
				args = append(args, "-tags", tags)
			}
			build := func(env ...string) []byte {
				cmd := exec.Command(gotool, append(args, ".")...)
				cmd.Env = append(os.Environ(), env...)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
				}
				return out
			}
			out := build()
			if !can.Match(out) {
				// The compiler said nothing: a build the cache answers prints
				// the output it kept, and where that is gone while the
				// package's archive is there, it prints nothing and succeeds.
				// Built again in a cache of the test's own, which compiles the
				// package and all it imports anew, only then.
				out = build("GOCACHE=" + t.TempDir())
				if !can.Match(out) {
					t.Fatalf("go %s printed no \"can inline\" line, in the build cache nor in a cache of its own: the compiler reported nothing", strings.Join(args, " "))
				}
			}
			inlinable := map[string]bool{}
			for _, m := range can.FindAllStringSubmatch(string(out), -1) {
				inlinable[m[1]] = true
			}
			fns := slices.Clone(intendedInlining)
			if strconv.IntSize == 64 {
				fns = append(fns, intendedInlining64...)
			}
			if tags == "quickjs_jit" && jitHostBuilds() {
				fns = append(fns, intendedInliningJIT...)
			}
			for _, fn := range fns {
				if !inlinable[fn] {
					t.Errorf("%s is no longer inlinable (tags %q): it has grown past the inliner's budget, or calls what has", fn, tags)
				}
			}
			for _, fn := range intendedInlinedHeap {
				if !strings.Contains(string(out), ": inlining call to "+fn+"\n") {
					t.Errorf("no call of %s is in line (tags %q)", fn, tags)
				}
			}
			if tags == "quickjs_jit" && jitHostBuilds() {
				spans := funcsByLine(t)
				heap := regexp.MustCompile(`(?m)([\w]+\.go):(\d+):\d+: (?:moved to heap|leaking param): (\w+)$`)
				on := map[[2]string]bool{}
				for _, m := range heap.FindAllStringSubmatch(string(out), -1) {
					line, _ := strconv.Atoi(m[2])
					for _, sp := range spans[m[1]] {
						if line >= sp.first && line <= sp.end {
							on[[2]string{sp.fn, m[3]}] = true
						}
					}
				}
				for _, w := range intendedOnStack {
					if on[[2]string{w.fn, w.v}] {
						t.Errorf("%s's %s goes to the heap (tags %q): -gcflags=-m says it is moved there, or leaks", w.fn, w.v, tags)
					}
				}
			}
		})
	}
}
