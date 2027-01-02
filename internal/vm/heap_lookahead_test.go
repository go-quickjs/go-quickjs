package vm

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// lookSrc has sites of each kind that a template's caches are of, and layouts
// with transitions, spreads and constructors' roots; churn(n) makes and drops
// functions, with their sites, and layouts.
const lookSrc = `
class A { x = 1; constructor(a) { this.a = a } get g() { return this.a } m() { return this.x } }
class B extends A { y = 2; constructor(a) { super(a); this.b = a } m() { return super.m() + this.y } }
function P(a) { this.p = a; if (a & 1) this.q = a }
P.prototype.sum = function () { return this.p + (this.q | 0) };
const shapes = [o => ({...o, z: 1}), o => ({a: 1, ...o}), o => Object.assign({}, o)];
function sites(n) { let s = 0;
  for (let i = 0; i < n; i++) {
    const b = new B(i), p = new P(i), o = {i, ['k' + i % 9]: i}; s += b.m() + b.g + p.sum() + shapes[i % 3](o).i;
    const f = v => [v, , []].length + s; s = f(i) & 0xffff; o['k' + i % 5] ^= 1;
  }
  return s }
function churn(n) { let s = 0;
  for (let i = 0; i < n; i++) {
    const f = new Function('a', 'const o = {only' + i + ': a}; o.then' + i % 50 + ' = [a]; class C { v = a; m() { return this.v } } return new C().m() + o.only' + i);
    for (let j = 0; j < 3; j++) s = s + f(i) & 0xffff;
  }
  return s }
`

func lookRuntime(t *testing.T, jit bool, steps heap.StepMode) *Runtime {
	t.Helper()
	r := newTestRuntime(t, Config{JIT: jit, test: &testConfig{heapChecks: &heap.Checks{Poison: true}, heapSteps: &steps}})
	r.SetEvaluator(captureEvaluator)
	if _, err := r.Run(compileForTest(t, lookSrc)); err != nil {
		t.Fatal(err)
	}
	return r
}

// A look ahead writes nothing: every table that a sweep may let go of something
// in is byte for byte what it was, whether what it names is alive or not.
func TestLookAheadWritesNothing(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		t.Run(fmt.Sprintf("jit %v", jit), func(t *testing.T) {
			t.Parallel()
			r := lookRuntime(t, jit, heap.StepMode{})
			stressRun(t, r, "String(sites(3000) + churn(40))")
			r.heap.CollectMinor()
			stressRun(t, r, "String(sites(50) + churn(3))") // what is young is not reached

			var state strings.Builder
			mem := func(p unsafe.Pointer, n uintptr) {
				if p != nil {
					state.Write(unsafe.Slice((*byte)(p), n))
				}
			}
			slice := func(s any) {
				v := reflect.ValueOf(s)
				fmt.Fprint(&state, v.Len(), ":")
				if v.Len() != 0 {
					mem(v.UnsafePointer(), uintptr(v.Len())*v.Type().Elem().Size())
				}
			}
			sites := func(ics []propCache) {
				slice(ics)
				for i := range ics {
					if p := ics[i].poly; p != nil {
						mem(unsafe.Pointer(p), unsafe.Sizeof(*p))
					}
				}
			}
			all := func() string {
				state.Reset()
				for _, cl := range r.templateTable {
					if cl == nil {
						continue
					}
					cc := cl.closureCode
					mem(unsafe.Pointer(cc), unsafe.Sizeof(*cc))
					sites(cc.ic)
					if cc.fwd != nil {
						sites(cc.fwd[:])
					}
					slice(cc.regCalls)
					mem(unsafe.Pointer(cc.ctorInit), unsafe.Sizeof(initCache{}))
					if cc.regSeen != nil {
						slice(*cc.regSeen)
					}
				}
				for _, s := range r.shapeTable {
					if s == nil {
						continue
					}
					mem(unsafe.Pointer(s), unsafe.Sizeof(*s))
					fmt.Fprint(&state, len(s.more), ";")
					if d := s.side; d != nil {
						mem(unsafe.Pointer(d), unsafe.Sizeof(*d))
						mem(unsafe.Pointer(d.spread), unsafe.Sizeof(spreadLayouts{}))
						if d.info != nil {
							slice(d.info.users)
						}
						if d.programs != nil {
							fmt.Fprint(&state, len(d.programs.byCode))
							for _, p := range d.programs.byCode {
								fmt.Fprint(&state, p.ran)
							}
						}
					}
				}
				fmt.Fprint(&state, r.layoutTables, r.atoms.markGen)
				return state.String()
			}
			before, clean, not := all(), 0, 0
			for table, n := range map[heap.RecordTable]int{heap.RecordTemplate: len(r.templateTable), heap.RecordShape: len(r.shapeTable)} {
				for id := range n {
					if is, ok := r.heap.LookAt(table, uint32(id)); is {
						clean++
					} else if ok {
						not++
					}
				}
			}
			if before != all() {
				t.Error("a look has written something")
			}
			if clean == 0 || not == 0 {
				t.Errorf("%d records clean, %d not: a test of nothing", clean, not)
			}
		})
	}
}

