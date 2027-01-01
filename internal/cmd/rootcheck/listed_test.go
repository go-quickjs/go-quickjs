package main

import (
	"go/ast"
	"go/token"
	"maps"
	"slices"
	"strings"
	"testing"
)

// keptListed are the variables of functions in vm's holdsNothing that are used after a call
// in which a collection may come, each with what else has what is in it.
var keptListed = map[string]string{
	"Runtime.evaluateGraph: cap":       "the module has it (topLevel), and the runtime has every module",
	"job.call: result":                 "the job has it, which jobNow is",
	"job.call: cap":                    "the job has it, which jobNow is",
	"Runtime.runAsync: result":         "the generator has it (promiseOf), and that is pinned",
	"Runtime.regIterNext: g":           "the cursor in the loop's register has it, and the frame of its step (regGenStep) has it as its this (TestWhatWaitsOpenLosesNothing)",
	"Runtime.regRestartRun: v":         "it is given a value again before it is read",
	"Runtime.regConstruct: obj":        "it is the frame's this, whose register a construction keeps to its end (regTailGives)",
	"Runtime.regConstruct: this":       "it is in the frame's register for it, as obj is",
	"Runtime.nativeDrive: v":           "nativeRestart collects only where it answers true, and then it is not read",
	"Runtime.nativeLoopTyped: v":       "as nativeDrive's",
	"Runtime.regGenRun: saved":         "it is written after the call and not read",
	"Runtime.constructWithTarget: obj": "it is pinned",
}

// TestHoldsNothingIsWhole holds vm's holdsNothing, by which a heap that cannot read the
// goroutine's stack knows that a collection may come, to what the check finds. A function
// in it that has a reference in a variable over such a collection is a fault, but where
// keptListed says what else has it. And one that stands between a function of the list and
// a safepoint and is not in it holds every collection there off, in silence.
func TestHoldsNothingIsWhole(t *testing.T) {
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
			list := holdsNothing(t, p)
			r := vmRules()
			r.words = false
			g, done := linked(p, r)
			defer done()
			from := map[string]bool{} // what those of the list call
			for _, f := range g.fns {
				for _, s := range f.calls {
					for _, to := range s.to {
						if list[f.name] {
							from[to.name] = true
						}
					}
				}
			}
			points := set("Runtime.safepointGC", "Runtime.checkedSafepoint")
			for n := range points {
				if !list[n] {
					t.Errorf("%s is not in holdsNothing: a heap that reads no stack never collects in it", n)
				}
			}
			missing := map[string]bool{}
			for _, f := range g.fns {
				if list[f.name] || !from[f.name] {
					continue
				}
				for _, s := range f.calls {
					if slices.ContainsFunc(s.to, func(to *fn) bool { return points[to.name] }) {
						missing[f.name] = true
					}
				}
			}
			for n := range missing {
				t.Errorf("%s calls a safepoint and is called by one of holdsNothing, and is not in it: a heap that reads no stack never collects in it", n)
			}
			// A collection comes only where each function under way is of the list.
			r.cut = map[string]bool{}
			for _, f := range g.fns {
				if !list[f.name] {
					r.cut[f.name] = true
				}
			}
			found := map[string]bool{}
			for _, h := range check(p, r) {
				if n := h.fn + ": " + h.name; list[h.fn] {
					found[n] = true
					if keptListed[n] == "" {
						t.Errorf("%s, where no stack is read", h.String(p))
					}
				}
			}
			for _, n := range slices.Sorted(maps.Keys(keptListed)) {
				if !found[n] && allCode(t) {
					t.Errorf("keptListed has %s, which is held over nothing", n)
				}
			}
		})
	}
}

// holdsNothing are the functions of vm's variable of that name, by the names they have here.
func holdsNothing(t *testing.T, p *pkgInfo) map[string]bool {
	l := map[string]bool{}
	for _, file := range p.files {
		ast.Inspect(file, func(n ast.Node) bool {
			v, ok := n.(*ast.ValueSpec)
			if !ok || v.Names[0].Name != "holdsNothing" {
				return true
			}
			for _, e := range v.Values[0].(*ast.CompositeLit).Elts {
				k, ok := e.(*ast.KeyValueExpr).Key.(*ast.BasicLit)
				if !ok || k.Kind != token.STRING {
					t.Fatalf("a name in holdsNothing that is no string")
				}
				if n, ok := strings.CutPrefix(k.Value, `"/internal/vm.`); ok {
					l[strings.NewReplacer("(*", "", ")", "", "[...]", "", `"`, "").Replace(n)] = true
				}
			}
			return false
		})
	}
	if len(l) < 50 {
		t.Fatalf("holdsNothing has %d functions of package vm", len(l))
	}
	return l
}
