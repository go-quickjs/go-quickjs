//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitSnapScribblers are the derived methods' families' scribblers: each
// writes over what its gather copies the makings of in the runtime's state
// for the snapshot s -- the caches, what the code learned -- and gives
// back the function that puts it back. A derivation that reads the live
// state rather than its copy then answers otherwise. Each family's test
// file appends its own in an init.
var jitSnapScribblers []func(r *Runtime, s *jitSnapshot) (restore func())

// jitSnapGatheredAt are the families' reports of a question of a derived
// method that their gather asked of the feedback on the runtime's
// goroutine, the method derived at the other PCs: the snapshot holds the
// effect that asking took, which the feedback asked again gives no more
// (askedOf), so it is not compared. Each family's test file appends its
// own in an init.
var jitSnapGatheredAt []func(s *jitSnapshot, m jitSnapMethod, arg int64) bool

// jitSnapLiveAsk is what call, asking fb a question, appended to fb's
// lists and to its keep's, fb's left as they were: the effect the
// feedback's own asking has.
func jitSnapLiveAsk(fb *jitFeedback, call func()) (own, kept jitSnapLists) {
	k := fb.keep()
	before, beforeKept := jitSnapLensOf(fb), jitSnapLensOf(k)
	call()
	own = jitSnapCut(fb, before)
	if k != fb {
		kept = jitSnapCut(k, beforeKept)
	}
	return own, kept
}

// jitSnapCut is what f's lists gained past the lengths n, copied, f's cut
// back to them.
func jitSnapCut(f *jitFeedback, n jitSnapLens) (l jitSnapLists) {
	l.shapes, f.shapes = append([]*shape(nil), f.shapes[n[0]:]...), f.shapes[:n[0]]
	l.holders, f.holders = append([]Object(nil), f.holders[n[1]:]...), f.holders[:n[1]]
	l.cells, f.cells = append([]*Value(nil), f.cells[n[2]:]...), f.cells[:n[2]]
	l.links, f.links = append([]*jitLink(nil), f.links[n[3]:]...), f.links[:n[3]]
	l.inlined, f.inlined = append([]*closure(nil), f.inlined[n[4]:]...), f.inlined[:n[4]]
	l.made, f.made = append([]*closure(nil), f.made[n[5]:]...), f.made[:n[5]]
	l.linked, f.linked = append([]*closure(nil), f.linked[n[6]:]...), f.linked[:n[6]]
	l.pools, f.pools = append(l.pools, f.pools[n[7]:]...), f.pools[:n[7]]
	return l
}

// jitSnapClosureOf is what the closure c is, for two to compare alike: c
// itself, or, for one of a template that captures nothing
// (jitTemplateClosure), made anew at each question, what it is made of.
func jitSnapClosureOf(c *closure) [3]uintptr {
	if c == nil || c.upvalues != nil {
		return [3]uintptr{uintptr(unsafe.Pointer(c))}
	}
	return [3]uintptr{uintptr(unsafe.Pointer(c.fn)), uintptr(unsafe.Pointer(c.closureCode)), uintptr(unsafe.Pointer(c.realm))}
}

// jitSnapListsEqual reports whether a and b hold the same, empty and nil
// alike: the same shapes, objects and links, cells by what they hold, and
// closures by what they are (jitSnapClosureOf).
func jitSnapListsEqual(a, b jitSnapLists) bool {
	norm := func(l jitSnapLists) [8][]any {
		var out [8][]any
		add := func(i int, n int, at func(int) any) {
			for j := range n {
				out[i] = append(out[i], at(j))
			}
		}
		add(0, len(l.shapes), func(j int) any { return uintptr(unsafe.Pointer(l.shapes[j])) })
		add(1, len(l.holders), func(j int) any { return uintptr(l.holders[j]) })
		add(2, len(l.cells), func(j int) any { return jitSnapCellOf(l.cells[j]) })
		add(3, len(l.links), func(j int) any { return uintptr(unsafe.Pointer(l.links[j])) })
		add(4, len(l.inlined), func(j int) any { return jitSnapClosureOf(l.inlined[j]) })
		add(5, len(l.made), func(j int) any { return jitSnapClosureOf(l.made[j]) })
		add(6, len(l.linked), func(j int) any { return jitSnapClosureOf(l.linked[j]) })
		add(7, len(l.pools), func(j int) any { return l.pools[j] })
		return out
	}
	return reflect.DeepEqual(norm(a), norm(b))
}

