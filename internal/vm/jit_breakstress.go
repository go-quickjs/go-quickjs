//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitBreaks is QJS_JIT_STRESS's break=N in a runtime: at about every Nth
// place script may run above levels waiting in native code, the code of one
// or all of them is broken as a dependency's break breaks it (jitDepsBreak),
// by a dependency of the switch's own each code has (depend), so that the
// levels must leave where their calls return, and be answered for once. It
// then checks what no answer shows: that no code goes on past a call it is
// broken at (mir.Options' CheckBroken), and that an answer Go left for an
// exit (jitState's regPending) is that exit's, in the frame that left.
//
// Which visits break follows from N and from the visits before them, and
// from nothing of the process's, so that a runtime that makes the same visits
// makes the same breaks. What the visits are depends on when the collector
// runs (GOGC=off, and gc=M).
//
// Everything it does is by hooks of the runtime's jitTestConfig, nil
// without it.
type jitBreaks struct {
	// n is break's N and gc gc's M, all that a test sets, beside levels
	// and its hooks, in a jitTestConfig: each runtime made with it has a jitBreaks of its
	// own (jitBreakStart).
	n, gc uint64
	// onBreach is given what a check found, in place of the panic.
	onBreach func(what string)
	// onBroke is told of each code broken and which level of it is the
	// innermost, from 0, the top's.
	onBroke func(name string, level int)
	// visits counts the places come to, by where; breaks the visits that
	// broke code, and turn which levels the next breaks.
	visits [jitBreakPlaces]uint64
	broke  [jitBreakPlaces]uint64
	all    uint64
	turn   uint64
	// codes is the codes broken; sent the levels sent to their exits.
	codes, sent uint64
	// checks counts the looks at the pending answer, asked the broken
	// codes whose words were read.
	checks, asked uint64
	// last says the last break: its visit, place and function.
	last string
	deps map[weak.Pointer[jitRegEntry]]*jitDeps
	// words is the broken codes' words not yet read for good, with what
	// broke each: apart, as they are read once more where the runtime is
	// gone, which nothing here may keep.
	words *jitBrokenWords
	// levels is how many levels a visit looks at, the innermost:
	// jitBreakLevels where a test sets none.
	levels int
	busy   bool
	held   bool
	// ops is the call of Go each level made last, by its operands' first;
	// waits counts the levels broken by what each waited on.
	ops   map[uintptr]jitBreakOp
	waits map[string]uint64
	// kinds counts the visits by place and by what the innermost level
	// that may be broken waited on, each kind broken at every nth of its
	// own, so that no frequent kind takes the rare ones' turns.
	kinds map[jitBreakKind]uint64
	// rnd is the state of the numbers the turns are drawn from, n's.
	rnd  uint32
	told jitBreakCounts
	// test counts, for a test's runtimes, what the switch came to there.
	test *jitBreakTest
}

// jitBreakTest is what one test's runtimes came to under the switch: the
// native code entered, the visits and the breaks. One that entered none, or
// broke none, was not tried by it.
type jitBreakTest struct{ entries, visits, broke atomic.Uint64 }

type jitBrokenWord struct {
	w    *[2]uint32
	name string
	by   string
}

type jitBrokenWords struct{ list []jitBrokenWord }

// wentOn is, for each word from the one at from on, what says that its code
// went on past a call it was broken at, and clears it.
func (ws *jitBrokenWords) wentOn(from int) (out []string) {
	for _, w := range ws.list[from:] {
		if at := atomic.LoadUint32(&w.w[1]); at != 0 {
			atomic.StoreUint32(&w.w[1], 0)
			out = append(out, fmt.Sprintf("code of %s broken at %s went on past %s", w.name, w.by, jitBrokenSite(at)))
		}
	}
	return out
}

// Where a visit is made.
const (
	jitBreakPoll = iota // a poll of Go's
	jitBreakMark        // a marked function's statement (mark=K)
	jitBreakCall        // a call of Go from native code
	jitBreakRest        // the rest of an operation whose operand's method was called
	jitBreakPlaces
)

func jitBreakPlaceName(place int) string {
	return [jitBreakPlaces]string{"poll", "mark", "call of Go", "rest of an operation"}[place]
}

// jitBreakPolls is the interrupt counter each poll leaves, so that the
// calls the handlers make come to Go often.
const jitBreakPolls = 31