// The last step passes by most records after a look ahead, and finds a name that
// a clean one was given with no word to anyone; told of it, it lets go of it.
func TestLookAheadFindsAnUntoldFill(t *testing.T) {
	t.Parallel()
	for _, told := range []bool{false, true} {
		t.Run(fmt.Sprintf("told %v", told), func(t *testing.T) {
			t.Parallel()
			r := lookRuntime(t, false, heap.StepMode{On: true, Every: 1, Objects: 100000, Hold: 8})
			noGoCycles(t, r)
			stressRun(t, r, "String(sites(300))")
			// An old object that nothing has once the root is let go of.
			v, err := r.Run(compileForTest(t, "({nobody: 1})"))
			if err != nil {
				t.Fatal(err)
			}
			dead := v.Object()
			cell := r.NewHostRoot(v)
			if err := endEveryMark(r); err != nil {
				t.Fatal(err)
			}
			r.heap.ReleaseHostRoot(cell)
			var site *propCache
			for finished, n := r.heap.Steps().Finished, 0; site == nil; n++ {
				if r.heap.CollectMinor(); r.heap.Steps().Finished != finished || n == mostCollections {
					t.Fatalf("no template that has sites is clean after %d minor collections: %+v", n, r.heap.Steps())
				}
				for id, cl := range r.templateTable {
					if cl != nil && len(cl.ic) != 0 && r.heap.WillPassBy(heap.RecordTemplate, uint32(id)) {
						site = &cl.ic[0]
					}
				}
			}
			site.p1 = dead
			if told {
				r.cacheTook(site)
			}
			found := func() (found string) {
				defer func() {
					if p := recover(); p != nil {
						found = fmt.Sprint(p)
					}
				}()
				if err := endMark(r); err != nil {
					t.Fatal(err)
				}
				return ""
			}()
			switch {
			case told && found != "":
				t.Errorf("a panic: %s", found)
			case told && site.p1 == dead:
				t.Error("the site still names what died")
			case !told && !strings.Contains(found, "names what has died"):
				t.Errorf("the planted fault is not found: %q", found)
			}
			if !told {
				r.heap.EndCollections()
			}
			if s := r.heap.Steps(); told && s.Passed < s.Swept {
				t.Errorf("%+v: the last steps pass by few records", s)
			}
		})
	}
}