// TestJITSnapshotDerivesFromItsCopy holds the answers a snapshot's worker
// derives (jit_snapderive.go) to the feedback's, asked of the runtime as
// it was when the snapshot gathered them: for every derived method, at
// every PC whose op asks it, or once where it takes no argument, in the
// function and in each callee whose derivations ran, the derived answer and
// its effect -- what it appended to the feedback's lists and its keep's --
// are the feedback's, with what the gathers copied the makings of
// scribbled over in the runtime (jitSnapScribblers) while the worker
// derives; and every shape an effect keeps is one that no change of an
// object's layout changes in place -- shared, or remembered (remember) --
// so that the code's checks of it hold for the layout the answer was
// derived from. The functions are jitSnapAskedSrc's, and with
// QUICKJS_JIT_CORPUS, Octane's after a warm-up; every one is compared
// before the test fails (jitSnapComparison).
func TestJITSnapshotDerivesFromItsCopy(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	if jitSnapDerived&^jitSnapAskedAtGather == 0 {
		t.Skip("no method is derived on the worker")
	}
	// The feedback each snapshot was asked of, asked again here.
	jitTestSwitch(t, func(c *jitTestConfig) { c.snapKeepsFeedback = true })
	var r *Runtime
	var cls []*closure
	if dir := os.Getenv("QUICKJS_JIT_CORPUS"); dir != "" {
		r, cls = jitOctaneCorpusForTest(t, dir)
	} else {
		r = jitRuntimeForTest(t, Config{JIT: true})
		r.jitState().unavailable = true
		if _, err := r.Run(compileForTest(t, jitSnapAskedSrc)); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"work", "make", "add", "Point", "tag"} {
			cls = append(cls, jitGlobalClosureForTest(r, name))
		}
	}
	r.jitState().unavailable = false
	c := jitSnapComparison{r: r}
	for _, cl := range cls {
		for _, d := range c.function(cl) {
			t.Error(d.what)
		}
	}
	if c.functions == 0 || c.compared == 0 || c.resolved == 0 {
		t.Fatalf("%d functions, %d questions compared, %d inline sites' callees taken", c.functions, c.compared, c.resolved)
	}
	t.Logf("%d functions, %d snapshots, %d questions compared; %d inline sites' callees taken, %d of them refused by the build, %d not gathered; %d questions asked at the gather, not compared",
		c.functions, c.snapshots, c.compared, c.resolved, c.refused, c.absent, c.atGather)
}

// jitSnapQuestion is a question of a derived method of a snapshot.
type jitSnapQuestion struct {
	s   *jitSnapshot
	m   jitSnapMethod
	arg int64
}

func (q jitSnapQuestion) String() string {
	return fmt.Sprintf("%s, %d callees deep: %s(%d)", q.s.fb.fn.Name, q.s.depth, jitSnapNames[q.m], q.arg)
}

// jitSnapHeard is the feedback's answer to a question, and its effect.
type jitSnapHeard struct {
	results   []any
	own, kept jitSnapLists
}

// jitSnapDiff is a question whose derived answer is not the feedback's.
type jitSnapDiff struct {
	q    jitSnapQuestion
	what string
}

// jitSnapLate is an inline site's callee a derived answer leaves to the
// build to take (jitLateCallee), the question it answers and the site's
// Inlineability.
type jitSnapLate struct {
	q   jitSnapQuestion
	c   *jitLateCallee
	inl ir.Inlineability
}

// jitSnapComparison compares the answers functions' snapshots derive with
// those of the feedback each snapshot was made of (its rf): the feedback of
// the state the gather copied, whatever the runtime has learned in its
// place since. A function's own snapshot derives as the worker has it
// derive, and its callees' as the build does, which takes each callee its
// sites offer (jitLateCallee's Resolve): here every one a derived answer
// names, whether a build would inline it or not. The feedback is asked by
// method in the methods' order, as a derivation goes. Not compared are:
//
//   - a snapshot whose derivations did not run: a callee no site took, or
//     one the build refuses before it asks it anything (resolve);
//   - a question the gather asked of the feedback on the runtime's
//     goroutine (jitSnapGatheredAt, counted by atGather): the snapshot
//     holds that asking's own answer.
type jitSnapComparison struct {
	r *Runtime
	// ran, where set, is given each snapshot once its derivations ran,
	// before its answers are compared.
	ran func(s *jitSnapshot)

	functions, snapshots, compared, atGather int
	// resolved are the inline sites' callees taken, refused those of them
	// the build refuses, whose snapshots derive nothing, and absent those
	// the gather's budget ran out before, which the build does not inline.
	resolved, refused, absent int

	name  string
	live  map[jitSnapQuestion]jitSnapHeard
	order []jitSnapQuestion
	lates []jitSnapLate
	diffs []jitSnapDiff
}

