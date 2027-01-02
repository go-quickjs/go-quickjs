package main

import (
	"fmt"
	"go/ast"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
)

// heapCalls are the functions that package heap is given to call and that by the graph may
// come to a collection or to code of the host's, each with why it does not.
var heapCalls = map[string]string{
	"heap.OnTracedSweep":            "stays is the heap's own answer",
	"heap.LookAhead":                "mark is the heap's, or a list's own",
	"heap.OnBeforeMinor":            "the walks it gives are of the JIT's tables",
	"heap.TraceLast":                "as LookAhead",
	"heap.Stack":                    "the host's to call, of a root in a snapshot's list",
	"heap.Heap.RegisterWeakSweeper": "an object's finalizer puts a sequence's end into a queue (keepSeq)",
	"heap.Heap.VisitThrown":         "called of a runtime that is closed, where nothing is collected",
}

// TestWhatTheHeapCalls holds the functions that package heap is given to call to what the
// check takes for granted of its methods: that none but the rules' sinks comes to a
// collection, or to a script. The check has package heap by its names alone.
func TestWhatTheHeapCalls(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks the packages with the JIT")
	}
	t.Parallel()
	ofModule(t)
	p, err := loaded("quickjs_jit,quickjs_wasm", "internal/vm", around...)
	if err != nil {
		t.Fatal(err)
	}
	g, done := linked(p, vmRules())
	defer done()
	found := map[string]bool{}
	one := func(what string, f *fn) {
		if f.why == "" {
			return
		}
		if found[what] = true; heapCalls[what] == "" {
			t.Errorf("%s calls %s, which may collect or run a script: %s", what, f.name, path(f))
		}
	}
	see := func(what string, e ast.Expr) {
		for f := range g.valueOf(e).fns {
			one(what, f)
		}
	}
	methods := 0
	for _, f := range g.fns {
		if n := f.decl; n != nil && (strings.HasPrefix(n.Name.Name, "Trace") || n.Name.Name == "CountRecord") && g.farCalls(f) {
			methods++
			one(f.name, f)
		}
	}
	if methods < 50 {
		t.Errorf("%d methods that package heap calls by its interfaces, want 50 and more", methods)
	}
	for o, l := range g.flows {
		if v, ok := o.(*types.Var); ok && v.IsField() && v.Pkg().Name() == "heap" && !g.pkgs[v.Pkg()] {
			for _, e := range l {
				see("heap."+v.Name(), e)
			}
		}
	}
	for _, f := range g.fns {
		for _, c := range f.calls {
			o, ok := g.object(c.expr.Fun).(*types.Func)
			if !ok || o.Pkg() == nil || o.Pkg().Name() != "heap" || g.pkgs[o.Pkg()] {
				continue
			}
			for _, a := range c.expr.Args {
				if signature(p.info.Types[a].Type) != nil {
					see("heap."+recvOf(o)+o.Name(), a)
				}
			}
		}
	}
	for n := range heapCalls {
		if !found[n] && allCode(t) {
			t.Errorf("heapCalls has %s, which is given nothing that may collect", n)
		}
	}
}

func recvOf(o *types.Func) string {
	if r := o.Type().(*types.Signature).Recv(); r != nil {
		return typeName(r.Type()) + "."
	}
	return ""
}

// TestLostCalls holds the calls of which the graph does not know what they call to
// testdata/lost.txt, reading by reading: a way to call something that it does not see
// shows as a line there. It fails also for a reason in placed that nothing needs, and for
// a call that such a reason is given for and that is found to collect. A platform without the
// JIT's code has of the list with a tag some lines, and of that without it, and no other.
func TestLostCalls(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks the packages, plain and with the JIT")
	}
	t.Parallel()
	ofModule(t)
	src, err := os.ReadFile(filepath.Join("testdata", "lost.txt"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{}
	reading := ""
	for _, l := range strings.Split(strings.ReplaceAll(string(src), "\r", ""), "\n") {
		if name, ok := strings.CutPrefix(l, "== "); ok {
			reading = name
		} else if l != "" && !strings.HasPrefix(l, "#") {
			want[reading] = append(want[reading], l)
		}
	}
	all := allCode(t)
	same := func(got, want, besides []string) bool {
		return all && slices.Equal(got, want) || !all && !slices.ContainsFunc(got, func(l string) bool { return !slices.Contains(want, l) && !slices.Contains(besides, l) })
	}
	var mu sync.Mutex
	used := map[string]bool{}
	var readings, unset []string
	pads := false
	t.Run("readings", func(t *testing.T) {
		// Serial: what follows waits for it, and its own subtests are parallel.
		for _, c := range []struct {
			tags    string
			outside []string
		}{{"", nil}, {"", around}, {"quickjs_jit", nil}, {"quickjs_jit,quickjs_wasm", around}} {
			name := fmt.Sprintf("tags=%s outside=%v", c.tags, c.outside != nil)
			readings = append(readings, name)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				p, err := loaded(c.tags, "internal/vm", c.outside...)
				if err != nil {
					t.Fatal(err)
				}
				g, done := linked(p, vmRules())
				defer done()
				if got := g.lostCalls(); !same(got, want[name], want[fmt.Sprintf("tags= outside=%v", c.outside != nil)]) {
					t.Errorf("the calls of which it is not known what they call are not those of testdata/lost.txt, but:\n== %s\n%s", name, strings.Join(got, "\n"))
				}
				for _, q := range g.quietly {
					for _, f := range q.fns {
						if f.mayCollect() {
							t.Errorf("%s: what %s calls, for which placed has a reason, may be %s, which may collect: %s", p.fset.Position(q.c.expr.Pos()), q.c.in.name, f.name, path(f))
						}
					}
				}
				for n := range callsHosts {
					if c.outside != nil && hostsCalls(g, n) == 0 {
						t.Errorf("callsHosts has %q, which calls no function it has as a value", n)
					}
				}
				mu.Lock()
				defer mu.Unlock()
				for n := range g.used {
					used[n] = true
				}
				pads = pads || p.pads
				l, _ := g.unset()
				unset = append(unset, l...)
			})
		}
	})
	const nils, without = "in any of them", "in any of them, without the JIT's code"
	readings = append(readings, nils, without)
	sort.Strings(unset)
	if unset = slices.Compact(unset); !same(unset, want[nils], want[without]) {
		t.Errorf("the functions called that nothing in the build sets are not those of testdata/lost.txt, but:\n== %s\n%s", nils, strings.Join(unset, "\n"))
	}
	for n := range want {
		if !slices.Contains(readings, n) {
			t.Errorf("testdata/lost.txt has %q, which is none of the readings", n)
		}
	}
	if used["layoutPad"] && !pads {
		t.Error("a layout's pad is called in a build that is said to have none")
	}
	for n, why := range placed {
		if all && !used[n] && (n != "layoutPad" || pads) || len(why) < 8 {
			t.Errorf("placed has %q, which nothing needs, or without a reason", n)
		}
	}
}

// hostsCalls is how many calls of a function that it has as a value the function named n
// has, each of which may do anything and is of none of the engine's.
func hostsCalls(g *graph, n string) (calls int) {
	for _, f := range g.fns {
		if f.name != n {
			continue
		}
		for _, c := range f.calls {
			if strings.HasSuffix(c.sink, " of the host's") && len(c.to) == 0 {
				calls++
			}
		}
	}
	return calls
}
