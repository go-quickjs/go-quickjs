package vm

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// stackCounts is how many objects each stack of s allocated, by the names and
// lines of its frames, the innermost first, but for what the host made.
func stackCounts(s *HeapSampler) map[string]float64 {
	p := s.Profile(false)
	m := map[string]float64{}
	for _, t := range p.Stacks {
		var b strings.Builder
		for i, at := range t.Stack {
			if i != 0 {
				b.WriteByte(' ')
			}
			f := &p.Frames[at]
			fmt.Fprintf(&b, "%s:%d", f.Name, f.Line)
		}
		m[b.String()] += t.AllocObjects
	}
	delete(m, "(host):0")
	return m
}

// collectAsHost collects as a host's call of the public API does: also where no
// collection reads the goroutine's stack, and one under a function of a test's,
// which may hold what it likes, would not be made (mayCollect).
func collectAsHost(r *Runtime) {
	g := r.EnterEntry(true, nil)
	defer g.Exit()
	r.GC()
	g.Complete()
}

func runForTest(t testing.TB, r *Runtime, src string) {
	t.Helper()
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
}

// heapStackPrograms allocate in ways of their own, each some objects an
// iteration of work's loop: want has the stacks below work's, and how many
// objects each makes. jit has what differs in the optimizing tier's code. A line
// is that of the last instruction, up to the one that allocates, whose place the
// line table has: one that cannot throw is not in it.
var heapStackPrograms = []struct {
	name, src string
	want, jit map[string]float64
}{
	{"leaves", `
function C(){ this.a = 1; this.b = 2; }
function leafNew(){ return new C(); }
function leafLit(){
  let q = 1;
  return {x: q, y: 2}; }
function leafArr(i){ return [i, 2, 3]; }
function leafClos(i){ return () => i; }
function mid(f, i){
  return f(i); }
function work(n){ for (let i = 0; i < n; i++) { mid(leafNew, i);
 mid(leafLit, i);
 mid(leafArr, i);
 mid(leafClos, i); } }`,
		map[string]float64{"leafNew:3 mid:10 work:11": 1, "leafLit:6 mid:10 work:12": 1, "leafArr:7 mid:10 work:13": 2, "leafClos:8 mid:10 work:14": 2},
		// Pools: one of a site, whichever way the loop came to it.
		map[string]float64{"leafNew:3 mid:10 work:11": 1, "leafLit:6 mid:10 work:11": 1, "leafArr:7 mid:10 work:11": 2, "leafClos:8 mid:10 work:14": 2}},
	{"strings", `
function cat(a, b){
  return a + b; }
function num(i){
  return "" + i; }
function sub(s){
  return s.slice(2, 40); }
function spl(s){
  return s.split(","); }
function work(n){ for (let i = 0; i < n; i++) {
  cat("abcdefghijklmnopq", "mnop");
  num(i + 1000);
  sub("abcdefghijabcdefghijabcdefghijabcdefghijabcdefghij");
  spl("a,b"); } }`,
		map[string]float64{"cat:3 work:11": 1, "num:5 work:12": 1, "sub:7 work:13": 1, "split:0 spl:9 work:14": 2},
		map[string]float64{"cat:3 work:11": 1, "num:5 work:12": 1, "sub:7 work:13": 1, "spl:9 work:14": 2}},
	{"bigints", `
function big(x){
  return x * 12345678901234567890n; }
function work(n){ for (let i = 0; i < n; i++) {
  big(12345678901234567890n); } }`,
		map[string]float64{"big:3 work:5": 1}, nil},
	{"calls", `
class B { constructor(){
  this.x = {}; } }
class D extends B { constructor(){ super();
  this.y = []; } }
function rest(...a){ return a; }
function args(){
  return arguments; }
function create(p){
  return Object.create(p); }
const p = {};
function work(n){ for (let i = 0; i < n; i++) {
  new D();
  rest(i);
  args(i);
  create(p); } }`,
		map[string]float64{"B:3 D:4 work:13": 1, "D:5 work:13": 1, "work:13": 1, "rest:6 work:14": 2, "args:7 work:15": 2, "create:10 work:16": 1}, nil},
	{"generators", `
function* g(){
  yield {a: 1};
  yield {b: 2}; }
function gen(){
  for (const x of g()) {} }
function work(n){ for (let i = 0; i < n; i++) {
  gen(); } }`,
		// Without the loop's cursor, which the first of them makes and the others take
		// again (lastGenCursor). In optimized code each generator has room for one.
		map[string]float64{"g:3 next:0 gen:6 work:8": 1, "g:4 next:0 gen:6 work:8": 1, "gen:6 work:8": 3},
		map[string]float64{"g:3 gen:6 work:8": 1, "g:4 gen:6 work:8": 1, "gen:6 work:8": 4}},
	{"built-ins", `
function mapMake(){
  return new Map([[1, 2]]); }
function cb(){
  return [1, 2, 3].map(x => ({x})); }
function re(s){
  return /(b)(c)/.exec(s); }
function work(n){ for (let i = 0; i < n; i++) {
  mapMake();
  cb();
  re("abcd"); } }`,
		map[string]float64{"mapMake:3 work:9": 3, "Map:0 mapMake:3 work:9": 4, ":5 map:0 cb:5 work:10": 3, "map:0 cb:5 work:10": 2, "cb:5 work:10": 2, "re:7 work:11": 3},
		map[string]float64{"mapMake:3 work:9": 3, "Map:0 mapMake:3 work:9": 4, ":5 cb:5 work:10": 3, "cb:5 work:10": 3, "re:7 work:11": 3}},
	// Calls of functions and of built-ins that call back by turns.
	{"turns", `
const two = [2, 1], big = {valueOf(){
  return {}, 7; }};
function down(i){
  return i > 0 ? down(i - 1) : {i}; }
function cmp(a, b){
  return {a}, a - b; }
function work(n){ for (let i = 0; i < n; i++) {
  down(2);
  two.sort(cmp);
  down(1);
  +big;
  down(3); } }`,
		map[string]float64{"down:5 down:5 down:5 work:9": 1, "cmp:7 sort:0 work:10": 1, "down:5 down:5 work:11": 1, "valueOf:3 work:12": 1, "down:5 down:5 down:5 down:5 work:13": 1}, nil},
}