// function compares the answers of a snapshot of cl, and gives what
// differs.
func (c *jitSnapComparison) function(cl *closure) []jitSnapDiff {
	r := c.r
	code := r.regOf(cl)
	if code == nil {
		return nil
	}
	p, err := r.jitRegLower(cl, code.rc, jitLowerSSA)
	if err != nil {
		if p, err = r.jitRegLower(cl, code.rc, jitLowerInline); err != nil {
			return nil
		}
	}
	r.jitRegSeenFeedback(cl, code)
	root := jitRegSnapshotOf(r.jitRegFeedbackFor(cl, p), p).s
	c.functions++
	c.name, c.live, c.order, c.lates, c.diffs = cl.fn.Name, map[jitSnapQuestion]jitSnapHeard{}, nil, nil, nil
	all := append([]*jitSnapshot{root}, mapValues(root.callees)...)
	// The feedback's answers, asked as the snapshot gathered: of the
	// snapshots bound to their programs, here; of the walk's nodes a
	// derivation binds (jit_snapwalk.go), once it has, their programs
	// lowered on the worker.
	asked := map[*jitSnapshot]bool{}
	for _, s := range root.nodes {
		if s.rf != nil && s.p != nil {
			c.ask(s)
			asked[s] = true
		}
	}
	c.scribbled(all, root.derive)
	c.order = slices.DeleteFunc(c.order, func(q jitSnapQuestion) bool { return !q.s.d.ran })
	for _, s := range root.nodes {
		if !s.d.ran {
			delete(asked, s)
		} else if asked[s] && c.ran != nil {
			c.ran(s)
		}
	}
	for {
		c.compare(root)
		lates := c.lates
		c.lates = nil
		c.scribbled(all, func() {
			for _, l := range lates {
				c.resolve(l)
			}
		})
		for _, s := range root.nodes {
			if s.rf != nil && s.d.ran && !asked[s] {
				// A node a derivation took, bound on the worker: its
				// feedback asked of the program it was bound to.
				s.rf.p = s.p
				c.ask(s)
				asked[s] = true
				if c.ran != nil {
					c.ran(s)
				}
			}
		}
		if len(c.order) == 0 {
			c.snapshots += len(asked)
			return c.diffs
		}
	}
}

// scribbled runs f with what the gathers of all copied the makings of
// written over in the runtime.
func (c *jitSnapComparison) scribbled(all []*jitSnapshot, f func()) {
	var restores []func()
	for _, scribble := range jitSnapScribblers {
		for _, s := range all {
			if s.rf != nil {
				restores = append(restores, scribble(c.r, s))
			}
		}
	}
	defer func() {
		for _, restore := range slices.Backward(restores) {
			restore()
		}
	}()
	f()
}

func (c *jitSnapComparison) differ(q jitSnapQuestion, format string, args ...any) {
	c.diffs = append(c.diffs, jitSnapDiff{q, fmt.Sprintf("%s: %s %s", c.name, q, fmt.Sprintf(format, args...))})
}