// What a mark in steps keeps of the caches of functions that have died, not
// knowing of which function a filled site is, goes with the next: a program that
// makes and drops functions has as much left after many marks as after a few.
//
// Where the JIT compiles in the background, not quite: what it learned of the calls of
// one function or two is kept by a flush, unless a collection took the function's code
// (jitState.flush), and which function it is goes by when the compiles end. That comes
// and goes, a few templates in five hundred marks, where a leak adds some in each round.
func TestMarksInStepsStayLevel(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		t.Run(fmt.Sprintf("jit %v", jit), func(t *testing.T) {
			t.Parallel()
			r := lookRuntime(t, jit, heap.StepMode{On: true, Every: 1, Objects: 100000, Hold: 3})
			// What the JIT learned of the functions stays until a cycle of Go's
			// has found them gone, so that a look that went by its count, not by
			// the clock, over so few would take more steps for each mark.
			noGoCycles(t, r)
			flushAge := jitStepFlushForTest(r)
			jitNeverShortForTest(r)
			level := func() int {
				return r.heap.RecordCount(heap.RecordTemplate) + r.heap.RecordCount(heap.RecordShape)
			}
			// mark runs until a mark has ended, and script or not between its steps.
			mark := func(script bool) {
				was := r.heap.Steps().Finished
				if err := collectUntil(r, func() {
					if script {
						stressRun(t, r, "String(churn(60) + sites(60))")
					}
					r.heap.CollectMinor()
				}, func() bool { return r.heap.Steps().Finished != was }); err != nil {
					t.Fatal(err)
				}
			}
			// left is what there is once what was made has had marks of its own, with
			// nothing made meanwhile, and the JIT has let go of what it kept for the
			// functions' next run (traceJITKeptTemplates): that goes by the program's
			// time, which stands still in a test, and under QJS_JIT_STRESS, where
			// every function has code from its first call, it is over a thousand.
			left := func() int {
				for range 4 {
					if r.jitCounting() {
						// Without the JIT a turn's end is for the caches of what has not
						// run while Go's collector, which other tests drive, made two
						// cycles (idleLook), and they may go with it or not.
						flushAge()
						stressRun(t, r, "'the turn of the host'")
					}
					mark(false)
				}
				return level()
			}
			// open is the least there is over ten marks, as each ends, and the most.
			// That moves by the clock and says little: what is made while a mark is
			// open lives to its end, and by how long its steps take a mark is open
			// for one of the script's runs or for more, each of which makes about as
			// much as is there for good.
			open := func() (least, most int) {
				least = math.MaxInt
				for i := range 10 {
					if i%5 == 0 {
						// The program's time goes by: what makes the functions is
						// compiled again, from what it knows of those it called
						// last, whose code is parked by then.
						flushAge()
					}
					mark(true)
					least, most = min(least, level()), max(most, level())
				}
				return least, most
			}
			open()
			first := left()
			_, most := open()
			least, counts := 0, []int{first}
			// What is kept has been seen to rise in four rounds running, and a leak in
			// all: few runs go past the second.
			const rounds = 9
			background := r.JITBackground()
			for len(counts) == 1 || background && len(counts) < rounds && counts[len(counts)-1] > counts[len(counts)-2] {
				for range 4 {
					least, _ = open()
				}
				counts = append(counts, left())
			}
			switch {
			case !background && counts[1] != first:
				t.Errorf("%d templates and layouts are left after ten marks, %d after fifty more", first, counts[1])
			case len(counts) == rounds && counts[rounds-1] > counts[rounds-2]:
				t.Errorf("templates and layouts left after ten marks, and after forty more each time: %d: they grow", counts)
			}
			if least > 2*most {
				t.Errorf("%d templates and layouts at the most as a mark ends, %d at the least forty marks later: they grow", most, least)
			}
			t.Logf("%d left; %d at the most as a mark ends, then %d at the least; %+v", counts, most, least, r.heap.Steps())
		})
	}
}

// The last step reads the sites again that were filled while the mark was open
// (traceFilledCaches), and keeps no layout for them that is one object's own,
// where that object is dead: no other will have it. A site that had met a class
// kept its prototype's so, and with it what the class's methods had captured, for
// one collection more.
func TestLastStepKeepsNoObjectsOwnLayout(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{
		heapChecks: &heap.Checks{Poison: true}, heapSteps: &heap.StepMode{On: true, Every: 1, Objects: 1 << 20, Hold: 1 << 20}}})
	stressRun(t, r, `function f(o) { return o.a } f({ a: 1 }); var gone = (class { m() {} }).prototype; ""`)
	global := func(name string) Value {
		v, err := r.GetProp(Obj(r.global), r.atoms.intern(name))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	// In a call of its own, for a reference left on the stack keeps the object.
	own := func() *shape { return r.ownLayout(global("gone").Object()) }()
	if !own.unique || own.recordID == 0 {
		t.Fatalf("the prototype's layout is %s, with the number %d: not its own", own.describe(), own.recordID)
	}
	r.heap.CollectMajor()
	stressRun(t, r, `gone = null; ""`)
	r.heap.CollectMinor()
	if !r.heap.MarkOpen() || own.recordDead {
		t.Fatalf("a mark is open: %v, the layout is dead: %v", r.heap.MarkOpen(), own.recordDead)
	}
	site := &r.objFn(global("f").Object()).closure.ic[0]
	site.shape = own // as a receiver's: what the site gives objects may be no object's own
	r.cacheTook(site)
	r.heap.CollectMinor()
	r.heap.RequestMark() // which ends the one that is open
	r.heap.Safepoint()
	if r.heap.MarkOpen() {
		t.Fatal("the mark is open still")
	}
	if !own.recordDead || site.shape == own {
		t.Errorf("the layout of an object that is dead has died: %v; the site names it: %v", own.recordDead, site.shape == own)
	}
}