// Each allocation is its own function's, also where the function has no frame of
// Go's: not made of the handlers' record yet, or inlined in another's code. Read
// from Go's frames alone, a leaf's objects went to whichever function had run at
// that depth before, and all that optimized code made to the function that Go had
// entered it by.
func TestHeapSamplerStacks(t *testing.T) {
	t.Parallel()
	// The generators' cursors are counted as a heap that poisons makes them, where a
	// loop does not always take the last one again (Runtime.cursorTurn).
	setTestSwitch(t, func(c *testConfig) {
		checks := heapChecksDefault
		checks.Poison, checks.Leaves = true, false
		c.heapChecks = &checks
	})
	const n = 1000
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			nativeForTest(t, native)
			for _, p := range heapStackPrograms {
				t.Run(p.name, func(t *testing.T) {
					t.Parallel()
					r := newTestRuntime(t, Config{})
					runForTest(t, r, p.src)
					s := r.SampleHeap(HeapSamplerConfig{})
					runForTest(t, r, fmt.Sprintf("work(%d)", n))
					got, want, main := stackCounts(s), p.want, " <main>:1"
					if len(r.nativeCtxs) == 0 {
						// The Go table's handlers note no pc where they need none.
						got, want, main = withoutLines(got), withoutLines(want), " <main>"
					}
					checkStacks(t, got, want, main, n, 8, 8)
				})
			}
		})
	}
}

// withoutLines is m by functions alone.
func withoutLines(m map[string]float64) map[string]float64 {
	return without(regexp.MustCompile(`:\d+`), m)
}

