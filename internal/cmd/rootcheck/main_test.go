package main

import (
	"fmt"
	"go/ast"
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

// loads has what the tests have read, for all of them: most ask about package vm, whose
// types take seconds to check, and nothing a rule does changes what was read. Each set of
// tags is built once, with all the packages that any test asks about, and each selection
// of these read once from that.
var loads struct {
	sync.Mutex
	builds map[string]func() (*compiled, error)
	of     map[string]func() (*pkgInfo, error)
	// vm is held while go compiles, without the JIT and with it: two go commands that need
	// the same package at once both compile it, and of these nearly all are the same.
	vm [2]sync.Mutex
}

// once is the function that l has for key, or make's, run no more than once.
func once[T any](l *map[string]func() (T, error), key string, make func() (T, error)) func() (T, error) {
	loads.Lock()
	defer loads.Unlock()
	f := (*l)[key]
	if f == nil {
		f = sync.OnceValues(make)
		if *l == nil {
			*l = map[string]func() (T, error){}
		}
		(*l)[key] = f
	}
	return f
}

// fromRoot is a directory named from the module's root.
func fromRoot(dir string) string { return filepath.Join("..", "..", "..", filepath.FromSlash(dir)) }

// built are package vm, the heap's and those around, built with tags.
func built(tags string) (*compiled, error) {
	return once(&loads.builds, tags, func() (*compiled, error) {
		var dirs []string
		for _, d := range slices.Concat([]string{"internal/vm", "internal/heap"}, around) {
			dirs = append(dirs, fromRoot(d))
		}
		vm := &loads.vm[0]
		if strings.Contains(tags, "quickjs_jit") {
			vm = &loads.vm[1]
		}
		vm.Lock()
		defer vm.Unlock()
		to := platform(tags)
		fmt.Println("read", to) // for TestEveryBuild
		return compile(to, dirs...)
	})()
}

// loaded is what loadAll gives of the package in dir and of those outside, each named from
// the module's root.
func loaded(tags, dir string, outside ...string) (*pkgInfo, error) {
	return once(&loads.of, fmt.Sprint(tags, "|", dir, outside), func() (*pkgInfo, error) {
		c, err := built(tags)
		if err != nil {
			return nil, err
		}
		dirs := make([]string, len(outside))
		for i, d := range outside {
			dirs[i] = fromRoot(d)
		}
		return c.read(nil, fromRoot(dir), dirs...)
	})()
}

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
	ofModule(t)
	for _, tags := range []string{"", "quickjs_jit"} {
		t.Run("tags="+tags, func(t *testing.T) {
			t.Parallel()
			p, err := loaded(tags, "internal/vm")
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
var around = []string{".", "stdlib", "wasm/wasmjs", "inspector", "cmd/qjs"}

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
	ofModule(t)
	for _, tags := range []string{"", "quickjs_jit,quickjs_wasm"} {
		t.Run("tags="+tags, func(t *testing.T) {
			t.Parallel()
			p, err := loaded(tags, "internal/vm", around...)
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

// TestNoEntryHoldsOffAScript fails for a function outside package vm that holds
// collections off, by its entry or itself, around what may run a script: the script may
// be a program, and leave more behind than there is memory. A call of an interface's
// method, or of fmt with a value of the host's, that never runs one says so on its
// line, with the reason (// noscript).
func TestNoEntryHoldsOffAScript(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the packages with -gcflags=-m and type-checks them")
	}
	t.Parallel()
	ofModule(t)
	for _, tags := range []string{"", "quickjs_jit,quickjs_wasm"} {
		t.Run("tags="+tags, func(t *testing.T) {
			t.Parallel()
			p, err := loaded(tags, "internal/vm", around...)
			if err != nil {
				t.Fatal(err)
			}
			offs, noted := heldOff(p, vmRules())
			for f, l := range offs {
				t.Errorf("%s holds collections off around %q", f, l)
			}
			for at, why := range p.noScript {
				if !noted[at] || len(why) < 8 {
					t.Errorf("%s: a noscript note where none is needed, or without a reason", at)
				}
			}
		})
	}
}

// TestHeldOffSample holds heldOff to the sample's lines that say off.
func TestHeldOffSample(t *testing.T) {
	t.Parallel()
	p, err := loadAll(filepath.Join("testdata", "sample"), "", filepath.Join("testdata", "outside"))
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join("testdata", "outside", "outside.go"))
	if err != nil {
		t.Fatal(err)
	}
	wants, got := map[string]bool{}, map[string]bool{}
	for i, l := range strings.Split(string(src), "\n") {
		if strings.HasSuffix(strings.TrimSpace(l), "// off") {
			wants["outside/outside.go:"+strconv.Itoa(i+1)] = true
		}
	}
	offs, noted := heldOff(p, rules{refs: set("Value", "Object"), rooted: set("Runtime"), pins: set("Runtime.hold"), sinks: set("Runtime.collect")})
	for _, l := range offs {
		for _, at := range l {
			got[strings.Join(strings.Split(at, ":")[:2], ":")] = true
		}
	}
	if len(wants) != 8 || !maps.Equal(got, wants) {
		t.Errorf("found %v, want %v", got, wants)
	}
	if len(p.noScript) != 3 || len(noted) != 2 {
		t.Errorf("of the notes %v the lines %v need one, want two of three", p.noScript, noted)
	}
}

// TestNothingHeldWhereNoStackIsRead fails for a reference that a function has in a
// variable alone over a collection that comes where no frame runs, whose stack is not
// read: what is there needs a root, as what lies in Go's memory does everywhere. It asks
// after each public entry, those too that hold collections off.
func TestNothingHeldWhereNoStackIsRead(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the packages with -gcflags=-m and type-checks them")
	}
	t.Parallel()
	ofModule(t)
	for _, tags := range []string{"", "quickjs_jit,quickjs_wasm"} {
		t.Run("tags="+tags, func(t *testing.T) {
			t.Parallel()
			p, err := loaded(tags, "internal/vm", around...)
			if err != nil {
				t.Fatal(err)
			}
			framed, err := framedCalls(p)
			if err != nil {
				t.Fatal(err)
			}
			found := map[string]bool{}
			for _, u := range overUnread(p, vmRules(), framed) {
				found[u.name] = true
				if keptUnread[u.name] == "" {
					t.Error(u)
				}
			}
			for name := range keptUnread {
				if tags != "" && !found[name] && allCode(t) {
					t.Errorf("%s is said to be kept, and is held over nothing", name)
				}
			}
			// The rule sees: without the calls that make a frame, it finds many.
			if n := len(overUnread(p, vmRules(), nil)); n < 50 {
				t.Errorf("%d variables held over calls of functions", n)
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
	ofModule(t)
	p, err := loaded("quickjs_jit,quickjs_wasm", "internal/vm", around...)
	if err != nil {
		t.Fatal(err)
	}
	framed, err := framedCalls(p)
	if err != nil {
		t.Fatal(err)
	}
	r := vmRules()
	g, done := linked(p, r)
	defer done()
	have, all := map[string]bool{}, allCode(t)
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
	for _, m := range []map[string]bool{r.pins, r.closes, r.lists, r.cut, r.safe, r.through, r.sinks, framed, hostCode, vmBare()} {
		for n := range m {
			if strings.HasPrefix(n, "Heap.") || strings.HasPrefix(n, "heap.") || strings.HasPrefix(n, "Handle.") || strings.HasPrefix(n, "Value.") || n == "Grow" {
				continue // the heap's, and the standard library's
			}
			if !have[n] && all {
				t.Errorf("no function %s", n)
			}
		}
	}
	// Those of storage are the heap's for the most part, whose names are asked for too.
	s := vmStorageRules()
	for _, n := range slices.Concat(slices.Collect(maps.Keys(s.sources)), slices.Collect(maps.Keys(s.replaces)), slices.Collect(maps.Keys(s.sets)),
		slices.Collect(maps.Keys(s.same)), slices.Collect(maps.Keys(s.names)), slices.Collect(maps.Keys(s.script))) {
		if !have[n] && !isMember(p.pkg, n) {
			t.Errorf("no function or field %s", n)
		}
	}
}

// isMember reports whether name, Type.member or Type.member of package heap after its name,
// is a method's or a field's.
func isMember(pkg *types.Package, name string) bool {
	l := strings.Split(name, ".")
	for _, in := range append(pkg.Imports(), pkg) {
		if len(l) == 3 && in.Name() != l[0] {
			continue
		}
		if o := in.Scope().Lookup(l[max(len(l)-2, 0)]); o != nil && len(l) > 1 {
			if m, _, _ := types.LookupFieldOrMethod(o.Type(), true, in, l[len(l)-1]); m != nil {
				return true
			}
		}
	}
	return false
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
					pins: set("Runtime.hold", "Runtime.holdOne"), sinks: set("Runtime.collect"), words: words,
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
// mended by the barrier; a write that needs none stands among the rules'
// exceptions with its reason (vmBarrierRules), a list that only shrinks: an
// exception nothing needs fails too.
func TestEveryPayloadWriteTellsABarrier(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the packages with -gcflags=-m and type-checks them")
	}
	t.Parallel()
	ofModule(t)
	const most = 50 // exceptions
	r := vmBarrierRules()
	if n := len(r.except); n > most {
		t.Errorf("%d writes are excepted, want at most %d: tell the barrier instead", n, most)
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
				p, err := loaded(c.tags, c.dir)
				if err != nil {
					t.Fatal(err)
				}
				found, need := checkBarriers(p, r)
				for _, u := range found {
					t.Error(u.String(p))
				}
				if c.dir == "internal/vm" {
					for f, fields := range r.shares {
						for _, name := range fields {
							if !r.makers[f] || !givesField(p, f, name) {
								t.Errorf("no maker %s gives something with a field %s", f, name)
							}
						}
					}
				}
				mu.Lock()
				defer mu.Unlock()
				for f := range need {
					used[f] = true
				}
			})
		}
	})
	all := allCode(t)
	for f, why := range r.except {
		if all && !used[f] {
			t.Errorf("%s needs no exception (%s)", f, why)
		}
	}
}

// givesField reports whether p has a function name whose result is a pointer to a
// struct with the field.
func givesField(p *pkgInfo, name, field string) bool {
	for _, o := range p.info.Defs {
		f, ok := o.(*types.Func)
		if !ok || f.Name() != name || f.Type().(*types.Signature).Results().Len() == 0 {
			continue
		}
		if t, ok := f.Type().(*types.Signature).Results().At(0).Type().Underlying().(*types.Pointer); ok {
			if st, ok := t.Elem().Underlying().(*types.Struct); ok {
				for i := range st.NumFields() {
					if st.Field(i).Name() == field {
						return true
					}
				}
			}
		}
	}
	return false
}

// TestEveryNameTheJITKeepsIsTold fails where package vm gives what the JIT keeps --
// code, what a function learned, a pool, a site's cache, call feedback -- the name of
// something a collection may free, and tells nobody (names.go); where the JIT keeps a
// type with names, or its state a table, of which the rule or no collection knows; and
// where a call that tells could be left out with the rule none the wiser.
func TestEveryNameTheJITKeepsIsTold(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles package vm with -gcflags=-m and type-checks it, plain and with the JIT")
	}
	t.Parallel()
	ofModule(t)
	const most = 37 // exceptions
	r := vmNameRules()
	if n := len(r.except); n > most {
		t.Errorf("%d writes are excepted, want at most %d: tell of the name instead", n, most)
	}
	used, blind := map[string]bool{}, map[string]string{}
	var mu sync.Mutex
	t.Run("packages", func(t *testing.T) {
		// Serial: what its subtests, which are parallel, used is looked at after it.
		for _, tags := range []string{"", "quickjs_jit"} {
			t.Run("tags="+tags, func(t *testing.T) {
				t.Parallel()
				p, err := loaded(tags, "internal/vm")
				if err != nil {
					t.Fatal(err)
				}
				found, need := checkNames(p, r)
				for _, u := range found {
					t.Error(nameLine(p, u))
				}
				if tags != "" {
					unknown, unread := nameTypes(p, r)
					for _, l := range unknown {
						t.Errorf("the rule does not know the type %s: put it into nameHolders, or nameElse with the reason", l)
					}
					for _, l := range namesUnasked(p, nameAsked) {
						t.Error(l)
					}
					for _, l := range unread {
						t.Errorf("jitState's %s: no collection reads it, and nameState does not say why, or says so in vain", l)
					}
				}
				all, twice := namesUntold(p, r)
				t.Logf("%d calls tell; left out, each but %d has the rule name a write", all, len(twice))
				if all < 15 {
					t.Errorf("only %d calls tell", all)
				}
				mu.Lock()
				defer mu.Unlock()
				for f := range need {
					used[f] = true
				}
				for l, at := range twice {
					blind[l] = at
				}
			})
		}
	})
	all := allCode(t)
	for f, why := range r.except {
		if all && !used[f] {
			t.Errorf("%s needs no exception (%s)", f, why)
		}
	}
	for l, at := range blind {
		if nameTwice[l] == "" {
			t.Errorf("%s: %s: the rule finds nothing without this call: it tells of a write the rule does not see", at, l)
		}
	}
	for l := range nameTwice {
		if all && blind[l] == "" {
			t.Errorf("%s: the rule needs it, and nameTwice says that it does not", l)
		}
	}
}

// TestNamesSample holds the rule to a package that has each kind of write that
// somebody is to be told of, and beside each what is like it and in order.
func TestNamesSample(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("testdata", "names")
	p, err := load(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(dir, "names.go"))
	if err != nil {
		t.Fatal(err)
	}
	r := barrierRules{
		rules:    rules{refs: set("Object"), sinks: set("Runtime.collect")},
		things:   set("shape", "ObjectPool"),
		tellers:  set("jitLearned.took", "jitYoung.pool", "jitState.filled", "siteAt"),
		lists:    set("jitState.fill"),
		keeps:    set("slices.Clone", "slices.Delete", "live"),
		certain:  set("r.jit != nil"),
		barriers: map[string]bool{}, roots: set("Runtime", "jitState"), makers: map[string]bool{}, blanks: map[string]bool{},
		writers: set("addShape"), except: map[string]string{"Runtime.swept, call: o": "a sample's"},
	}
	var wants, got []string
	for i, l := range strings.Split(string(src), "\n") {
		if strings.HasSuffix(strings.TrimSpace(l), "// want") {
			wants = append(wants, strconv.Itoa(i+1))
		}
	}
	k := nameKinds{
		holders: set("jitLearned", "call", "site", "ObjectPool", "source"), numbers: set("ObjectPool.Refs", "ObjectPool.Source"),
		from: []string{"jitLearned"}, state: map[string]string{"compared": "a sample's"},
	}
	found, used := k.check(p, r)
	for _, u := range found {
		got = append(got, strconv.Itoa(p.fset.Position(u.pos).Line))
	}
	if !slices.Equal(got, wants) {
		t.Errorf("findings at lines %v, want %v", got, wants)
		for _, u := range found {
			t.Log(nameLine(p, u))
		}
	}
	if !used["Runtime.swept, call: o"] {
		t.Error("the exception is not needed")
	}
	unknown, unread := k.types(p, r)
	if want := []string{"other, of jitLearned's other"}; !slices.Equal(unknown, want) {
		t.Errorf("types unknown: %q, want %q", unknown, want)
	}
	if want := []string{"forgot"}; !slices.Equal(unread, want) {
		t.Errorf("fields that no collection reads: %q, want %q", unread, want)
	}
	asked := namesUnasked(p, map[string]map[string]bool{"key.atom": set("Runtime.keyNow", "Runtime.keyNever")})
	if want := []string{"nameAsked has Runtime.keyNever for key.atom, which is not used there", `names.go:164: key.atom, a name's number that keeps nothing, is used in "Runtime.keyUnasked"`}; !slices.Equal(asked, want) {
		t.Errorf("numbers used without asking: %q, want %q", asked, want)
	}
	if _, blind := k.untold(p, r); len(blind) != 1 || blind["Runtime.twice, l.took"] == "" {
		t.Errorf("calls the rule can do without: %v, want Runtime.twice's", blind)
	}
}

// TestNativeCodesPools holds the functions that emit native code to nativePools, which
// says of each store to a pool whether it takes or gives, and how the collector has what
// is given: the rule of names sees none of it.
func TestNativeCodesPools(t *testing.T) {
	t.Parallel()
	internal := filepath.Join("..", "..")
	got, err := poolStores(filepath.Join(internal, "jit", "mir"), filepath.Join(internal, "vm", "internal", "regexpgen"),
		filepath.Join(internal, "vm", "internal", "stringgen"), filepath.Join(internal, "vm", "internal", "nativegen"),
		filepath.Join(internal, "vm", "internal", "baselinegen"))
	if err != nil {
		t.Fatal(err)
	}
	for f, n := range got {
		if p := nativePools[f]; p.stores != n {
			t.Errorf("%s emits %d stores to a pool, and nativePools says %d: does it take or give? What is given back the collector has to be told of", f, n, p.stores)
		}
	}
	for f := range nativePools {
		if got[f] == 0 {
			t.Errorf("%s emits no store to a pool any more", f)
		}
	}
}

// TestSharedFunctions holds what the functions of a template share to its
// rules: written by no function but those that vmShareRules names, and its
// address told one function from another by, compared or a map's key, by none.
func TestSharedFunctions(t *testing.T) {
	t.Parallel()
	ofModule(t)
	r, used := vmShareRules(), map[string]bool{}
	var mu sync.Mutex
	t.Run("vm", func(t *testing.T) {
		t.Parallel()
		for _, tags := range []string{"", "quickjs_jit"} {
			t.Run("tags="+tags, func(t *testing.T) {
				t.Parallel()
				p, err := loaded(tags, "internal/vm")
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
		if !allCode(t) {
			return
		}
		for _, m := range []map[string]string{r.writes, r.compares} {
			for f, why := range m {
				if !used[f] {
					t.Errorf("%s needs no exception (%s)", f, why)
				}
			}
		}
	})
}

// A layout is kept for other objects only if objects share it: whatever keeps one asks
// first (sharedLayout), and each field that keeps one otherwise is known, with the
// reason, and met.
func TestKeptLayoutsAreAskedOf(t *testing.T) {
	t.Parallel()
	ofModule(t)
	r, used := vmLayoutRules(), map[string]bool{}
	var mu sync.Mutex
	t.Run("vm", func(t *testing.T) {
		t.Parallel()
		for _, tags := range []string{"", "quickjs_jit"} {
			t.Run("tags="+tags, func(t *testing.T) {
				t.Parallel()
				p, err := loaded(tags, "internal/vm")
				if err != nil {
					t.Fatal(err)
				}
				found, need := checkLayouts(p, r)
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
		if !allCode(t) {
			return
		}
		for f, why := range r.fields {
			if !used[f] {
				t.Errorf("%s needs no entry (%s)", f, why)
			}
		}
		for f := range r.asks {
			if !used[f] {
				t.Errorf("nobody asks %s", f)
			}
		}
	})
}

// TestSharedLayoutsAreLookedAt: what the rule says of a field without a look at what it
// holds, that objects share it, a heap that checks itself asks (package vm's
// askShared, by the name the rule has for it), or it says here why that cannot be.
func TestSharedLayoutsAreLookedAt(t *testing.T) {
	t.Parallel()
	ofModule(t)
	never := map[string]string{
		"PropertyAdd.Next": "a compile's own, which no look comes by; its code has the number",
		"jsonParser.root":  "a parse's own, which no look comes by; what it leads to is asked of in the hints",
		"pendingRoot.root": "in the site's cache before the look, which empties the list",
	}
	besides := map[string]string{
		"arrayRoom.shapeID": "written of a layout asked for there",
		"initCache.to":      "written by native code, which the rule does not read",
		"propCache.shape":   "the layout an addition begins at, or a literal's root",
	}
	asked := map[string]bool{}
	for _, tags := range []string{"", "quickjs_jit"} {
		p, err := loaded(tags, "internal/vm")
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range p.files {
			ast.Inspect(f, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "askShared" {
						name, ok := call.Args[0].(*ast.BasicLit)
						if !ok {
							t.Errorf("%s: askShared of no name written there", p.at(call.Pos()))
							return true
						}
						asked[strings.Trim(name.Value, `"`)] = true
					}
				}
				return true
			})
		}
	}
	fields, all := vmLayoutRules().fields, allCode(t)
	for f, why := range fields {
		shared := strings.HasPrefix(why, "shared")
		if all && shared && !asked[f] && never[f] == "" {
			t.Errorf("no look of the heap asks of %s, which is %s", f, why)
		}
		if asked[f] && !shared && besides[f] == "" {
			t.Errorf("a look asks of %s, which is %s", f, why)
		}
	}
	for f := range asked {
		if fields[f] == "" && besides[f] == "" {
			t.Errorf("a look asks of %s, which the rule does not know", f)
		}
	}
	for f := range never {
		if asked[f] || !strings.HasPrefix(fields[f], "shared") {
			t.Errorf("%s needs no entry", f)
		}
	}
	for f := range besides {
		if all && !asked[f] || strings.HasPrefix(fields[f], "shared") {
			t.Errorf("%s needs no entry", f)
		}
	}
}

// TestLayoutsSample holds the check to a package that keeps layouts in each way the
// rule knows, and beside each what is like it and in order.
func TestLayoutsSample(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("testdata", "layouts")
	p, err := load(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(dir, "layouts.go"))
	if err != nil {
		t.Fatal(err)
	}
	r := vmLayoutRules()
	r.asks = set("sharedLayout")
	r.fields = map[string]string{"cache.seen": "compared", "cache.next": "shared: a sample's", "object.layout": "an object's own"}
	var wants, got []string
	for i, l := range strings.Split(string(src), "\n") {
		if strings.HasSuffix(strings.TrimSpace(l), "// want") {
			wants = append(wants, strconv.Itoa(i+1))
		}
	}
	found, used := checkLayouts(p, r)
	for _, f := range found {
		got = append(got, strconv.Itoa(p.fset.Position(f.pos).Line))
	}
	if !slices.Equal(got, wants) {
		t.Errorf("findings at lines %v, want %v", got, wants)
		for _, f := range found {
			t.Log(f.String(p))
		}
	}
	for _, f := range []string{"cache.seen", "cache.next", "object.layout", "sharedLayout"} {
		if !used[f] {
			t.Errorf("%s was not met", f)
		}
	}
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
		writes: map[string]string{"plan": "a sample's"}, compares: map[string]string{"known": "a sample's"},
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
	for _, f := range []string{"plan", "known"} {
		if !used[f] {
			t.Errorf("the exception %s is not needed", f)
		}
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
		swept: set("site"), roots: set("Runtime"), passed: set("Realm"), newRoots: set("newRoots.add"), parts: set("Realm.finds"),
		makers: set("made", "handed", "copied"),
		shares: map[string][]string{"handed": {"keys", "index"}, "copied": {"index"}}, writers: set("give", "payload.setOne"), blanks: set("None"), current: "Realm",
		except: map[string]string{"Runtime.known, payload.TracePayload: one": "a sample's"},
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
	if !used["Runtime.known, payload.TracePayload: one"] {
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
	ofModule(t)
	used := map[string]bool{}
	for _, tags := range []string{"", "quickjs_jit"} {
		p, err := loaded(tags, "internal/vm")
		if err != nil {
			t.Fatal(err)
		}
		found, of := checkViews(p, vmViewRules())
		for _, f := range found {
			t.Error(f.String(p))
		}
		maps.Copy(used, of)
	}
	r, all := vmViewRules(), allCode(t)
	for _, l := range []map[string]string{r.reads, r.carriers, r.kept} {
		for k := range l {
			if all && !used[k] {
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

// TestStorageIsReadAfresh fails where package vm, or one around it, uses a slice or a pointer
// into an object's elements or properties, or a map's entries, after a call that may run a
// script or give the object other storage (elems.go), and for an exported function that gives
// such a slice. What is in order all the same says why on the line of the call
// (// elems: reason); a note that nothing needs fails.
func TestStorageIsReadAfresh(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the packages with -gcflags=-m and type-checks them, plain and with the JIT")
	}
	t.Parallel()
	ofModule(t)
	for _, c := range []struct {
		tags    string
		outside []string
	}{{"", nil}, {"quickjs_jit", nil}, {"", around}, {"quickjs_jit,quickjs_wasm", around}} {
		t.Run(fmt.Sprintf("tags=%s/outside=%v", c.tags, c.outside != nil), func(t *testing.T) {
			t.Parallel()
			p, err := loaded(c.tags, "internal/vm", c.outside...)
			if err != nil {
				t.Fatal(err)
			}
			found, noted, sc := checkStorage(p, vmStorageRules())
			for _, f := range found {
				t.Error(f.String(sc))
			}
			// What a debugger was sent may be code to run, and so may what comes after a check.
			for _, f := range sc.fns {
				if n := f.name; (n == "Runtime.DebugDrain" || n == "Runtime.checkedSafepoint" || n == "Runtime.callSafepoint") && !sc.does[f].script {
					t.Errorf("%s is taken for one that runs no script", n)
				}
			}
			// A way to read elements that the check does not know leaves it with fewer.
			reads := sc.reads()
			t.Logf("calls that give elements, by package: %v", reads)
			least := 150 // some fewer than there are
			if jit, ok := p.pkg.Scope().Lookup("jitBuilt").(*types.Const); !ok {
				t.Error("package vm does not say whether the JIT is built")
			} else if constant.BoolVal(jit.Val()) {
				least = 200 // not on 386, whatever the tags
			}
			if n := reads["vm"]; n < least {
				t.Errorf("package vm has %d calls that give elements, want %d at least: there is a way to read them that the check does not see", n, least)
			}
			for at, why := range p.inStorage {
				if !noted[at] || len(why) < 8 {
					t.Errorf("%s: an elems note where none is needed, or without a reason", at)
				}
			}
		})
	}
}

// TestStoresAreTold fails where package vm, or one around it, writes what may be a reference
// into an object's elements or properties, or a map's entries, by a slice or a pointer into
// them, and the collector is not told before a collection may come: in the function itself,
// or in one that it gives the slice to (stores.go). What is in order all the same says why on
// the line of the write or the call (// store: reason); a note that nothing needs fails.
func TestStoresAreTold(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the packages with -gcflags=-m and type-checks them, plain and with the JIT")
	}
	t.Parallel()
	ofModule(t)
	for _, c := range []struct {
		tags    string
		outside []string
	}{{"", nil}, {"quickjs_jit", nil}, {"", around}, {"quickjs_jit,quickjs_wasm", around}} {
		t.Run(fmt.Sprintf("tags=%s/outside=%v", c.tags, c.outside != nil), func(t *testing.T) {
			t.Parallel()
			p, err := loaded(c.tags, "internal/vm", c.outside...)
			if err != nil {
				t.Fatal(err)
			}
			_, _, sc := checkStorage(p, vmStorageRules())
			found, noted, k := checkStores(p, sc, vmStoreRules())
			for _, f := range found {
				t.Error(f.String(p))
			}
			for n := range k.unknown {
				t.Errorf("%s is given a slice of storage, and the rule does not say whether it writes into it", n)
			}
			t.Logf("writes into storage by a slice: %d", k.seen)
			if k.seen < 30 { // some fewer than there are
				t.Errorf("%d writes into storage by a slice, want 30 at least: there is a way to write that the check does not see", k.seen)
			}
			for at, why := range p.inStores {
				if !noted[at] || len(why) < 8 {
					t.Errorf("%s: a store note where none is needed, or without a reason", at)
				}
			}
		})
	}
}

// storesPlanted is put at the end of a file of package vm's: each way a storage is written to
// with nobody told, or too late, and beside each what is like it and in order.
const storesPlanted = `
func zzSorted(r *Runtime, o Object, cmp Value) error {
	out, err := r.NewArray(nil)
	if err != nil {
		return err
	}
	_ = r.sortValues(r.objElems(o), cmp)   // want
	_ = r.sortValues(r.objElems(out), cmp) // want
	vs := slices.Clone(r.objElems(o))
	if err := r.sortValues(vs, cmp); err != nil {
		return err
	}
	copy(r.objElems(o), vs)
	r.heap.StoreElemRange(r.heap.ObjElemsStore(heap.Ref(o)), 0, uint32(len(vs)))
	return nil
}

func zzSortedAndTold(r *Runtime, o Object, cmp Value) {
	_ = r.sortValues(r.objElems(o), cmp) // want
	r.heap.StoreElemRange(r.heap.ObjElemsStore(heap.Ref(o)), 0, 9)
}

func zzPut(e []Value, v Value) { e[0] = v }

func zzPutBy(e []Value, v Value) { zzPut(e[1:], v) }

func zzPuts(r *Runtime, o Object, v Value) {
	zzPutBy(r.objElems(o), v) // want
	_ = r.DrainJobs()
	zzPutBy(r.objElems(o), v)
	r.heap.ElementBarrierRef(r.heap.ObjElemsStore(heap.Ref(o)), 1)
	zzPutBy(r.objElems(o), Undefined)
	if v.isImm() {
		r.objElems(o)[2] = v
	}
}

func zzLate(r *Runtime, o Object, v Value) {
	r.objElems(o)[0] = v // want
	_ = r.DrainJobs()
	r.heap.ElementBarrierRef(r.heap.ObjElemsStore(heap.Ref(o)), 0)
}

func zzTurns(r *Runtime, o Object, vs []Value) {
	for i, v := range vs {
		_ = r.DrainJobs()
		r.objVals(o)[i] = v // want
	}
	r.heap.ObjectBarrier(heap.Ref(o))
}

func zzMarks(r *Runtime, o Object, v Value, known bool) {
	mark, other := Undefined, Undefined
	if known {
		mark, other = deletedKey, v
	}
	r.objElems(o)[0] = mark
	r.objElems(o)[1] = other // want
}

func zzWhere(r *Runtime, o Object, v Value, known bool) {
	r.objElems(o)[0] = v // want
	if known {
		r.heap.ElementBarrierRef(r.heap.ObjElemsStore(heap.Ref(o)), 0)
	}
}

func zzMoved(r *Runtime, o Object) {
	slices.Reverse(r.objElems(o)) // want
	e := r.objElems(o)
	copy(e, e[1:]) // want
}

func zzFromPointer(r *Runtime, o Object, v Value) {
	p := &r.objElems(o)[0]
	*p = v // want
}

func zzNew(r *Runtime, vs []Value) Object {
	o, err := r.NewArray(nil)
	if err != nil {
		return 0
	}
	copy(r.objElems(o), vs)
	_ = r.DrainJobs()
	copy(r.objElems(o), vs) // want
	return o
}
`

// TestStoresPlantedInVM holds the check to what it finds in package vm itself.
func TestStoresPlantedInVM(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles package vm with -gcflags=-m and type-checks it")
	}
	t.Parallel()
	ofModule(t)
	p, want := plantedIn(t, "iterate.go", storesPlanted)
	_, _, sc := checkStorage(p, vmStorageRules())
	found, _, _ := checkStores(p, sc, vmStoreRules())
	var got []string
	for _, f := range found {
		got = append(got, p.at(f.pos))
	}
	if len(want) != 12 || !slices.Equal(got, want) {
		t.Errorf("findings at %v, want %v", got, want)
		for _, f := range found {
			t.Log(f.String(p))
		}
	}
}

// plantedIn is package vm with the JIT and with planted at the end of its file name, and the
// lines there that end in want.
func plantedIn(t *testing.T, name, planted string) (p *pkgInfo, want []string) {
	t.Helper()
	c, err := built("quickjs_jit")
	if err != nil {
		t.Fatal(err)
	}
	whole, err := loaded("quickjs_jit", "internal/vm")
	if err != nil {
		t.Fatal(err)
	}
	file := ""
	for _, f := range whole.files {
		if n := whole.fset.Position(f.Pos()).Filename; filepath.Base(n) == name {
			file = n
		}
	}
	src, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	src = append(src, planted...)
	if p, err = c.read(map[string][]byte{file: src}, fromRoot("internal/vm")); err != nil {
		t.Fatal(err)
	}
	for i, l := range strings.Split(string(src), "\n") {
		if strings.HasSuffix(strings.TrimSpace(l), "// want") {
			want = append(want, fmt.Sprintf("%s:%d", name, i+1))
		}
	}
	return p, want
}

// storagePlanted is put at the end of a file of package vm's: an object's elements as the
// words of a slice, used after a script; words that a function of no name known gives, so
// used; and a slice made of an address that nothing is known of.
const storagePlanted = `
func zzWords(r *Runtime, h *heap.ObjectHeader) Value {
	w := r.refs.ElemsWords(h)
	e := *(*[]Value)(unsafe.Pointer(&w))
	_ = r.DrainJobs()
	return e[0] // want
}

func zzGiven(r *Runtime, give func() heap.SliceWords) Value {
	w := give()
	_ = r.DrainJobs()
	return (*(*[]Value)(unsafe.Pointer(&w)))[0] // want
}

func zzUnknown(at unsafe.Pointer) []Value {
	return *(*[]Value)(at) // want
}

func zzInOrder(r *Runtime, h *heap.ObjectHeader) Value {
	_ = r.DrainJobs()
	w := r.refs.ElemsWords(h)
	return (*(*[]Value)(unsafe.Pointer(&w)))[0]
}
`

// TestStoragePlantedInVM holds the check to what it finds in package vm itself.
func TestStoragePlantedInVM(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles package vm with -gcflags=-m and type-checks it")
	}
	t.Parallel()
	ofModule(t)
	p, want := plantedIn(t, "heap_ops.go", storagePlanted)
	var got []string
	found, _, sc := checkStorage(p, vmStorageRules())
	for _, f := range found {
		got = append(got, sc.at(f.pos))
	}
	if len(want) != 3 || !slices.Equal(got, want) {
		t.Errorf("findings at %v, want %v", got, want)
		for _, f := range found {
			t.Log(f.String(sc))
		}
	}
}

// TestStorageSample holds the check to a package that has each way a slice of storage is
// used too late, and to one that uses it, and beside each what is like it and in order.
func TestStorageSample(t *testing.T) {
	t.Parallel()
	r := storageRules{
		sources:  map[string]uint64{"Runtime.elems": inElems, "Runtime.words": inElems, "Runtime.slot": inProps},
		replaces: map[string]uint64{"Runtime.grow": inElems, "Runtime.growFields": inProps},
		makes:    set("alloc"), script: set("Runtime.run"),
	}
	dir := filepath.Join("testdata", "elems")
	host := filepath.Join(dir, "host")
	for _, c := range []struct {
		file    string
		outside []string
	}{{filepath.Join(dir, "elems.go"), nil}, {filepath.Join(host, "host.go"), []string{host}}} {
		p, err := loadAll(dir, "", c.outside...)
		if err != nil {
			t.Fatal(err)
		}
		src, err := os.ReadFile(c.file)
		if err != nil {
			t.Fatal(err)
		}
		var want, got []int
		for i, l := range strings.Split(string(src), "\n") {
			if strings.HasSuffix(strings.TrimSpace(l), "// want") {
				want = append(want, i+1)
			}
		}
		found, noted, sc := checkStorage(p, r)
		for _, f := range found {
			if l := p.fset.Position(f.pos).Line; !slices.Contains(got, l) {
				got = append(got, l)
			}
		}
		if len(want) == 0 || !slices.Equal(got, want) {
			t.Errorf("%s: findings at lines %v, want %v", c.file, got, want)
			for _, f := range found {
				t.Log(f.String(sc))
			}
		}
		if len(p.inStorage) != 2 || len(noted) != 1 {
			t.Errorf("of the notes %v the lines %v need one, want one of two", p.inStorage, noted)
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
	ofModule(t)
	used := map[string]bool{}
	for _, c := range []struct{ dir, tags string }{
		{"internal/heap", ""}, {"internal/vm", ""}, {"internal/vm", "quickjs_jit"}, {"wasm/wasmjs", "quickjs_wasm"}, {"inspector", ""}, {".", ""},
	} {
		p, err := loaded(c.tags, c.dir)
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
	ofModule(t)
	for _, tags := range []string{"", "quickjs_jit"} {
		p, err := loaded(tags, "internal/vm")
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

// TestParserReachesNoCollection holds that no call of JSON.parse's parser may come to
// a collection: it keeps what it makes in Go's memory with no root until the text's
// end (jsonParser). The walk for a reviver, which is a script, does come to one.
func TestParserReachesNoCollection(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles package vm with -gcflags=-m and type-checks it")
	}
	t.Parallel()
	ofModule(t)
	p, err := loaded("", "internal/vm")
	if err != nil {
		t.Fatal(err)
	}
	g, done := linked(p, vmRules())
	defer done()
	collects := map[string]bool{"parseJSONOf": false, "Runtime.parseJSON": false, "jsonParser.parseText": false, "Runtime.reviveJSONAt": true}
	for _, f := range g.fns {
		want, ok := collects[f.name]
		if !ok {
			continue
		}
		delete(collects, f.name)
		if got := f.why != ""; got != want {
			t.Errorf("%s may collect: %v, want %v: %s", f.name, got, want, path(f))
		}
	}
	for name := range collects {
		t.Errorf("there is no function %s", name)
	}
}

// TestNobodyWritesIntoWhatItIsGiven fails for each built-in that writes into its
// arguments, the packages' that use package vm too, and for each function that writes
// into a list the collector reads as it grows (args.go).
func TestNobodyWritesIntoWhatItIsGiven(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks package vm and those that use it")
	}
	t.Parallel()
	ofModule(t)
	for _, tags := range []string{"", "quickjs_jit,quickjs_wasm"} {
		t.Run("tags="+tags, func(t *testing.T) {
			t.Parallel()
			p, err := loaded(tags, "internal/vm", around...)
			if err != nil {
				t.Fatal(err)
			}
			c := newArgChecker(p)
			found, all := c.checkArgs("NativeFunc")
			if all < 500 {
				t.Errorf("found %d built-ins", all)
			}
			gathered, give := c.checkGathered("heldList.values")
			if give < 5 {
				t.Errorf("found %d functions that give a list that grows", give)
			}
			for _, w := range append(found, gathered...) {
				t.Error(w.String(p))
			}
		})
	}
}

// TestArgsSample holds what the two find to the lines of testdata/args that say so.
func TestArgsSample(t *testing.T) {
	t.Parallel()
	p, err := loadAll(filepath.Join("testdata", "args"), "")
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join("testdata", "args", "sample.go"))
	if err != nil {
		t.Fatal(err)
	}
	var wants, got []string
	for i, l := range strings.Split(string(src), "\n") {
		if strings.HasSuffix(strings.TrimSpace(l), "// want") {
			wants = append(wants, "sample.go:"+strconv.Itoa(i+1))
		}
	}
	c := newArgChecker(p)
	args, _ := c.checkArgs("NativeFunc")
	gathered, _ := c.checkGathered("list.values")
	for _, w := range append(args, gathered...) {
		got = append(got, strings.Join(strings.Split(w.String(p), ":")[:2], ":"))
	}
	if !slices.Equal(got, wants) {
		t.Errorf("found %q\nwant %q", got, wants)
	}
}