// jitBreakLevels is how many levels a visit looks at, the innermost: a deep
// recursion's visits would take time by the square of its depth otherwise.
// Code none of whose levels is among them is not broken there.
const jitBreakLevels = 64

// jitBreakWhy is the reason of the switch's breaks, which are counted
// against no function (jitRegInvalidate).
const jitBreakWhy = "break stress"

// jitBreakProcess is what QJS_JIT_STRESS's break=N asks of every runtime of
// the process, and what the switch did in them.
type jitBreakProcess struct {
	n uint64
	// gc is gc=M: a collection at every Mth visit, for a run without the
	// collector's own (GOGC=off), whose moments differ from run to run.
	gc uint64
	// ownPolls is polls=own: the polls come when they do without the
	// switch, for tests whose counts more of them change.
	ownPolls bool

	visits, broke                             [jitBreakPlaces]atomic.Uint64
	all, codes, sent, checks, asked, breaches atomic.Uint64
	ran                                       [jitBreakRans]atomic.Uint64
	// waits counts the levels broken by what each waited on.
	mu    sync.Mutex
	waits map[string]uint64
}

// jitBreakAll is nil without break=N. It is the switch's one variable, a
// pointer, and what it needs besides is made by functions: the linker sorts
// the zeroed data by size, and each small variable more there moves the Go
// runtime's hot ones, which the layout lock holds (docs/optimizing.md).
var jitBreakAll = func() *jitBreakProcess {
	n := jitBreakItem("break")
	if n == 0 {
		return nil
	}
	return &jitBreakProcess{n: n, gc: jitBreakItem("gc"), ownPolls: strings.Contains(os.Getenv("QJS_JIT_STRESS"), "polls=own"), waits: map[string]uint64{}}
}()

// jitBreakOwnPolls reports polls=own.
func jitBreakOwnPolls() bool { return jitBreakAll != nil && jitBreakAll.ownPolls }

// jitBreakNever is the N of break=never, with which the switch makes its
// visits and checks and breaks nothing: what a run with it says beside the
// visits' own effects -- the polls, the marks -- is not a break's.
const jitBreakNever = math.MaxUint32

func jitBreakItem(want string) uint64 {
	for _, item := range strings.Split(os.Getenv("QJS_JIT_STRESS"), ",") {
		if name, v, _ := strings.Cut(strings.TrimSpace(item), "="); name == want {
			if v == "never" {
				return jitBreakNever
			}
			n, _ := strconv.ParseUint(v, 10, 32)
			return n
		}
	}
	return 0
}

// jitBreakCounts is what the switch did in the process's runtimes.
type jitBreakCounts struct {
	visits, broke    [jitBreakPlaces]uint64
	all, codes, sent uint64
	checks, asked    uint64
	ran              [jitBreakRans]uint64
}

// jitBreakRanName is the i'th kind of native work the report counts beside
// the breaks (jitBreakRan). A run's are to be held against those of one with
// break=never, and those against a run without the switch: work that is
// missing there is what the switch itself turned off, and nothing was tried
// in it.
func jitBreakRanName(i int) string {
	return [jitBreakRans]string{"entries by Go", "entries by the handlers' bridge", "calls by jitIn", "string routines", "RegExp routines"}[i]
}

const jitBreakRans = 5

func jitBreakRan(s *jitState) [jitBreakRans]uint64 {
	return [jitBreakRans]uint64{s.entries, s.bridgeIns, s.jitIns, s.strNative, s.rxNative}
}

// jitBreakOp is a call of Go a level made: its operation, and whether it
// was made from a callee its code inlined.
type jitBreakOp struct {
	op     ssa.GoOp
	inline bool
}

// jitBreakKind is a kind of visit.
type jitBreakKind struct {
	place int
	waits string
}

// jitBreakName is break=N as QJS_JIT_STRESS has it.
func jitBreakName(n uint64) string {
	if n == jitBreakNever {
		return "break=never"
	}
	return fmt.Sprintf("break=%d", n)
}