// without is m with what re matches taken out of the stacks.
func without(re *regexp.Regexp, m map[string]float64) map[string]float64 {
	out := map[string]float64{}
	for k, n := range m {
		out[re.ReplaceAllString(k, "")] += n
	}
	return out
}

// checkStacks checks that got has n times what want has, called by main, each to
// within off, and no stack else of more than few.
func checkStacks(t *testing.T, got, want map[string]float64, main string, n, off, few float64) {
	t.Helper()
	left := maps.Clone(got)
	for k, per := range want {
		k += main
		if math.Abs(got[k]-per*n) > off {
			countErrorf(t, "%s: %v objects, want %v", k, got[k], per*n)
		}
		delete(left, k)
	}
	for k, c := range left {
		if c > few {
			countErrorf(t, "%s: %v objects, want none", k, c)
		}
	}
}

// Two samplers of one runtime, of other rates, see what each would alone, and
// one's end is not the other's.
func TestHeapSamplersApart(t *testing.T) {
	t.Parallel()
	const src = `var kept = []; function f(n){ for (let i = 0; i < n; i++) kept.push({i}); }`
	alone := func(seed uint64) *HeapProfile {
		r := newTestRuntime(t, Config{})
		noGoCycles(t, r)
		runForTest(t, r, src)
		s := r.SampleHeap(HeapSamplerConfig{Rate: 1000, seed: seed})
		runForTest(t, r, "f(5000)")
		runForTest(t, r, "f(5000)")
		return s.Profile(true)
	}
	want := alone(7)
	r := newTestRuntime(t, Config{})
	noGoCycles(t, r)
	runForTest(t, r, src)
	s := r.SampleHeap(HeapSamplerConfig{Rate: 1000, seed: 7})
	other := r.SampleHeap(HeapSamplerConfig{})
	runForTest(t, r, "f(5000)")
	other.Stop()
	n := stackCounts(other)["f:1 <main>:1"]
	runForTest(t, r, "f(5000)")
	if got := stackCounts(other)["f:1 <main>:1"]; got != n || n < 5000 {
		t.Errorf("the sampler stopped has %v objects, and had %v", got, n)
	}
	other.Stop() // again: nothing
	if got := s.Profile(true); !slices.Equal(got.Samples, want.Samples) || len(want.Samples) < 100 {
		t.Errorf("%d samples beside another sampler, %d alone, or not the same", len(got.Samples), len(want.Samples))
	}
}

// A script does the same sampled as not: as many collections, as many frames
// made, the same answer.
func TestHeapSamplerChangesNothing(t *testing.T) {
	t.Parallel()
	const src = `
function leaf(i){ return {i, s: "s" + i}; }
function rec(n){ return n ? [rec(n - 1), leaf(n)] : leaf(0); }
var sum = 0;
for (let i = 0; i < 20000; i++) sum += JSON.stringify(rec(i % 20)).length;
sum`
	run := func(cfg *HeapSamplerConfig) (string, uint64) {
		r := newTestRuntime(t, Config{})
		noGoCycles(t, r)
		if cfg != nil {
			r.SampleHeap(*cfg)
		}
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(v.Number()), r.heap.GCCycles()
	}
	want, cycles := run(nil)
	for _, rate := range []uint64{0, 1, 512, 512 << 10} {
		if got, n := run(&HeapSamplerConfig{Rate: rate}); got != want {
			t.Errorf("rate %d: %s, %s unsampled", rate, got, want)
		} else if n != cycles {
			countErrorf(t, "rate %d: %d collections, %d unsampled", rate, n, cycles)
		}
	}
}

