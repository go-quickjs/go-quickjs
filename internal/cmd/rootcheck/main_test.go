package main

import (
	"go/constant"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// TestNoReferenceHeldInGoMemory fails for each reference package vm's Go
// code holds in Go's heap over a call that may collect the engine's, where
// neither a root, a pin nor a trace finds it (docs/engine-heap-design.md,
// "Go code and the collector"). A finding is mended -- held, or put on the
// value stack -- or, where something else keeps the reference and the check
// cannot see it, its line says what: "// gcroot: reason". A reference in a
// word of the goroutine's stack is in order (rules.words): without the scan
// of it, the tool's -words=false lists those too.
func TestNoReferenceHeldInGoMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles package vm with -gcflags=-m and type-checks it, plain and with the JIT")
	}
	t.Parallel()
	for _, tags := range []string{"", "quickjs_jit"} {
		t.Run("tags="+tags, func(t *testing.T) {
			t.Parallel()
			p, err := load(filepath.Join("..", "..", "vm"), tags)
			if err != nil {
				t.Fatal(err)
			}
			r := vmRules()
			r.words = true
			for _, h := range check(p, r) {
				t.Error(h.String(p))
			}
			for at, why := range p.notes {
				if len(why) < 8 {
					t.Errorf("%s: a gcroot note without a reason", at)
				}
			}
		})
	}
}

// around are the packages that use vm, which the check reads with it.
func around() (dirs []string) {
	for _, d := range []string{".", "stdlib", "wasm/wasmjs", "inspector", "cmd/qjs"} {
		dirs = append(dirs, filepath.Join("..", "..", "..", filepath.FromSlash(d)))
	}
	return dirs
}

// TestNoReferenceHeldOutside is TestNoReferenceHeldInGoMemory of the packages
// around package vm: the public one, the standard library, WebAssembly's
// bridge, the inspector and the command. They hold what they must by the
// functions vm exports for it (OpenHeld, HoldValue, HoldValues, HoldUntil), or
// hold collections off. Code of the host's that they call may collect. None of
// them asks for a reference that nothing keeps (vmBare).
func TestNoReferenceHeldOutside(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the packages with -gcflags=-m and type-checks them")
	}
	t.Parallel()
	for _, tags := range []string{"", "quickjs_jit,quickjs_wasm"} {
		t.Run("tags="+tags, func(t *testing.T) {
			t.Parallel()
			p, err := loadAll(filepath.Join("..", "..", "vm"), tags, around()...)
			if err != nil {
				t.Fatal(err)
			}
			r := vmRules()
			r.words = true
			for _, h := range check(p, r) {
				t.Error(h.String(p))
			}
			for _, l := range bareUses(p, vmBare()) {
				t.Error(l)
			}
			for at, why := range p.notes {
				if len(why) < 8 {
					t.Errorf("%s: a gcroot note without a reason", at)
				}
			}
		})
	}
}

// TestRulesName fails for a name in the rules that package vm, or one of those
// around it, no longer has: a rule that says nothing hides that what it was for
// has changed.
func TestRulesName(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks package vm and those that use it")
	}
	t.Parallel()
	p, err := loadAll(filepath.Join("..", "..", "vm"), "quickjs_jit,quickjs_wasm", around()...)
	if err != nil {
		t.Fatal(err)
	}
	r := vmRules()
	g := newGraph(p)
	have := map[string]bool{}
	for _, f := range g.fns {
		have[f.name] = true
	}
	for id, o := range p.info.Defs {
		if v, ok := o.(*types.Var); ok && isFunc(v.Type()) {
			have[id.Name], have[p.name(v, id.Name)] = true, true
		}
	}
	names := map[string]bool{}
	for pkg := range p.pkgs {
		for _, n := range pkg.Scope().Names() {
			names[p.name(pkg.Scope().Lookup(n), n)] = true
		}
	}
	for _, m := range []map[string]bool{r.refs, r.rooted, r.parts} {
		for n := range m {
			if !names[n] {
				t.Errorf("no type %s", n)
			}
		}
	}
	for _, m := range []map[string]bool{r.pins, r.closes, r.lists, r.cut, r.safe, r.through, r.sinks, vmBare()} {
		for n := range m {
			if strings.HasPrefix(n, "Heap.") || strings.HasPrefix(n, "heap.") || strings.HasPrefix(n, "Handle.") || strings.HasPrefix(n, "Value.") || n == "Grow" {
				continue // the heap's, and the standard library's
			}
			if !have[n] {
				t.Errorf("no function %s", n)
			}
		}
	}
}