// resolve takes l's callee, as the build does to inline it: a snapshot of
// the callee's own closure, of the site's program where its derivations
// ran; or none, where the gather's budget ran out before it.
func (c *jitSnapComparison) resolve(l jitSnapLate) {
	var fb ssa.Feedback
	var ok bool
	if miss := jitSnapMissOf(func() { fb, ok = l.c.Resolve() }); miss != nil {
		c.differ(l.q, "names a callee, %s, the snapshot does not have: %v", l.c.cl.fn.Name, miss)
		return
	}
	if !ok {
		c.absent++
		return
	}
	c.resolved++
	s := fb.(*jitRegSnapshot).s
	if !s.d.ran {
		// It answers nothing, and is not compared: only where the build
		// refuses the callee before it asks it anything, for its program or
		// for its register code, whose loop refuses it in a function that
		// makes no closure (refusedByCode).
		c.refused++
		if !ssa.NeverInlined(l.c.p) && (l.inl == ir.Inlineable || l.inl == ir.LoopTooLarge && s.root.walk.closures) {
			c.differ(l.q, "names a callee, %s, the build may inline, whose snapshot derived nothing (gathered %v)", l.c.cl.fn.Name, s.d.gathered)
		}
	}
	if s.fb.cl != l.c.cl {
		c.differ(l.q, "names a callee, %s, whose snapshot is another closure's, %s", l.c.cl.fn.Name, s.fb.fn.Name)
	}
	if s.d.ran && s.p != l.c.p && !reflect.DeepEqual(s.p, l.c.p) {
		c.differ(l.q, "names a callee, %s, whose snapshot is of another program", l.c.cl.fn.Name)
	}
}

// jitSnapMissOf runs f, a question of a snapshot, and gives the miss it
// ended in, or nil.
func jitSnapMissOf(f func()) (miss error) {
	defer func() {
		if v := recover(); v != nil {
			m, ok := v.(jitSnapMiss)
			if !ok {
				panic(v)
			}
			miss = m
		}
	}()
	f()
	return nil
}

// ask asks s's feedback every question whose answer s derives.
func (c *jitSnapComparison) ask(s *jitSnapshot) {
	rf := reflect.ValueOf(s.rf)
	for m := range jitSnapNames {
		m := jitSnapMethod(m)
		if (jitSnapDerived&^jitSnapAskedAtGather)&(1<<m) == 0 || jitRegSnapMethods&(1<<m) == 0 || jitRegSnapStatePC&(1<<m) != 0 {
			continue
		}
		method := rf.MethodByName(jitSnapNames[m])
		ask := func(arg int64, in ...reflect.Value) {
			var got []reflect.Value
			own, kept := jitSnapLiveAsk(s.rf.fb, func() { got = method.Call(in) })
			h := jitSnapHeard{own: own, kept: kept}
			for _, g := range got {
				h.results = append(h.results, g.Interface())
			}
			q := jitSnapQuestion{s, m, arg}
			c.live[q] = h
			c.order = append(c.order, q)
		}
		switch {
		case method.Type().NumIn() == 0:
			ask(0)
		case method.Type().NumIn() > 1 || !jitSnapAtPC[m]:
			// A leaf's call's (CreatePool, ExecReuse), asked by the leaf
			// its PC's Leaf answered: TestJITSnapshotAnswersAsAsked's.
		default:
			for pc, op := range s.ops {
				if jitSnapAsks[op]&(1<<m) == 0 {
					continue
				}
				if slices.ContainsFunc(jitSnapGatheredAt, func(at func(*jitSnapshot, jitSnapMethod, int64) bool) bool {
					return at(s, m, int64(pc))
				}) {
					c.atGather++
					continue
				}
				ask(int64(pc), reflect.ValueOf(pc).Convert(method.Type().In(0)))
			}
		}
	}
}