// A stack is kept to the depth asked for, its innermost frames.
func TestHeapSamplerDepth(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	runForTest(t, r, "function f(n){ return n ? f(n - 1) + 0 : [1]; }")
	s := r.SampleHeap(HeapSamplerConfig{Depth: 3})
	all := r.SampleHeap(HeapSamplerConfig{})
	runForTest(t, r, "f(200)")
	for _, x := range []struct {
		s    *HeapSampler
		want int
	}{{s, 3}, {all, 128}} {
		deepest := 0
		for _, st := range x.s.Profile(false).Stacks {
			deepest = max(deepest, len(st.Stack))
		}
		if deepest != x.want {
			t.Errorf("the deepest stack has %d frames, want %d", deepest, x.want)
		}
	}
}

// A deep recursion costs each of its samples as many steps as it has frames, and
// no more, and its stacks are whole.
func TestHeapSamplerDeepStacks(t *testing.T) {
	t.Parallel()
	const src = `var kept = [];
function f(n){
  let s = 0;
  if (n > 0) { [n].forEach(() => { s = f(n - 1); }); return s; }
  for (let i = 0; i < 300; i++) kept[i] = [i];
  return s; }`
	for _, jit := range []bool{false, true} {
		for _, depth := range []int{100, 1200} {
			r := newTestRuntime(t, Config{JIT: jit})
			runForTest(t, r, src)
			if jit {
				runForTest(t, r, "for (let i = 0; i < 3000; i++) f(5)")
			}
			s := r.SampleHeap(HeapSamplerConfig{Depth: 1 << 16})
			runForTest(t, r, fmt.Sprintf("f(%d)", depth))
			looked, frames, deepest := r.heapProf.walk.looked, 0.0, 0
			p := s.Profile(false)
			for _, st := range p.Stacks {
				frames += st.AllocObjects * float64(len(st.Stack))
				n := 0
				for _, at := range st.Stack {
					if p.Frames[at].Name != "forEach" { // which has none where the JIT has made its loop f's
						n++
					}
				}
				deepest = max(deepest, n)
			}
			// f and its callback, and f(0) and the script's top level.
			if want := 2*depth + 2; deepest != want {
				t.Errorf("JIT %v: the deepest stack of f(%d) has %d functions of the script's, want %d", jit, depth, deepest, want)
			}
			if float64(looked) > 4*frames {
				t.Errorf("JIT %v: %d looks for the %.0f frames of f(%d)'s samples", jit, looked, frames, depth)
			}
		}
	}
}

// Stacks that nothing in use has are let go of once there are many, and what
// they allocated is counted still.
func TestHeapSamplerStacksBounded(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	s := r.SampleHeap(HeapSamplerConfig{Rate: 1})
	var most int
	for i := range 40 {
		// Each function is on a line of its own: 1,000 stacks a script.
		var b strings.Builder
		for k := range 1000 {
			fmt.Fprintf(&b, "(function f%d(){ return [%d]; })();\n", i, k)
		}
		runForTest(t, r, b.String())
		r.GC()
		most = max(most, s.stacks.count())
	}
	if most > 3*stacksLeast {
		t.Errorf("%d stacks were kept", most)
	}
	if n := len(s.stacks.frames); n > 3*2*stacksLeast {
		t.Errorf("%d frames are kept", n)
	}
	total := 0.0
	for k, n := range stackCounts(s) {
		if strings.HasPrefix(k, "f") || k == "(other stacks):0" {
			total += n
		}
	}
	// An array, its elements, for each function that ran, and no more than
	// what the scripts make besides.
	if total < 80000 || total > 200000 {
		t.Errorf("%v objects were counted", total)
	}
	if n := stackCounts(s)["(other stacks):0"]; n < 40000 {
		t.Errorf("%v objects are of the stacks let go of", n)
	}
}

