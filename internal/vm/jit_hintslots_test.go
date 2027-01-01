//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// hintSlotsOK fails where a template names a slot of the hint table that is another
// function's or another realm's, or no slot, and returns how many name one.
func hintSlotsOK(t *testing.T, r *Runtime) (named int) {
	t.Helper()
	s := r.jit
	for _, cl := range r.templateTable {
		if cl == nil || cl.hint() == 0 {
			continue
		}
		if h := cl.hint(); int(h) >= len(s.hints) {
			t.Fatalf("%s's template names slot %d of %d", cl.fn.Name, h, len(s.hints))
		} else if l := s.hints[h].link; l != nil && l.key != r.jitRegKeyOf(cl) {
			t.Fatalf("%s's template names slot %d, which has the link of another function, or of its own in another realm", cl.fn.Name, h)
		}
		named++
	}
	return named
}

const hintFns = 12

// hintRealms are two realms that run one program: a call of many functions in each, each
// of which returns its realm's number.
// Nothing calls them but by a generic call, so that no code holds their links. call runs
// src in one of the realms, and fn is the closure of a function, which has a slot.
func hintRealms(t *testing.T) (r *Runtime, call func(realm int, src string) string, fn func(realm, i int) *closure) {
	regNoInline(t)
	r = newTestRuntime(t, Config{JIT: true})
	jitFewCallsForTest(r)
	other := r.NewRealm()
	root := r.NewRealmRoot(other)
	t.Cleanup(func() { r.heap.ReleaseHostRoot(root) })
	run := func(realm int, fn *bytecode.Function) Value {
		t.Helper()
		v, err := r.RunIn([]*Realm{r.mainRealm, other}[realm-1], fn)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	call = func(realm int, src string) string {
		t.Helper()
		return r.toGoString(t, run(realm, compileForTest(t, src)))
	}
	fn = func(realm, i int) *closure {
		t.Helper()
		cl := r.objFn(run(realm, compileForTest(t, fmt.Sprintf("fs[%d]", i))).Object()).closure
		if cl.hint() == 0 {
			t.Fatalf("function %d of realm %d has no slot", i, realm)
		}
		return cl
	}
	src := "var fs = ["
	for i := range hintFns {
		src += fmt.Sprintf("function (x) { return tag * 1000 + %d + x },", i)
	}
	program := compileForTest(t, src+`];
		function each(f, x) { let s = 0; for (let i = 0; i < 40; i++) s = f(x); return s }
		function some(...at) { let s = []; for (let n = 0; n < 12; n++) for (const i of at) s[i] = each(fs[i], 0); return at.map(i => s[i]).join() }
		for (let i = 0; i < 40; i++) some(...fs.keys());
		0`)
	for realm := 1; realm <= 2; realm++ {
		call(realm, fmt.Sprintf("globalThis.tag = %d", realm))
		run(realm, program)
	}
	return r, call, fn
}

// hintLoose are the functions, two or more, that no code holds the links of in either realm,
// as code does those of the first that a call of it met.
func hintLoose(t *testing.T, r *Runtime, fn func(realm, i int) *closure) (at []int) {
	t.Helper()
	loose := func(realm, i int) bool { return r.jit.regLinks[r.jitRegKeyOf(fn(realm, i))].refs == 0 }
	for i := range hintFns {
		if loose(1, i) && loose(2, i) {
			at = append(at, i)
		}
	}
	if len(at) < 2 {
		t.Fatalf("code holds the links of all functions but %d", at)
	}
	return at
}

// A slot of the hint table that a template still names is not given to another realm's
// function, nor to another function.
func TestJITHintSlotNamedIsNotGiven(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	t.Run("one after another", func(t *testing.T) {
		t.Parallel()
		r, call, f := hintRealms(t)
		s := r.jit
		at := hintLoose(t, r, f)
		f1, z1, f2 := f(1, at[0]), f(1, at[1]), f(2, at[0])
		drop := func(cl *closure) {
			if l := s.regLinks[r.jitRegKeyOf(cl)]; l != nil && l.refs != 0 {
				t.Fatalf("code holds %d times a link that is to go", l.refs)
			} else if l != nil {
				s.regDropLink(l)
			}
		}
		was := f1.hint()
		// The slot is given to another function, and then to the other realm's.
		drop(f1)
		for _, cl := range []*closure{z1, f2} {
			for n := 0; cl.hint() != was; n++ {
				if n == 1000 {
					t.Fatal("the slot is given to nobody again")
				}
				drop(cl)
				s.regLinkOf(cl, cl.reg)
			}
			if cl == z1 {
				drop(cl)
			}
		}
		if got := call(1, fmt.Sprintf("each(fs[%d], 0)", at[0])); got != fmt.Sprint(1000+at[0]) {
			t.Errorf("realm 1's function gives %s, want %d", got, 1000+at[0])
		}
		if got := call(2, fmt.Sprintf("each(fs[%d], 0)", at[0])); got != fmt.Sprint(2000+at[0]) {
			t.Errorf("realm 2's function gives %s, want %d", got, 2000+at[0])
		}
		hintSlotsOK(t, r)
	})
	t.Run("by the flush", func(t *testing.T) {
		t.Parallel()
		r, call, _ := hintRealms(t)
		flush := jitStepFlushForTest(r)
		rnd := rand.New(rand.NewPCG(1, 2))
		most, half := 0, 0
		for turn := range 400 {
			// Each realm calls a few of the functions, so that the code that calls them stays
			// while theirs goes.
			for realm := 1; realm <= 2; realm++ {
				at := rnd.Perm(hintFns)[:4]
				src, want := "", ""
				for i, f := range at {
					if i > 0 {
						src, want = src+",", want+","
					}
					src, want = src+fmt.Sprint(f), want+fmt.Sprint(realm*1000+f)
				}
				if got := call(realm, "some("+src+")"); got != want {
					t.Fatalf("turn %d, realm %d: %s, want %s", turn, realm, got, want)
				}
			}
			hintSlotsOK(t, r)
			flush()
			if most = max(most, len(r.jit.hints)); turn == 199 {
				half = most
			}
		}
		if n := r.jit.recompiled; n < 200 {
			countFatalf(t, "%d functions compiled again in 400 turns: no code was let go of", n)
		}
		if most != half || r.jit.hintWalked == 0 {
			t.Errorf("the hint table has %d slots at most, %d in the first half; templates looked at: %d", most, half, r.jit.hintWalked)
		}
	})
}

// The hint table does not grow with how often a link is let go of and asked for again: its
// slot is given back to the same function too, which may be the one that asks.
func TestJITHintTableStaysLevel(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, call, fn := hintRealms(t)
	s, at := r.jit, hintLoose(t, r, fn)[0]
	cl := fn(1, at)
	var tenths [10]int
	walked := s.hintWalked
	const each = 100
	for i := range tenths {
		for range each {
			s.regDropLink(s.regLinkOf(cl, cl.reg))
		}
		if got := call(1, fmt.Sprintf("each(fs[%d], 0)", at)); got != fmt.Sprint(1000+at) {
			t.Fatalf("%s, want %d", got, 1000+at)
		}
		tenths[i] = len(s.hints)
	}
	// Full first, it is as long from then on.
	if tenths[9] != tenths[1] {
		t.Errorf("the hint table has %d slots after each %d links, want as many each time from the second on", tenths, each)
	}
	// A walk of the templates gives back a quarter of the table or more.
	walks := 4*each*len(tenths)/tenths[9] + 1
	if n := s.hintWalked - walked; n == 0 || n > walks*len(r.templateTable) {
		t.Errorf("%d templates were looked at, want %d walks of %d at most, and some", n, walks, len(r.templateTable))
	}
	hintSlotsOK(t, r)
}

// A template that died names no slot once it is given a record again, or a function is made
// of it that gives it none, and one with no record is given no slot.
func TestJITDeadTemplateNamesNoHint(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, src string
		revive    func(*testing.T, *Runtime, *closure)
	}{
		{"a record", "var f = function () { return 1 }; f", func(t *testing.T, r *Runtime, tmpl *closure) {
			if r.registerTemplateClosure(tmpl) == 0 {
				t.Error("the template is given no record")
			}
		}},
		{"a function of typed code", `var f = (function (stdlib) { "use asm";
			function g(x) { x = x | 0; return (x + 1) | 0 } return g })(globalThis); f`, func(t *testing.T, r *Runtime, tmpl *closure) {
			if !tmpl.fn.HasRegTyped() || r.sharedFuncOf(tmpl) != nil || tmpl.recordID != 0 {
				t.Error("the template has no typed code, or is given a record")
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			testDeadTemplateHint(t, c.src, c.revive)
		})
	}
}

func testDeadTemplateHint(t *testing.T, src string, revive func(*testing.T, *Runtime, *closure)) {
	r := newTestRuntime(t, Config{})
	r.atoms.keepDead = false // a template given a record again is what it tests
	run := func(src string) Value {
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	tmpl := r.templateTable[r.objFn(run(src).Object()).closure.recordID]
	if tmpl.setHint(5); tmpl.hint() != 5 {
		t.Fatal("the template names no slot")
	}
	run("f = null; 0")
	for n := 0; !tmpl.recordDead; n++ {
		if n == 20 {
			t.Fatal("the template does not die")
		}
		collectApart(r)
	}
	h := tmpl.hint()
	if tmpl.setHint(h + 1); tmpl.hint() != h {
		t.Error("a template with no record is given a slot")
	}
	if revive(t, r, tmpl); tmpl.hint() != 0 {
		t.Errorf("the template names slot %d, as before it died", tmpl.hint())
	}
}