// compare asks the snapshots of root the questions their feedback was
// asked, and notes the callees their answers leave to the build.
func (c *jitSnapComparison) compare(root *jitSnapshot) {
	for _, q := range c.order {
		want := c.live[q]
		method := reflect.ValueOf(q.s.reg).MethodByName(jitSnapNames[q.m])
		var in []reflect.Value
		if method.Type().NumIn() == 1 {
			in = []reflect.Value{reflect.ValueOf(q.arg).Convert(method.Type().In(0))}
		}
		c.compared++
		used := len(root.uses)
		var got []reflect.Value
		if miss := jitSnapMissOf(func() { got = method.Call(in) }); miss != nil {
			c.differ(q, "asked %+v: %v", want.results, miss)
			continue
		}
		var own, kept jitSnapLists
		if len(root.uses) > used {
			u := root.uses[used]
			own, kept = root.lists(u.s.effects[u.eff-1])
		}
		for i, g := range got {
			gv, wv := g.Interface(), want.results[i]
			for _, in := range jitSnapSites(gv) {
				if l, ok := in.Late.(*jitLateCallee); ok {
					c.lates = append(c.lates, jitSnapLate{q, l, in.Inlineability})
				}
			}
			if i == 0 && jitSnapCellResults&(1<<q.m) != 0 {
				// A cell made anew at each question, which its effect
				// keeps: alike by what it holds.
				gv, wv = jitSnapCellAt(gv.(uintptr), own, kept), jitSnapCellAt(wv.(uintptr), want.own, want.kept)
			}
			if i == 0 && q.m == snapCellsPool {
				// A pool the derivation made where the learning had
				// none, as the feedback asked first made the
				// learning's: alike by what it holds.
				gv, wv = jitSnapPoolShape(gv.(uintptr), own, kept), jitSnapPoolShape(wv.(uintptr), want.own, want.kept)
			}
			// Compare a site's callee by what it is of and its cells by
			// what they hold.
			gv, wv = jitSnapResultNormal(gv, own, kept), jitSnapResultNormal(wv, want.own, want.kept)
			if !reflect.DeepEqual(gv, wv) {
				c.differ(q, "result %d: derived %+v, asked %+v", i, gv, wv)
			}
		}
		if q.m == snapCellsPool {
			own, kept, want.own, want.kept = jitSnapPoolsShaped(own), jitSnapPoolsShaped(kept), jitSnapPoolsShaped(want.own), jitSnapPoolsShaped(want.kept)
		}
		if !jitSnapListsEqual(own, want.own) || !jitSnapListsEqual(kept, want.kept) {
			c.differ(q, "derived effect %+v, kept %+v; asked %+v, kept %+v", own, kept, want.own, want.kept)
		}
		for _, l := range []jitSnapLists{own, kept} {
			for _, sh := range l.shapes {
				if sh != nil && sh.unique && !sh.seen() {
					c.differ(q, "keeps a unique shape no cache remembered")
				}
			}
		}
	}
	clear(c.live)
	c.order = c.order[:0]
}

// jitSnapSites are the inline sites v, a method's result, holds.
func jitSnapSites(v any) []ssa.InlineSite {
	var one *ssa.InlineSite
	switch x := v.(type) {
	case []ssa.InlineSite:
		return x
	case ssa.InlineSite:
		one = &x
	case ssa.ForEachSite:
		one = x.Inline
	case ssa.AccessorSite:
		one = x.Inline
	}
	if one == nil {
		return nil
	}
	return []ssa.InlineSite{*one}
}