// JITBreakReport is what QJS_JIT_STRESS's break=N did in the process's
// runtimes, and whether it broke any code and its checks found nothing: ""
// without the switch. A run it broke nothing in shows nothing.
func JITBreakReport() (report string, ok bool) {
	t := jitBreakAll
	if t == nil {
		return "", true
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s:", jitBreakName(t.n))
	n := uint64(0)
	for i := range t.visits {
		fmt.Fprintf(&b, " %s %d visits %d breaks;", jitBreakPlaceName(i), t.visits[i].Load(), t.broke[i].Load())
		n += t.broke[i].Load()
	}
	fmt.Fprintf(&b, " %d of them all levels; %d codes broken, %d levels sent out; %d looks at the pending answer, %d broken codes asked; %d breaches",
		t.all.Load(), t.codes.Load(), t.sent.Load(), t.checks.Load(), t.asked.Load(), t.breaches.Load())
	b.WriteString("\n  native work:")
	for i := range t.ran {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, " %s %d", jitBreakRanName(i), t.ran[i].Load())
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, k := range slices.Sorted(maps.Keys(t.waits)) {
		fmt.Fprintf(&b, "\n  %d levels broken in %s", t.waits[k], k)
	}
	return b.String(), (n != 0 || t.n == jitBreakNever) && t.breaches.Load() == 0
}

// jitBreakStart turns the switch on in r, over the hooks its test made it
// with, where the process or the test asks for it.
func (r *Runtime) jitBreakStart() {
	set := r.jitTest.breaks
	if set == nil {
		if jitBreakAll == nil {
			return
		}
		set = &jitBreaks{n: jitBreakAll.n, gc: jitBreakAll.gc}
	}
	if set.n == 0 {
		return
	}
	b := &jitBreaks{n: set.n, gc: set.gc, onBreach: set.onBreach, onBroke: set.onBroke, levels: cmp.Or(set.levels, jitBreakLevels), words: &jitBrokenWords{}, rnd: uint32(set.n)*2654435761 | 1, deps: map[weak.Pointer[jitRegEntry]]*jitDeps{}, ops: map[uintptr]jitBreakOp{}, waits: map[string]uint64{}, kinds: map[jitBreakKind]uint64{}}
	t := &r.jitTest
	t.breaks = b
	t.checkBroken = true
	if t.walkCheck == nil {
		t.noForcedViews = true
	}
	walk := t.walkCheck
	t.walkCheck = func(r *Runtime, at int) {
		if walk != nil {
			walk(r, at)
		}
	}
	left := t.leftNote
	t.leftNote = func(r *Runtime, e *jitRegEntry, wb, pc int) {
		if left != nil {
			left(r, e, wb, pc)
		}
		b.pending(r, pc)
		if p := &r.jit.regPending; p.set && !p.read && p.ctx < len(r.jit.ssaCtxs) && uintptr(jitLevelOf(r.jit.ssaCtxs[p.ctx]).Locals()) != uintptr(unsafe.Pointer(&r.stack[wb])) {
			b.breach(fmt.Sprintf("the answer pending for the exit at %d of context %d was not for the frame that left there", p.pc, p.ctx))
		}
	}
}

// depend gives e, being installed, the switch's dependency.
func (b *jitBreaks) depend(r *Runtime, e *jitRegEntry) {
	d := &jitDeps{r: r}
	e.deps = append(e.deps, d)
	b.deps[weak.Make(e)] = d
}

// visit is one of the places levels may be broken at.
func (b *jitBreaks) visit(r *Runtime, place int) {
	s := r.jit
	if s == nil || b.busy || b.held || len(s.ssaCtxs) == 0 || verifyScriptFreeHeld(r) {
		return
	}
	b.busy = true
	defer func() { b.busy = false }()
	// The levels, the innermost first, as many as a visit looks at.
	type level struct {
		// Nothing compares two: no equality function made for it
		// (layouteq.txt).
		_      [0]func()
		e      *jitRegEntry
		at     int
		region uintptr
		waits  string
		script bool
	}
	var ls []level
	callee, ok := jitScanLevel{}, false
	look := func(l jitScanLevel) bool {
		x := level{e: l.e, at: r.jitScanLevelAt(l), region: l.region}
		if ok && r.jitBreakCalledBy(callee, l) {
			x.waits, x.script = b.nativeCall(l, callee), true
		} else {
			x.waits, x.script = b.topCall(r, l)
		}
		callee, ok = l, !l.root
		ls = append(ls, x)
		return len(ls) < b.levels
	}
	// The stretches from the last context's, the innermost, on: the one
	// that polls or calls Go is among the levels then, however many there
	// are.
	var tops []jitRegTop
	r.jitRegLevelTops(func(t jitRegTop) bool {
		tops = append(tops, t)
		return true
	})
	for _, t := range slices.Backward(tops) {
		if callee, ok = (jitScanLevel{}), false; !r.jitScanStretch(t, look) {
			break
		}
	}
	if len(ls) == 0 {
		return
	}
	slices.SortStableFunc(ls, func(a, b level) int { return b.at - a.at })
	var es []*jitRegEntry
	var own *jitRegEntry
	if place == jitBreakCall || place == jitBreakPoll && !ls[0].script {
		// The top level is at an operation that runs no script, which
		// breaks nothing: it may go on.
		if own = ls[0].e; own == nil {
			return
		}
	}
	kind := jitBreakKind{place: place}
	for _, l := range ls {
		if e := l.e; e != nil && e != own && e.code != nil && !e.invalid && b.deps[weak.Make(e)] != nil && !slices.Contains(es, e) {
			if es = append(es, e); len(es) == 1 {
				kind.waits = l.waits
			}
		}
	}
	if len(es) == 0 {
		return
	}
	b.visits[place]++
	v := uint64(0)
	for _, n := range b.visits {
		v += n
	}
	if b.gc != 0 && v%b.gc == 0 {
		runtime.GC()
	}
	if b.n == jitBreakNever {
		return
	}
	// The next turn of the kind, one in n on average and never a fixed step,
	// which a loop's own period could keep off a place.
	left, ok := b.kinds[kind]
	if !ok {
		left = b.step()
	}
	if left--; left != 0 {
		b.kinds[kind] = left
		return
	}
	b.kinds[kind] = b.step()
	b.broke[place]++
	switch b.turn++; b.turn % 3 {
	case 1:
		es = es[:1]
	case 2:
		es = es[min(1, len(es)-1):][:1]
	default:
		b.all++
	}
	was := s.lazyPatched
	for _, l := range ls {
		if l.e != nil && slices.Contains(es, l.e) {
			b.waits[l.waits]++
		}
	}
	for _, e := range es {
		k := weak.Make(e)
		d := b.deps[k]
		delete(b.deps, k)
		name := "?"
		if fn := e.key.Value(); fn != nil {
			name = fn.Name
		}
		b.last = fmt.Sprintf("visit %d (%s), %s", v, jitBreakPlaceName(place), name)
		b.codes++
		w := e.code.Broken()
		r.jitDepsBreak(d, jitBreakWhy)
		if w != nil {
			b.words.list = append(b.words.list, jitBrokenWord{w, name, b.last})
		}
		if b.onBroke != nil {
			b.onBroke(name, slices.IndexFunc(ls, func(l level) bool { return l.e == e }))
		}
	}
	b.sent += s.lazyPatched - was
}

// step is how many visits of a kind to its next turn: from 1 to 2n-1.
func (b *jitBreaks) step() uint64 {
	x := b.rnd
	x ^= x << 13
	x ^= x >> 17
	x ^= x << 5
	b.rnd = x
	return 1 + uint64(x)%(2*b.n-1)
}

// jitBreakCalledBy reports whether callee, the level scanned before l, is a
// native callee of l's: l is the top of a stretch of its own otherwise.
func (r *Runtime) jitBreakCalledBy(callee, l jitScanLevel) bool {
	wb, in := r.jitScanRecordAt(callee)
	if !in {
		return false
	}
	w, ok := r.jitRegWalk(wb)
	return ok && w.stack == l.region
}

// call is a call of Go native code makes, in context ctx, of the operation
// and from where st says, nil for one with no description.
func (b *jitBreaks) call(r *Runtime, ctx *abi.Context, st *abi.GoCallState) {
	g := jitBreakOp{op: ssa.GoMath}
	if st != nil {
		g = jitBreakOp{op: ssa.GoOp(st.Op & 0xff), inline: st.Inline != 0}
	}
	b.ops[uintptr(jitLevelOf(ctx).Stack())] = g
	b.pending(r, -1)
	b.visit(r, jitBreakCall)
}

// describedCall is the description of the call of Go ctx makes, or one of
// its operation alone.
func (b *jitBreaks) describedCall(ctx *abi.Context) *abi.GoCallState {
	for _, at := range []uintptr{ctx.GoState, ctx.GoLast} {
		if at != 0 {
			if st := (*abi.GoCallState)(nativePtr(&at)); st.Op == ctx.GoOp {
				return st
			}
		}
	}
	return &abi.GoCallState{Op: ctx.GoOp}
}

// topCall is what the top level l of a stretch waits on, and whether that
// may run script: a callee the handlers run for it (jitIn, jitCompare,
// linkIn), as its In words say, or else the call of Go it made last.
func (b *jitBreaks) topCall(r *Runtime, l jitScanLevel) (string, bool) {
	for at := r.jit.jitInL; at != 0; {
		in := (*abi.InWords)(nativePtr(&at))
		at = in.InPrevL
		w := &in.InLevel
		if w[5] != l.region {
			continue
		}
		if in.InLinkRet != 0 {
			return "a native call the handlers run" + jitBreakInlined(w[7] != 0 && (*abi.CallState)(nativePtr(&w[7])).InlineN != 0), true
		}
		st, how := w[0], "a call of the handlers', operation "
		if in.InCmpStage != 0 {
			st, how = in.InCmpSt, "an operand's method the handlers run, operation "
		}
		if st == 0 {
			return how + "?", true
		}
		g := (*abi.GoCallState)(nativePtr(&st))
		return how + jitBreakOpName(ssa.GoOp(g.Op&0xff)) + jitBreakInlined(g.Inline != 0), true
	}
	g, ok := b.ops[l.region]
	if !ok {
		return "no call of Go seen", false
	}
	return "a call of Go, operation " + jitBreakOpName(g.op) + jitBreakInlined(g.inline), g.op == ssa.GoCall || g.op == ssa.GoHost
}

// nativeCall is what level l, whose native callee's level is callee, waits
// on.
func (b *jitBreaks) nativeCall(l, callee jitScanLevel) string {
	inline := false
	if callee.back != nil && l.e != nil && l.e.code != nil {
		if st := l.e.code.CallAt(*callee.back); st != nil {
			inline = st.InlineN != 0
		}
	}
	return "a native call" + jitBreakInlined(inline)
}

func jitBreakInlined(inline bool) string {
	if inline {
		return ", from an inlined callee"
	}
	return ""
}

// pending checks, at an exit of native code at pc, that an answer Go left
// for an exit is that one's, and, at a call of Go (pc -1), that there is
// none. An exit from an inlined callee leaves the answer it goes on with
// pending, marked read: that very one is passed over by none, and one left
// after it is another, not marked.
func (b *jitBreaks) pending(r *Runtime, pc int) {
	b.checks++
	if p := &r.jit.regPending; p.set && p.pc != pc && !p.read {
		ctx := -1
		if r.jit.regRunAt > 0 {
			ctx = int(jitLevelOf(r.jit.ssaCtxs[r.jit.regRunAt-1]).Index())
		}
		b.breach(fmt.Sprintf("the answer pending for the exit at %d of context %d was passed over, native code at %d (-1: a call of Go) of the run in context %d", p.pc, p.ctx, pc, ctx))
		r.jit.regPending = jitGoPending{}
	}
	b.look(false)
}

// look reads the words of the broken codes: at the turn's end, end, for
// the last time.
func (b *jitBreaks) look(end bool) {
	from := max(0, len(b.words.list)-4)
	if end {
		from = 0
	}
	for _, what := range b.words.wentOn(from) {
		b.breach(what)
	}
	if end {
		b.asked += uint64(len(b.words.list))
		b.words.list = nil
	}
}

// jitBrokenSite says which call a broken code's word names (mir's
// BrokenSite).
func jitBrokenSite(at uint32) string {
	if runtime.GOARCH == "arm64" {
		return "a call"
	}
	if op := ssa.GoOp(at & 0xff); op != 0 {
		return fmt.Sprintf("a call of Go, operation %s, at %d", jitBreakOpName(op), at>>8&0xffff)
	}
	return "a native call"
}

// breach reports what the switch's checks found.
func (b *jitBreaks) breach(what string) {
	if t := jitBreakAll; t != nil {
		t.breaches.Add(1)
	}
	what = fmt.Sprintf("vm: %s; last break: %s; again with GOGC=off and QJS_JIT_STRESS=%s, or with a collection at every Mth visit, gc=M", what, b.last, b.spec())
	if b.onBreach != nil {
		b.onBreach(what)
		return
	}
	b.words.list = nil
	panic(what)
}

// spec is the switch's setting, as QJS_JIT_STRESS has it.
func (b *jitBreaks) spec() string {
	s := jitBreakName(b.n)
	if k := jitBreakItem("mark"); k != 0 {
		s += fmt.Sprintf(",mark=%d", k)
	}
	if b.gc != 0 {
		s += fmt.Sprintf(",gc=%d", b.gc)
	}
	return s
}

// turnEnd is the end of a turn of the runtime's: the checks' last looks,
// and the process's counts.
func (b *jitBreaks) turnEnd(s *jitState) {
	b.look(true)
	ran := jitBreakRan(s)
	if c := b.test; c != nil {
		c.entries.Add(ran[0] + ran[1] - b.told.ran[0] - b.told.ran[1])
		for i := range b.visits {
			c.visits.Add(b.visits[i] - b.told.visits[i])
			c.broke.Add(b.broke[i] - b.told.broke[i])
		}
	}
	if t := jitBreakAll; t != nil {
		for i := range ran {
			t.ran[i].Add(ran[i] - b.told.ran[i])
		}
		for i := range b.visits {
			t.visits[i].Add(b.visits[i] - b.told.visits[i])
			t.broke[i].Add(b.broke[i] - b.told.broke[i])
		}
		t.all.Add(b.all - b.told.all)
		t.codes.Add(b.codes - b.told.codes)
		t.sent.Add(b.sent - b.told.sent)
		t.checks.Add(b.checks - b.told.checks)
		t.asked.Add(b.asked - b.told.asked)
		t.mu.Lock()
		for k, n := range b.waits {
			t.waits[k] += n
		}
		t.mu.Unlock()
	}
	clear(b.waits)
	clear(b.ops)
	b.told = jitBreakCounts{visits: b.visits, broke: b.broke, all: b.all, codes: b.codes, sent: b.sent, checks: b.checks, asked: b.asked, ran: ran}
	for k := range b.deps {
		if k.Value() == nil {
			delete(b.deps, k)
		}
	}
}

// jitBreakPolled is a poll of Go's, whose next the switch has come soon;
// jitBreakMarked a marked function's statement.
func (r *Runtime) jitBreakPolled() {
	if b := r.jitTest.breaks; b != nil {
		if !jitBreakOwnPolls() {
			r.interruptCounter = min(r.interruptCounter, jitBreakPolls)
		}
		b.visit(r, jitBreakPoll)
	}
	if n := r.jitStress.looks; n != 0 {
		r.interruptCounter = min(r.interruptCounter, int(n))
		r.jitLimitLook()
	}
}

func (r *Runtime) jitBreakMarked() {
	if b := r.jitTest.breaks; b != nil {
		b.visit(r, jitBreakMark)
	}
}

// jitBreakHold has the switch make no visit while on.
func (r *Runtime) jitBreakHold(on bool) {
	if b := r.jitTest.breaks; b != nil {
		b.held = on
	}
}

// jitBreakOpName is operation op's name.
func jitBreakOpName(op ssa.GoOp) string {
	names := [...]string{
		"GoAdd", "GoRefill", "GoPow", "GoMath", "GoAtan2", "GoHypot", "GoCall",
		"GoMod", "GoPoll", "GoElemWrite", "GoElemCell", "GoConcat", "GoClosure",
		"GoClose", "GoTypedRead", "GoElemStore", "GoIndex", "GoAppend",
		"GoCompare", "GoRandom", "GoNumber", "GoEqual", "GoCells", "GoHas",
		"GoDelete", "GoDeleteStrict", "GoNewArray", "GoIndexOf", "GoArith",
		"GoKeyedWrite", "GoBigString", "GoLeaf", "GoArgument", "GoHost",
		"GoStringAbsent", "GoIterResult", "GoTypedSeen", "GoTypedView",
		"GoIterClose", "GoAwait", "GoKeyFill", "GoCharCode", "GoTailTo",
		"GoAddProp",
	}
	if i := int(op) - 1; i >= 0 && i < len(names) {
		return names[i]
	}
	return strconv.Itoa(int(op))
}