// eachSiteForTest gives f the property caches of cc.
func eachSiteForTest(cc *closureCode, f func(*propCache)) {
	for i := range cc.ic {
		f(&cc.ic[i])
	}
	if cc.fwd != nil {
		for i := range cc.fwd {
			f(&cc.fwd[i])
		}
	}
}

// What the functions' sites hold is the same after a look ahead as before it: a site
// names layouts that the mark has not reached then, and forgets those that have died
// at the mark's end, not before.
func TestLookAheadLosesNoCacheEntry(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		t.Run(fmt.Sprintf("jit %v", jit), func(t *testing.T) {
			t.Parallel()
			r := lookRuntime(t, jit, heap.StepMode{On: true, Every: 1, Objects: 1 << 20, Hold: 1 << 20})
			noGoCycles(t, r)
			// Classes that nothing has any more, whose instances a site has met, and which
			// are old by then, so that no minor collection finds them dead.
			for i, src := range []string{`var kept = []; function read(o) { return o.v }`, 1: `(() => { class C { v = 1 } kept.push(new C()); read(kept[0]) })()`,
				2: `(() => { class C { w = 1; v = 2 } kept.push(new C()); read(kept[1]) })()`, 3: `(() => { class C { u = 1; v = 2 } kept.push(new C()); read(kept[2]) })()`} {
				if _, err := r.Run(compileForTest(t, src)); err != nil {
					t.Fatal(i, err)
				}
			}
			r.heap.CollectMajor()
			stressRun(t, r, "kept = null; String(sites(60))")
			held := func() (names map[*closureCode][]*shape, n int) {
				names = map[*closureCode][]*shape{}
				for _, cl := range r.templateTable {
					if cl == nil {
						continue
					}
					eachSiteForTest(cl.closureCode, func(c *propCache) {
						c.shapes(func(sh *shape) {
							if sh != nil && sh != noShape {
								names[cl.closureCode], n = append(names[cl.closureCode], sh), n+1
							}
						})
					})
				}
				return names, n
			}
			looked := func() bool {
				for id := range r.templateTable {
					if r.heap.WillPassBy(heap.RecordTemplate, uint32(id)) {
						return true
					}
				}
				return false
			}
			r.heap.CollectMinor() // which opens the mark, and frees what is young
			if !r.heap.MarkOpen() || looked() {
				t.Fatal("the look is over in the pause that opens the mark: a test of nothing")
			}
			before, n := held()
			for i := 0; !looked(); i++ {
				if i == 1000 {
					t.Fatal("no look ahead ends")
				}
				r.heap.CollectMinor()
			}
			after, left := held()
			if n == 0 || left != n || !reflect.DeepEqual(before, after) {
				t.Errorf("the sites name %d layouts after the look, %d before it", left, n)
			}
			r.heap.CollectMajor()
			if _, end := held(); end >= n {
				t.Errorf("the sites name %d layouts once the mark is over, of %d: none of them died, a test of nothing", end, n)
			}
		})
	}
}

// The string constants are looked at ahead as well: one that nothing has is gone
// after the last step, one that a function has stays, and one that dies untold is
// found.
func TestLookAheadAtConstants(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		t.Run(fmt.Sprintf("plant %v", plant), func(t *testing.T) {
			t.Parallel()
			r := lookRuntime(t, false, heap.StepMode{On: true, Every: 1, Objects: 100000, Hold: 8})
			noGoCycles(t, r)
			if _, err := r.Run(compileForTest(t, "var held = () => 'a constant that lives'; held()")); err != nil {
				t.Fatal(err)
			}
			func() {
				scope := r.heap.OpenHandleScope()
				defer r.heap.CloseHandleScope(scope)
				for i := range 50 {
					r.heap.PinRef(heap.Ref(r.constString(fmt.Sprintf("a constant that dies %d", i))))
				}
				if err := endEveryMark(r); err != nil {
					t.Fatal(err)
				}
			}()
			r.looked = tablesLook{}
			if err := collectUntil(r, r.heap.CollectMinor, func() bool { return r.looked.done }); err != nil {
				t.Fatal(err)
			}
			if n := len(r.looked.consts); n < 50 || n > len(r.strConsts)-1 {
				t.Errorf("the look leaves %d of %d constants to the last step", n, len(r.strConsts))
			}
			if plant {
				r.looked.consts = nil
			}
			found := func() (found string) {
				defer func() {
					if p := recover(); p != nil {
						found = fmt.Sprint(p)
						r.heap.EndCollections()
					}
				}()
				if err := endMark(r); err != nil {
					t.Fatal(err)
				}
				return ""
			}()
			if plant {
				if !strings.Contains(found, "nobody told the last step") {
					t.Errorf("the planted fault is not found: %q", found)
				}
				return
			}
			if found != "" {
				t.Fatal(found)
			}
			for k := range r.strConsts {
				if strings.HasPrefix(k, "a constant that dies") {
					t.Errorf("%q is still there", k)
				}
			}
			if r.strConsts["a constant that lives"] == 0 {
				t.Error("the constant of a function is gone")
			}
		})
	}
}