// TestSample holds the check to a package that has each kind of finding, and to
// one that uses it as those around package vm do, and beside each what is like it
// and in order.
func TestSample(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		dir     string
		outside []string
	}{{"sample", nil}, {"outside", []string{filepath.Join("testdata", "outside")}}} {
		t.Run(c.dir, func(t *testing.T) {
			t.Parallel()
			p, err := loadAll(filepath.Join("testdata", "sample"), "", c.outside...)
			if err != nil {
				t.Fatal(err)
			}
			src, err := os.ReadFile(filepath.Join("testdata", c.dir, c.dir+".go"))
			if err != nil {
				t.Fatal(err)
			}
			want := regexp.MustCompile(`// want( strict)?\r?$`)
			for _, words := range []bool{true, false} {
				r := rules{
					refs: set("Value", "Object"), rooted: set("Runtime"),
					pins: set("Runtime.hold"), sinks: set("Runtime.collect"), words: words,
				}
				var wants, got []string
				for i, l := range strings.Split(string(src), "\n") {
					if m := want.FindStringSubmatch(l); m != nil && (m[1] == "" || !words) && i > 4 {
						wants = append(wants, strconv.Itoa(i+1))
					}
				}
				for _, h := range check(p, r) {
					got = append(got, strconv.Itoa(p.fset.Position(h.pos).Line))
				}
				if !slices.Equal(got, wants) {
					t.Errorf("words %v: findings at lines %v, want %v", words, got, wants)
					for _, h := range check(p, r) {
						t.Log(h.String(p))
					}
				}
			}
		})
	}
}

// TestBareSample holds bareUses to the sample's lines that call Bare or take it,
// and to none where it is set.
func TestBareSample(t *testing.T) {
	t.Parallel()
	p, err := loadAll(filepath.Join("testdata", "sample"), "", filepath.Join("testdata", "outside"))
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join("testdata", "outside", "outside.go"))
	if err != nil {
		t.Fatal(err)
	}
	var wants, got []string
	for i, l := range strings.Split(string(src), "\n") {
		if strings.HasSuffix(strings.TrimSpace(l), "// bare") {
			wants = append(wants, "outside/outside.go:"+strconv.Itoa(i+1))
		}
	}
	for _, l := range bareUses(p, set("Bare")) {
		got = append(got, strings.Join(strings.Split(l, ":")[:2], ":"))
	}
	if len(wants) != 2 || !slices.Equal(got, wants) {
		t.Errorf("found %q, want %q", got, wants)
	}
}

// TestSilentCompiler: a compiler that says nothing of what goes to Go's heap is
// an error, not a package that has nothing there.
func TestSilentCompiler(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, text := range map[string]string{"go.mod": "module silent\n", "silent.go": "package silent\n\ntype T struct{}\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := load(dir, ""); err == nil || !strings.Contains(err.Error(), "says nothing") {
		t.Errorf("load gave %v", err)
	}
}

// TestEveryPayloadWriteTellsABarrier fails for each write of a reference
// into a payload or a record of Go's, in the packages that have some, of
// which no barrier is told before a collection may run
// (docs/engine-heap-design.md, "Writes into Go payloads"). A finding is
// mended by the barrier; a function that needs none stands among the rules'
// exceptions with its reason (vmBarrierRules), a list that only shrinks: an
// exception nothing needs fails too.
func TestEveryPayloadWriteTellsABarrier(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the packages with -gcflags=-m and type-checks them")
	}
	t.Parallel()
	const most = 31 // exceptions
	r := vmBarrierRules()
	if n := len(r.except); n > most {
		t.Errorf("%d functions are excepted, want at most %d: tell the barrier instead", n, most)
	}
	used := map[string]bool{}
	var mu sync.Mutex
	t.Run("packages", func(t *testing.T) {
		// Serial: what its subtests, which are parallel, used is looked at after it.
		for _, c := range []struct{ dir, tags string }{
			{"internal/vm", ""}, {"internal/vm", "quickjs_jit"}, {"wasm/wasmjs", "quickjs_wasm"}, {"inspector", ""}, {"stdlib", ""}, {".", ""},
		} {
			t.Run(c.dir+",tags="+c.tags, func(t *testing.T) {
				t.Parallel()
				p, err := load(filepath.Join("..", "..", "..", filepath.FromSlash(c.dir)), c.tags)
				if err != nil {
					t.Fatal(err)
				}
				found, need := checkBarriers(p, r)
				for _, u := range found {
					t.Error(u.String(p))
				}
				mu.Lock()
				defer mu.Unlock()
				for f := range need {
					used[f] = true
				}
			})
		}
	})
	for f, why := range r.except {
		if !used[f] {
			t.Errorf("%s needs no exception (%s)", f, why)
		}
	}
}