// TestJITSnapshotComparisonFinds holds jitSnapComparison, by which
// TestJITSnapshotDerivesFromItsCopy compares, to finding a snapshot that
// answers otherwise: of a function and its callees, whose answers all
// compare alike, one derived answer changed -- a call's target, the callee
// a target left to the build is of, one target of several missing, a
// constant, what kind of call an instruction is, a callee's answer, a
// callee that derived none -- is reported, and it alone.
func TestJITSnapshotComparisonFinds(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitTestSwitch(t, func(c *jitTestConfig) { c.snapKeepsFeedback = true })
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitState().unavailable = true
	// The call of two targets is a method's, of two classes, which the
	// read's cache tells the feedback on the Go handler table too.
	if _, err := r.Run(compileForTest(t, `
		function one(x) { return "one" + x }
		class Up { step(x) { return one(x + 1) } }
		class Down { step(x) { return one(x - 1) + "down" } }
		const up = new Up(), down = new Down();
		function entry(n) {
			let s = "";
			for (let i = 0; i < n; i++) {
				const o = i & 1 ? up : down;
				s = o.step(i);
			}
			return s;
		}
		for (let k = 0; k < 20; k++) entry(64)`)); err != nil {
		t.Fatal(err)
	}
	r.jitState().unavailable = false
	entry := jitGlobalClosureForTest(r, "entry")
	c := jitSnapComparison{r: r}
	for _, d := range c.function(entry) {
		t.Errorf("unchanged: %s", d.what)
	}
	if c.snapshots < 4 || c.compared == 0 {
		t.Fatalf("%d snapshots, %d questions compared: want entry's, the two steps' and one's", c.snapshots, c.compared)
	}
	for _, tc := range []struct {
		name string
		m    jitSnapMethod
		// change changes an answer of s's, and gives its question's
		// argument, or -1 where s has none to change.
		change func(s *jitSnapshot) int64
	}{
		{"a target", snapNativeCalls, func(s *jitSnapshot) int64 {
			return jitSnapChange(&s.a.NativeCalls, func(v *jitSnapAnsNativeCalls) bool {
				if len(v.r0) == 0 {
					return false
				}
				v.r0 = slices.Clone(v.r0)
				v.r0[len(v.r0)-1].Callee += 8
				return true
			})
		}},
		{"a late target's closure", snapInlineTargets, func(s *jitSnapshot) int64 {
			return jitSnapChange(&s.a.InlineTargets, func(v *jitSnapAnsInlineTargets) bool {
				if len(v.r0) != 2 {
					return false
				}
				v.r0 = slices.Clone(v.r0)
				late := *v.r0[1].Late.(*jitLateCallee)
				cl := *late.cl
				late.cl = &cl
				v.r0[1].Late = &late
				return true
			})
		}},
		{"a target that derived nothing", snapInlineTargets, func(s *jitSnapshot) int64 {
			return jitSnapChange(&s.a.InlineTargets, func(v *jitSnapAnsInlineTargets) bool {
				if len(v.r0) != 2 {
					return false
				}
				// As if it had been taken, its derivations not run (take).
				s.root.walk.lookup(v.r0[1].Late.(*jitLateCallee).cl).s.d.decided = true
				return true
			})
		}},
		{"a target missing", snapInlineTargets, func(s *jitSnapshot) int64 {
			return jitSnapChange(&s.a.InlineTargets, func(v *jitSnapAnsInlineTargets) bool {
				if len(v.r0) != 2 {
					return false
				}
				v.r0 = v.r0[:1:1]
				return true
			})
		}},
		{"a kind", snapCallShape, func(s *jitSnapshot) int64 {
			return jitSnapChange(&s.a.CallShape, func(v *jitSnapAnsCallShape) bool {
				v.r1 = !v.r1
				return true
			})
		}},
		{"a constant", snapStringContent, func(s *jitSnapshot) int64 {
			return jitSnapChange(&s.a.StringContent, func(v *jitSnapAnsStringContent) bool {
				v.r0 += "!"
				return true
			})
		}},
		{"a callee's constant", snapStringContent, func(s *jitSnapshot) int64 {
			if s.depth == 0 {
				return -1
			}
			return jitSnapChange(&s.a.StringContent, func(v *jitSnapAnsStringContent) bool {
				v.r0 += "!"
				return true
			})
		}},
	} {
		changed := jitSnapQuestion{arg: -1}
		c := jitSnapComparison{r: r, ran: func(s *jitSnapshot) {
			if changed.arg < 0 {
				changed = jitSnapQuestion{s, tc.m, tc.change(s)}
			}
		}}
		diffs := c.function(entry)
		if changed.arg < 0 {
			t.Errorf("%s: no answer of %s to change", tc.name, jitSnapNames[tc.m])
			continue
		}
		if len(diffs) == 0 {
			t.Errorf("%s: %s changed, and nothing found", tc.name, changed)
		}
		for _, d := range diffs {
			if d.q != changed {
				t.Errorf("%s: %s changed, and found: %s", tc.name, changed, d.what)
			}
		}
	}
}

// jitSnapChange has change change the first of tab's answers it can, and
// gives that answer's argument, or -1 for none.
func jitSnapChange[T any](tab *jitSnapTable[T], change func(v *T) bool) int64 {
	e := tab.entries()
	for i := range e {
		if e[i].answered && change(&e[i].v) {
			return e[i].arg
		}
	}
	return -1
}

// A compile in the background installed keeps no snapshot: its copies and
// answers are done with at the install, whatever keeps the job.
func TestJITBackgroundInstallDropsSnapshot(t *testing.T) {
	r := jitBackgroundForTest(t, 0)
	cl := jitGlobalClosureForTest(r, "sum")
	stress := r.jitStress
	r.jitBackground, r.jitStress = jitOnSpot, jitStressConfig{}
	for range 2 {
		jitCallForTest(t, r, `sum(10)`, 45)
	}
	r.jitBackground, r.jitStress = jitInWorkers, stress
	old := jitRegOfForTest(r, cl)
	j := jitRegJobForTest(t, r, cl)
	r.jitRegSubmit(j)
	if r.jit.regPendingJobs[j.key] != nil || jitRegOfForTest(r, cl) == old {
		t.Fatalf("pending %v, same code %v: want it installed", r.jit.regPendingJobs[j.key] != nil, jitRegOfForTest(r, cl) == old)
	}
	if j.snap != nil {
		t.Fatal("the installed job keeps its snapshot")
	}
	jitCallForTest(t, r, `sum(100)`, 4950)
}