// toldCase is a store into one of a function's caches after the look ahead: fn is the
// function, warm what fills its caches before the mark, first what runs after the
// look, and store what makes the store the case is of. All is one turn, whose end
// lets go of call caches.
type toldCase struct {
	name, fn, warm, first, store string
	dies                         bool // what the site is given dies in the same mark: another check may find it first
	// note, if set, is what the script's note() does: a store no program makes with a
	// layout that can die, told of or not. where is then what the check says of it.
	note  func(r *Runtime, cc *closureCode, told bool)
	where string
}

var toldCases = []toldCase{
	{"a property site", "read",
		`function read(o) { return o.x } const kept = [{x: 1}, {x: 1, y: 2}]; for (let i = 0; i < 60; i++) read(kept[0])`,
		``, `kept.push({w: 1, x: 3}); read(kept[2]) + read(kept[2]) + read(kept[1])`, false, nil, ""},
	{"a call of one template's functions", "call",
		`function make(k) { return function (x) { let s = k; for (let i = 0; i < 2; i++) s += x; return s } }
		const kept = [make(1), make(2), make(3)]; function call(f) { return f(3) } for (let i = 0; i < 60; i++) call(kept[0])`,
		`call(kept[1])`, `call(kept[2])`, false, nil, ""},
	{"a construction", "build",
		`function F(v) { this.v = v } function G(v) { this.w = v } function build(C) { return new C(1) } for (let i = 0; i < 60; i++) { build(F); new G(2) }`,
		``, `build(G); build(G).w`, false, nil, ""},
	{"a construction whose function got another layout", "build",
		`function F(v) { this.v = v } function build() { return new F(1) } for (let i = 0; i < 60; i++) build()
		const P = {}; function other(v) {} Object.setPrototypeOf(other, P)`,
		``, `Object.setPrototypeOf(F, P); build(); build().v`, false, nil, ""},
	{"a construction whose function got a layout that dies", "build",
		`function F(v) { this.v = v } function build() { return new F(1) } for (let i = 0; i < 60; i++) build()`,
		``, `Object.setPrototypeOf(F, {}); build(); Object.setPrototypeOf(F, {})`, true, nil, ""},
	{"an empty array's site", "empty", `function empty() { return [] } empty()`, ``, `note()`, true, noteOtherArrays, `the empty array's site 0 of "empty"`},
}

// noteOtherArrays has the first empty array of cc note the layout of the arrays of a
// prototype that nothing holds.
func noteOtherArrays(r *Runtime, cc *closureCode, told bool) {
	if len(cc.arraySites()) == 0 {
		arraySiteNew[struct{}](cc, 0, 0)
	}
	site, sh := cc.arraySites()[0], r.rootFor(ClassArray, r.newObj(r.proto.array, ClassObject))
	r.layoutNumber(sh)
	if told {
		site.noteLayout(r, cc, sh)
	} else {
		site.shapeID = sh.recordID
	}
}