// TestSharedFunctions holds what the functions of a template share to its
// rules: written by no function but those that vmShareRules names, and its
// address compared to tell one function from another by none.
func TestSharedFunctions(t *testing.T) {
	t.Parallel()
	r, used := vmShareRules(), map[string]bool{}
	var mu sync.Mutex
	t.Run("vm", func(t *testing.T) {
		t.Parallel()
		for _, tags := range []string{"", "quickjs_jit"} {
			t.Run("tags="+tags, func(t *testing.T) {
				t.Parallel()
				p, err := load(filepath.Join("..", "..", "vm"), tags)
				if err != nil {
					t.Fatal(err)
				}
				found, need := checkShares(p, r)
				for _, f := range found {
					t.Error(f.String(p))
				}
				mu.Lock()
				defer mu.Unlock()
				for f := range need {
					used[f] = true
				}
			})
		}
	})
	t.Cleanup(func() {
		for _, m := range []map[string]string{r.writes, r.compares} {
			for f, why := range m {
				if !used[f] {
					t.Errorf("%s needs no exception (%s)", f, why)
				}
			}
		}
	})
}

// TestSharesSample holds the check to a package that has each kind of write
// and comparison it is to find, and beside each what is like it and in order.
func TestSharesSample(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("testdata", "shares")
	p, err := load(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(dir, "shares.go"))
	if err != nil {
		t.Fatal(err)
	}
	var wants, got []string
	for i, l := range strings.Split(string(src), "\n") {
		if strings.HasSuffix(strings.TrimSpace(l), "// want") {
			wants = append(wants, strconv.Itoa(i+1))
		}
	}
	found, used := checkShares(p, shareRules{
		data: set("data", "extra"), ids: set("data", "closure"), setters: set("setHome"), owns: set("Runtime.own"),
		writes: map[string]string{"plan": "a sample's"}, compares: map[string]string{},
	})
	for _, f := range found {
		got = append(got, strconv.Itoa(p.fset.Position(f.pos).Line))
	}
	if !slices.Equal(got, wants) {
		t.Errorf("findings at lines %v, want %v", got, wants)
		for _, f := range found {
			t.Log(f.String(p))
		}
	}
	if !used["plan"] {
		t.Error("the exception is not needed")
	}
}

// TestBarrierSample holds the check to a package that has each kind of
// write a barrier is owed, and beside each what is like it and in order.
func TestBarrierSample(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("testdata", "barriers")
	p, err := load(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(dir, "barriers.go"))
	if err != nil {
		t.Fatal(err)
	}
	r := barrierRules{
		rules:   rules{refs: set("Value", "Object"), sinks: set("Runtime.collect")},
		tracers: set("TracePayload", "TraceRecord"), barriers: set("barrier", "touch", "attach"), records: set("Realm"),
		swept: set("site"), roots: set("Runtime"), makers: set("made"), writers: set("give", "payload.setOne"), blanks: set("None"), current: "Realm",
		except: map[string]string{"Runtime.known": "a sample's"},
	}
	var wants, got []string
	for i, l := range strings.Split(string(src), "\n") {
		if strings.HasSuffix(strings.TrimSpace(l), "// want") {
			wants = append(wants, strconv.Itoa(i+1))
		}
	}
	found, used := checkBarriers(p, r)
	for _, u := range found {
		got = append(got, strconv.Itoa(p.fset.Position(u.pos).Line))
	}
	if !slices.Equal(got, wants) {
		t.Errorf("findings at lines %v, want %v", got, wants)
		for _, u := range found {
			t.Log(u.String(p))
		}
	}
	if !used["Runtime.known"] {
		t.Error("the exception is not needed")
	}
}

// TestViewsStayOnTheStack fails where package vm puts a string's text, read
// where it lies, to memory that outlives the function's variables, from which
// no collection finds the string (views.go); and for a rule nothing needs.
func TestViewsStayOnTheStack(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles package vm with -gcflags=-m and type-checks it, plain and with the JIT")
	}
	t.Parallel()
	used := map[string]bool{}
	for _, tags := range []string{"", "quickjs_jit"} {
		p, err := load(filepath.Join("..", "..", "vm"), tags)
		if err != nil {
			t.Fatal(err)
		}
		found, of := checkViews(p, vmViewRules())
		for _, f := range found {
			t.Error(f.String(p))
		}
		maps.Copy(used, of)
	}
	r := vmViewRules()
	for _, l := range []map[string]string{r.reads, r.carriers, r.kept} {
		for k := range l {
			if !used[k] {
				t.Errorf("the rules of views have %q, which nothing needs", k)
			}
		}
	}
}