// A profile holds no function: code that a host evaluates and drops goes.
func TestHeapSamplerHoldsNoFunction(t *testing.T) {
	// Serial: forces collections.
	r := newTestRuntime(t, Config{})
	s := r.SampleHeap(HeapSamplerConfig{})
	w := func() weak.Pointer[bytecode.Function] {
		fn := compileForTest(t, "(function once(){ return {}; })()")
		if _, err := r.Run(fn); err != nil {
			t.Fatal(err)
		}
		return weak.Make(fn)
	}()
	s.Stop()              // which leaves what it had, a client's to ask for
	runForTest(t, r, "1") // what the runtime keeps of the last script
	for range 20 {
		collectAsHost(r)
		runtime.GC()
		if w.Value() == nil {
			break
		}
	}
	if w.Value() != nil {
		t.Error("the script's function is held")
	}
	if n := stackCounts(s)["once:1 <main>:1"]; n == 0 {
		t.Error("the script's stack is gone")
	}
}

// The tree has a function once under each that called it, whichever lines the
// calls are on.
func TestHeapProfileTree(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	runForTest(t, r, "function leaf(){ return []; }\nfunction a(){ leaf();\n leaf(); }\nfunction b(){ leaf(); }")
	s := r.SampleHeap(HeapSamplerConfig{})
	runForTest(t, r, "a();\nb();")
	p := s.Profile(false)
	tree := p.Tree()
	objects := make([]float64, len(tree.Nodes))
	for i := range p.Stacks {
		objects[tree.Of[i]] += p.Stacks[i].AllocObjects
	}
	var text func(at int) string
	text = func(at int) string {
		var kids []string
		for _, k := range tree.Nodes[at].Children {
			kids = append(kids, text(k))
		}
		slices.Sort(kids)
		name := "root"
		if f := tree.Nodes[at].Frame; f >= 0 {
			name = fmt.Sprintf("%s@%d", p.Frames[f].Name, p.Frames[f].StartLine)
		}
		if len(kids) == 0 {
			return fmt.Sprintf("%s=%v", name, objects[at])
		}
		return name + "(" + strings.Join(kids, " ") + ")"
	}
	if got := text(0); !strings.Contains(got, "<main>@1(a@2(leaf@1=2) b@4(leaf@1=1))") {
		t.Errorf("the tree is %s", got)
	}
}

// A runtime closed is sampled no more, and what was found stays.
func TestHeapSamplerClosed(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	s := r.SampleHeap(HeapSamplerConfig{})
	runForTest(t, r, "function f(){ return {}; } f()")
	r.Close()
	r.ReleaseClosed()
	if n := stackCounts(s)["f:1 <main>:1"]; n != 1 {
		t.Errorf("%v objects, want 1", n)
	}
	s.Stop()
	if r.SampleHeap(HeapSamplerConfig{}) != nil {
		t.Error("a closed runtime was sampled")
	}
	if u := r.HeapUsage(); u != (HeapUsage{}) {
		t.Errorf("a closed runtime uses %+v", u)
	}
}

// An object is sampled at the line of the literal that makes it, by the native
// handlers and by Go's, though no instruction of that line runs code or throws.
func TestHeapSampleOfALiteral(t *testing.T) {
	t.Parallel()
	const src = `function f(o, n) {
	let s = 0, x;
	for (let i = 0; i < n; i++) {
		s += o.y;
		x =
			{ a: i };
		s += o.y;
		x =
			[];
		s += o.y;
		x =
			[1, 2];
		s += o.y;
		x =
			[i];
	}
	return x;
}
f({ get y() { return 1 } }, 50)`
	for _, native := range []bool{true, false} {
		r := newTestRuntime(t, Config{}.withNative(native))
		s := r.SampleHeap(HeapSamplerConfig{Rate: 1})
		runForTest(t, r, src)
		p := s.Profile(false)
		at := map[int32]float64{}
		for _, st := range p.Stacks {
			if f := p.Frames[st.Stack[0]]; f.Name == "f" {
				at[f.Line] += st.AllocObjects
			}
		}
		if len(at) != 4 || at[6] < 50 || at[9] < 50 || at[12] < 50 || at[15] < 50 {
			t.Errorf("native=%v: objects of f by line %v, want 50 at least at 6, 9, 12 and 15, and at no other", native, at)
		}
	}
}