// run runs c in r: past() goes on to where the look ahead of a mark in steps is done
// and has found fn's template clean, and end() ends the mark. Where told is false the
// lists of the last step are dropped before the store and after it, as where the
// store tells nobody. It returns the panic of the end of the mark, or "".
func (c *toldCase) run(t *testing.T, r *Runtime, told bool) (found string) {
	t.Helper()
	noGoCycles(t, r)
	define := func(name string, f func() error) {
		fn := r.NewFunction(name, 0, func(*Runtime, Value, []Value) (Value, error) { return Undefined, f() })
		if err := r.SetProp(Obj(r.Global()), r.Intern(name), fn); err != nil {
			t.Fatal(err)
		}
	}
	define("past", func() error {
		fn := r.objFn(r.objGetOwn(r.global, r.atoms.intern(c.fn)).value().Object()).closure
		collectBelow(r, r.heap.CollectMinor)
		for was, n := r.heap.Steps().Finished, 0; !r.heap.WillPassBy(heap.RecordTemplate, fn.recordID); n++ {
			if collectBelow(r, r.heap.CollectMinor); r.heap.Steps().Finished > was+3 || n == mostCollections {
				return fmt.Errorf("no look ahead found %s clean in %d minor collections: %+v", c.fn, n, r.heap.Steps())
			}
		}
		return nil
	})
	if c.note != nil {
		define("note", func() error {
			c.note(r, r.objFn(r.objGetOwn(r.global, r.atoms.intern(c.fn)).value().Object()).closure.closureCode, told)
			return nil
		})
	}
	define("drop", func() error {
		if !told && c.note == nil {
			r.young.props, r.young.calls, r.filled = nil, nil, filledCaches{}
		}
		return nil
	})
	define("end", func() error {
		defer func() {
			if p := recover(); p != nil {
				found = fmt.Sprint(p)
				r.heap.EndCollections()
			}
		}()
		was := r.heap.Steps().Finished
		return collectUntil(r, func() { collectBelow(r, r.heap.CollectMinor) }, func() bool { return r.heap.Steps().Finished != was })
	})
	stressRun(t, r, c.warm+"\n; past(); "+c.first+"; drop(); "+c.store+"; drop(); end()")
	return found
}

// testToldStores makes each case's store in the runtimes of new after the look ahead,
// and ends the mark: nobody finds fault with it. Made again and told to nobody, it is
// found, though what it names has not died (heap's checkNames), but where elsewhere has
// the case: its store is not into the site.
func testToldStores(t *testing.T, new func(t *testing.T) *Runtime, elsewhere ...string) {
	for _, c := range toldCases {
		for _, told := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/told %v", c.name, told), func(t *testing.T) {
				t.Parallel()
				switch found := c.run(t, new(t), told); {
				case told && found != "":
					t.Errorf("a store that tells is found fault with: %s", found)
				case !told && slices.Contains(elsewhere, c.name):
				case !told && !strings.Contains(found, "nobody told of") && (!c.dies || found == ""):
					t.Errorf("a store that tells nobody is not found: %q", found)
				case !told && !strings.Contains(found, c.where):
					t.Errorf("the check says %q, and not %q", found, c.where)
				}
			})
		}
	}
}

// Each way that Go's handlers and the native ones fill a function's caches is told of,
// so that the last step looks at them, and one that is not is found, whatever becomes
// of what it names. A construction whose function had been given another layout wrote
// that into its site and told nobody.
func TestLookAheadToldOfStores(t *testing.T) {
	t.Parallel()
	for name, native := range map[string]testSwitch{"the Go table": switchOff, "native handlers": switchOn} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testToldStores(t, func(t *testing.T) *Runtime { return toldRuntime(t, Config{}, testConfig{native: native}) })
		})
	}
}

// The site of an empty array literal notes the layout that arrays start with and tells
// nobody: the mark has reached it by the look (heap's noteReached). It is that one
// whatever a script has done to Array.prototype meanwhile.
func TestLookAheadLetsTheArraysLayoutPass(t *testing.T) {
	t.Parallel()
	const p = `Object.setPrototypeOf(Array.prototype, {}); `
	for _, store := range []string{`empty()`, p + `empty()`, `Array.prototype.more = 1; empty()`, p + `[1]; ` + p + `empty(); ` + p + `[2]`} {
		c := toldCase{name: "an empty array", fn: "empty", warm: `function empty() { return [] }`, store: store}
		if found := c.run(t, toldRuntime(t, Config{}, testConfig{}), true); found != "" {
			t.Errorf("%s: %s", store, found)
		}
	}
}

// toldRuntime is a runtime whose marks go on by the test's minor collections alone.
func toldRuntime(t *testing.T, cfg Config, test testConfig) *Runtime {
	t.Helper()
	test.heapChecks = &heap.Checks{Poison: true}
	test.heapSteps = &heap.StepMode{On: true, Every: 1, Objects: 100000, Hold: 8}
	cfg.test = &test
	return newTestRuntime(t, cfg)
}