// TestViewsSample holds the check to a package that has each way a view is
// kept, and beside each what is like it and in order.
func TestViewsSample(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("testdata", "views")
	p, err := load(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(dir, "sample.go"))
	if err != nil {
		t.Fatal(err)
	}
	var want, got []string
	for i, l := range strings.Split(string(src), "\n") {
		if strings.HasSuffix(strings.TrimRight(l, "\r"), "// want") {
			want = append(want, strconv.Itoa(i+1))
		}
	}
	found, _ := checkViews(p, viewRules{
		sources: set("Runtime.view"), carriers: map[string]string{"carrier": "its maker's"},
		reads: map[string]string{"Runtime.formats": "formats it", "slices.Clone": "copies it"},
	})
	for _, f := range found {
		if l := strconv.Itoa(p.fset.Position(f.pos).Line); !slices.Contains(got, l) {
			got = append(got, l)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings at lines %v, want %v", got, want)
		for _, f := range found {
			t.Log(f.String(p))
		}
	}
}

// TestInnerReferences fails for a reference made by arithmetic, or of an
// address, that innerFar does not list with how far into its object it may
// lead: the scan of the goroutine's stack takes half a word for a reference to
// a large object's first kilobytes alone (heap's largeHead), which every one
// but a function's must be in.
func TestInnerReferences(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the packages with -gcflags=-m and type-checks them")
	}
	t.Parallel()
	used := map[string]bool{}
	for _, c := range []struct{ dir, tags string }{
		{"internal/heap", ""}, {"internal/vm", ""}, {"internal/vm", "quickjs_jit"}, {"wasm/wasmjs", "quickjs_wasm"}, {"inspector", ""}, {".", ""},
	} {
		p, err := load(filepath.Join("..", "..", "..", filepath.FromSlash(c.dir)), c.tags)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range innerUnknown(p, used) {
			t.Errorf("%s: say in innerFar, as %q, where in its object it may lead", m.String(p), innerKey(p, m))
		}
		if c.dir != "internal/heap" {
			continue
		}
		// What lies past an object's header begins within largeHead.
		size := func(o types.Object) int64 {
			n, ok := constant.Int64Val(constant.ToInt(o.(*types.Const).Val()))
			if !ok {
				t.Fatalf("%s is no number", o.Name())
			}
			return n
		}
		most, headers := size(p.pkg.Scope().Lookup("largeHead")), 0
		for _, n := range p.pkg.Scope().Names() {
			if strings.HasSuffix(n, "HdrSize") {
				headers++
				if s := size(p.pkg.Scope().Lookup(n)); s >= most {
					t.Errorf("%s is %d bytes: a reference past it is not within largeHead, %d", n, s, most)
				}
			}
		}
		if headers < 5 {
			t.Errorf("%d constants are headers' sizes: the test looks for the wrong names", headers)
		}
	}
	for k := range innerFar {
		if !used[k] {
			t.Errorf("innerFar has %q, which nothing makes", k)
		}
	}
}

// TestRecordNumbers fails for a variable that has a record's number over a
// call that may collect: the scan of the goroutine's stack takes no number for
// a record, and a major collection gives the number of one it finds dead to
// the next. Whoever needs the record holds its Go side, whose address the scan
// knows, or a pin; a gcroot note says what else keeps it.
func TestRecordNumbers(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles package vm with -gcflags=-m and type-checks it, plain and with the JIT")
	}
	t.Parallel()
	for _, tags := range []string{"", "quickjs_jit"} {
		p, err := load(filepath.Join("..", "..", "vm"), tags)
		if err != nil {
			t.Fatal(err)
		}
		held, all := numbersHeld(p, vmRules())
		for _, h := range held {
			t.Error(h.String(p))
		}
		if all < 15 {
			t.Errorf("tags %q: %d variables have a record's number: the check looks for the wrong names", tags, all)
		}
	}
	p, err := load(filepath.Join("testdata", "numbers"), "")
	if err != nil {
		t.Fatal(err)
	}
	r := rules{refs: set("Value"), rooted: set("Runtime"), sinks: set("Runtime.collect"), words: true}
	var got []string
	held, _ := numbersHeld(p, r)
	for _, h := range held {
		got = append(got, h.fn+"."+h.name)
	}
	if want := []string{"heldField.id", "heldResult.n", "heldParam.id"}; !slices.Equal(got, want) {
		t.Errorf("of the sample's numbers, held over a collection: %v, want %v", got, want)
	}
}