// TestJITSnapshotBuildsTheSame holds a compile in the background to one
// answer for one state: two snapshots of a function asked back to back,
// nothing run between them, build the same function, again and again --
// no order of a map's or of the asking's that varies from one to the next
// decides what is built. The functions are jitSnapAskedSrc's, and with
// QUICKJS_JIT_CORPUS, Octane's.
func TestJITSnapshotBuildsTheSame(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var r *Runtime
	var cls []*closure
	if dir := os.Getenv("QUICKJS_JIT_CORPUS"); dir != "" {
		r, cls = jitOctaneCorpusForTest(t, dir)
	} else {
		r = jitRuntimeForTest(t, Config{JIT: true})
		r.jitState().unavailable = true
		if _, err := r.Run(compileForTest(t, jitSnapAskedSrc)); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"work", "make", "add", "Point", "tag"} {
			cls = append(cls, jitGlobalClosureForTest(r, name))
		}
	}
	r.jitState().unavailable = false
	built, differ := 0, 0
	for _, cl := range cls {
		c := r.regOf(cl)
		if c == nil {
			continue
		}
		if _, err := r.jitRegLower(cl, c.rc, jitLowerSSA); err != nil {
			continue
		}
		var first string
		for i := range 4 {
			j := jitRegJobForTest(t, r, cl)
			listing := jitSnapBuildForTest(t, j, j.snap)
			jit.PutWorkspace(j.w)
			if i == 0 {
				first = listing
				continue
			}
			if listing != first {
				differ++
				if differ <= 5 {
					t.Errorf("%s: build %d differs from the first:\n%s\nfirst:\n%s", cl.fn.Name, i, listing, first)
				}
				break
			}
		}
		built++
	}
	if built == 0 {
		t.Fatal("nothing built")
	}
	t.Logf("%d functions built four times each, %d differed", built, differ)
}

// TestJITSnapshotDeriveStages holds a snapshot's derivations to run stage
// by stage (jitSnapDeriveStage), each stage's after every earlier one's,
// in the order each stage's were appended, whatever the files that
// appended them: Inline's appends to the learned calls are there for
// NativeCalls' and Resumed's.
func TestJITSnapshotDeriveStages(t *testing.T) {
	var ran []int
	var derivers [jitDeriveStages][]func(s *jitSnapshot)
	for i := jitDeriveStages; i > 0; i-- {
		stage := i - 1
		for k := range 2 {
			at := int(stage)*2 + k
			derivers[stage] = append(derivers[stage], func(*jitSnapshot) { ran = append(ran, at) })
		}
	}
	(&jitSnapshot{}).runDerivers(&derivers)
	for i, at := range ran {
		if at != i {
			t.Fatalf("derivations ran in the order %v", ran)
		}
	}
	if len(ran) != 2*int(jitDeriveStages) {
		t.Fatalf("%d derivations of %d ran", len(ran), 2*int(jitDeriveStages))
	}
}

// jitSnapResultNormal is v, a result of a method's, with what an inline
// site -- each of several (InlineTargets) -- holds that a derivation makes
// otherwise than the feedback alike: its callee's feedback by what the site
// answers of it, the closure it is of and, left to the build
// (jitLateCallee), its forwarding frame and whether it is of the site's
// program, not by who makes it, a snapshot or the feedback; and the cells
// it names by what they hold, of the effects own and kept. A protected
// method's cell is likewise made anew at each asking.
func jitSnapResultNormal(v any, own, kept jitSnapLists) any {
	cell := func(p uintptr) any {
		if p == 0 {
			return nil
		}
		return jitSnapCellAt(p, own, kept)
	}
	site := func(in ssa.InlineSite) any {
		out := struct {
			In        ssa.InlineSite
			Of        uintptr
			Late      bool
			Program   bool
			Forwards  bool
			Argc      int
			Ctor      uintptr
			Stand     any
			This, Fun any
		}{This: cell(in.ThisCell), Fun: cell(in.FunctionCell)}
		var cl *closure
		switch f := in.Feedback.(type) {
		case *jitRegFeedback:
			cl = f.fb.cl
		case *jitRegSnapshot:
			cl = f.s.fb.cl
		}
		if c, ok := in.Late.(*jitLateCallee); ok {
			cl = c.cl
			out.Late, out.Program = true, c.p == in.Program
			if c.fwd != nil {
				out.Forwards, out.Argc, out.Ctor = true, c.fwd.argc, uintptr(c.fwd.ctor)
			}
		}
		out.Of = uintptr(unsafe.Pointer(cl))
		in.Feedback, in.Late, in.ThisCell, in.FunctionCell = nil, nil, 0, 0
		// The closure of its template that stands for the callee of a site
		// checked by its code (jitTemplateClosure), which each asking makes
		// anew and its effect keeps: by what it is.
		if in.ByCode != 0 {
			for _, c := range slices.Concat(own.inlined, kept.inlined) {
				if uintptr(unsafe.Pointer(c)) == in.Closure {
					out.Stand, in.Closure = jitSnapClosureOf(c), 0
				}
			}
		}
		out.In = in
		return out
	}
	made := func(m *ssa.MadeCallback) any {
		if m == nil {
			return nil
		}
		c := *m
		t := cell(c.Template)
		c.Template = 0
		return struct {
			M ssa.MadeCallback
			T any
		}{c, t}
	}
	switch x := v.(type) {
	case ssa.PropertySite:
		method := cell(x.MethodCell)
		x.MethodCell = 0
		return struct {
			Site   ssa.PropertySite
			Method any
		}{x, method}
	case ssa.InlineSite:
		return site(x)
	case []ssa.InlineSite:
		out := make([]any, len(x))
		for i := range x {
			out[i] = site(x[i])
		}
		return out
	case ssa.AccessorSite:
		var in any
		if x.Inline != nil {
			in = site(*x.Inline)
		}
		x.Inline = nil
		return struct {
			A  ssa.AccessorSite
			In any
		}{x, in}
	case ssa.MadeCallback:
		return made(&x)
	case ssa.ForEachSite:
		var in any
		if x.Inline != nil {
			in = site(*x.Inline)
		}
		m := made(x.Made)
		x.Inline, x.Made = nil, nil
		return struct {
			F      ssa.ForEachSite
			In, Ma any
		}{x, in, m}
	}
	return v
}

// jitSnapPoolShape is what the pool at p, one of the effects' own and kept
// keep, holds, its size and cells, for two pools made anew alike to compare
// equal; p itself for a pool they do not keep.
func jitSnapPoolShape(p uintptr, own, kept jitSnapLists) any {
	for _, l := range []jitSnapLists{own, kept} {
		for _, pool := range l.pools {
			if uintptr(unsafe.Pointer(pool)) == p {
				return [2]uint64{uint64(pool.Size), pool.Cells}
			}
		}
	}
	return p
}

// jitSnapPoolsShaped is l with its pools each a pool of its shape alone
// (jitSnapPoolShape), shared by pools alike.
func jitSnapPoolsShaped(l jitSnapLists) jitSnapLists {
	shaped := map[[2]uint64]*abi.ObjectPool{}
	pools := make([]*abi.ObjectPool, len(l.pools))
	for i, p := range l.pools {
		k := [2]uint64{uint64(p.Size), p.Cells}
		if shaped[k] == nil {
			shaped[k] = &abi.ObjectPool{Size: p.Size, Cells: p.Cells}
		}
		pools[i] = shaped[k]
	}
	l.pools = pools
	return l
}

// jitSnapCellResults are the methods whose first result is a cell made
// anew at each question (StringCell, BigIntCell), which a derivation's and
// the feedback's answers hold alike by what it holds.
const jitSnapCellResults uint64 = 1<<snapStringCell | 1<<snapBigIntCell

// jitSnapCellOf is what the cell c holds, as words: two cells made anew
// alike compare equal.
func jitSnapCellOf(c *Value) [2]uintptr {
	if c == nil {
		return [2]uintptr{}
	}
	return [2]uintptr{uintptr(*c), 0}
}

// jitSnapCellAt is what the cell at address p, one of the effects' own and
// kept keep, holds; p itself for a cell they do not keep.
func jitSnapCellAt(p uintptr, own, kept jitSnapLists) any {
	for _, l := range []jitSnapLists{own, kept} {
		for _, c := range l.cells {
			if uintptr(unsafe.Pointer(c)) == p {
				return jitSnapCellOf(c)
			}
		}
	}
	return p
}
