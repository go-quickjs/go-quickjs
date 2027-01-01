package vm

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"weak"
)

// arrayWalks changes, at the third turn of a loop over pairs, how an array
// iterates: a method of the realm's replaced, taken away or made an accessor,
// one pair's own or its prototype's, and the prototypes' tables made anew. The
// loop goes on, then a spread, a call's, a Set, Array.from and a pattern ask
// again; log holds which replacement ran, how often.
const arrayWalks = `
const AP = Array.prototype, AI = Object.getPrototypeOf([][Symbol.iterator]()), I = Symbol.iterator, next = AI.next, values = AP[I]
let log = ''
const pairs = () => [['a', 1], ['b', 2], ['c', 3], ['d', 4]]
// A loop over pairs and what else asks how an array iterates, change made at the third turn.
function loop(ps, change) {
	let s = '', i = 0
	for (const [k, v] of ps) {
		s += k + v
		if (++i === 2) change(ps)
	}
	return s
}
const f = (...xs) => xs.join('')
function others(ps) {
	const p = ps[3]
	let s = '|' + [...p] + '|' + f(...p) + '|' + new Set(p).size + '|' + Array.from(p) + '|'
	const [x, ...y] = p
	for (const q of p) s += q
	return s + x + y
}
const put = (o, k, d) => Object.defineProperty(o, k, { configurable: true, ...d })
const back = () => { put(AP, I, { value: values, writable: true }); put(AI, 'next', { value: next, writable: true }) }
const reversed = function () { log += 'r'; return values.call([...'zy']) }
const doubled = function () { log += 'n'; const r = next.call(this); return r.done ? r : { value: r.value + '!', done: false } }
const changes = {
	nothing() { },
	method() { AP[I] = function () { log += 'm'; let i = 0, a = this; return { next: () => ({ done: i > 1, value: '<' + a[i++] }) } } },
	methodSame() { AP[I] = 0; AP[I] = values },
	methodGone() { delete AP[I] },
	methodGetter() { put(AP, I, { get() { log += 'g'; return values } }) },
	methodSetter() { put(AP, I, { set() { } }) },
	nextNew() { AI.next = doubled },
	nextGone() { delete AI.next },
	nextGetter() { put(AI, 'next', { get() { log += 'G'; return next } }) },
	own(ps) { ps[2][I] = reversed },
	ownGetter(ps) { put(ps[2], I, { get() { log += 'o'; return reversed } }) },
	proto(ps) { Object.setPrototypeOf(ps[2], { __proto__: AP, [I]: reversed }) },
	protoNull(ps) { Object.setPrototypeOf(ps[2], null) },
	above() { Object.prototype.above = 1; delete Object.prototype.above },
	many() {
		for (let i = 0; i < 90; i++) AP['many' + i] = i
		for (let i = 0; i < 90; i++) delete AP['many' + i]
	},
	manyGetter() { changes.many(); changes.methodGetter() },
	manyBefore() { const d = values; delete AP[I]; changes.many(); AP[I] = d },
	manyBeforeThen() { changes.manyBefore(); loop(pairs(), changes.nothing); AP[I] = reversed },
	// The method is gone, and its place in the table another property's of the same value.
	placeTaken() {
		delete AP[I]; delete AP.at // the last but one, and one before it
		for (let i = 0; i < 200; i++) AP['same' + i] = values
		for (let i = 0; i < 119; i++) delete AP['same' + i]
	},
	frozen(ps) { Object.freeze(ps[2]) },
}
function round(name, ps) {
	log = ''
	let s
	try { s = loop(ps, changes[name]) } catch (e) { s = e.name }
	try { s += others(ps) } catch (e) { s += e.name }
	const t = log
	back()
	delete Object.prototype.above
	if (name === 'placeTaken') for (let i = 119; i < 200; i++) delete AP['same' + i]
	return name + ' ' + s + '/' + t
}
`

// arrayWalksWant is what every round of arrayWalks gives, Node's (v26.12.1).
const arrayWalksWant = `
nothing a1b2c3d4|d,4|d4|2|d,4|d4d4/
method a1b2<c<3<d<4|<d,<4|<d<4|2|<d,<4|<d<4<d<4/mmmmmmmm
methodSame a1b2c3d4|d,4|d4|2|d,4|d4d4/
methodGone TypeErrorTypeError/
methodGetter a1b2c3d4|d,4|d4|2|d,4|d4d4/gggggggg
methodSetter TypeErrorTypeError/
nextNew a1b2c!3!d!4!|d!,4!|d!4!|2|d!,4!|d!4!d!4!/nnnnnnnnnnnnnnnnnnnnnn
nextGone TypeErrorTypeError/
nextGetter a1b2c3d4|d,4|d4|2|d,4|d4d4/GGGGGGGG
own a1b2zyd4|d,4|d4|2|d,4|d4d4/r
ownGetter a1b2zyd4|d,4|d4|2|d,4|d4d4/or
proto a1b2zyd4|d,4|d4|2|d,4|d4d4/r
protoNull TypeError|d,4|d4|2|d,4|d4d4/
above a1b2c3d4|d,4|d4|2|d,4|d4d4/
many a1b2c3d4|d,4|d4|2|d,4|d4d4/
manyGetter a1b2c3d4|d,4|d4|2|d,4|d4d4/gggggggg
manyBefore a1b2c3d4|d,4|d4|2|d,4|d4d4/
manyBeforeThen a1b2zyzy|z,y|zy|2|z,y|zyzy/rrrrrrrr
placeTaken TypeErrorTypeError/
frozen a1b2c3d4|d,4|d4|2|d,4|d4d4/
`

// arrayWalksRealms walks this realm's arrays and those of theirs, another's, by
// functions of both, with a method of either replaced.
const arrayWalksRealms = `
const ours = Array.prototype, it = Object.getPrototypeOf([][Symbol.iterator]())
const oval = ours[Symbol.iterator], onext = it.next
const walk = a => { let s = ''; for (const [k, v] of a) s += k + v; return s + [...a[0]] + Math.max(...a[1]) }
const mk = () => [['a', 1], [2, 3]]
const four = () => [walk(mk()), walk(theirs.mk()), theirs.walk(mk()), theirs.walk(theirs.mk())].join(' ')
const twice = a => function () { const r = a.call(this); return r.done ? r : { value: r.value + r.value, done: false } }
function realms() {
	let s = four()
	theirs.AP[Symbol.iterator] = function () { return oval.call([7, 8]) }
	try { s += '\n' + four() } catch (e) { s += '\n' + e.name }
	theirs.AP[Symbol.iterator] = theirs.val
	theirs.IT.next = twice(theirs.nx)
	s += '\n' + four()
	theirs.IT.next = theirs.nx
	it.next = twice(onext)
	s += '\n' + four()
	it.next = onext
	ours[Symbol.iterator] = function () { return oval.call([[5, 6], [5, 9]]) }
	try { s += '\n' + four() } catch (e) { s += '\n' + e.name }
	ours[Symbol.iterator] = oval
	return s + '\n' + four()
}
`

// arrayWalksTheirs is the other realm's part of it.
const arrayWalksTheirs = `var AP = Array.prototype, IT = Object.getPrototypeOf([][Symbol.iterator]()), val = AP[Symbol.iterator], nx = IT.next
	var walk = a => { let s = ''; for (const [k, v] of a) s += k + v; return s + [...a[0]] + Math.max(...a[1]) }
	var mk = () => [['a', 1], [2, 3]]`

// arrayWalksRealmsWant is Node's (v26.12.1).
const arrayWalksRealmsWant = `a15a,13 a15a,13 a15a,13 a15a,13
TypeError
a15a,13 a,2,aa,26 a15a,13 a,2,aa,26
a,2,aa,26 a15a,13 a,2,aa,26 a15a,13
5,65,95,65,95,6,5,9NaN a15a,13 5,65,95,65,95,6,5,9NaN a15a,13
a15a,13 a15a,13 a15a,13 a15a,13`

var arrayWalkModes = []struct {
	name string
	cfg  Config
	set  func(r *Runtime)
}{
	{"table", Config{}.withNative(false), nil},
	{"native", Config{}.withNative(true), nil},
	{"baseline", Config{JIT: true}.withNative(true), func(r *Runtime) { r.SetJITBaselineFirst(true) }},
	{"optimizing", Config{JIT: true, JITNoBaseline: true}.withNative(true), func(r *Runtime) { r.SetJITWarmUp(1, 1) }},
	{"tiers", Config{JIT: true}.withNative(true), func(r *Runtime) { r.SetJITWarmUp(3, 1) }},
}

// How an array iterates is kept while neither method's place changes, and what a
// script changes of it between two turns of a loop, the next array sees.
func TestArrayIterationKept(t *testing.T) {
	t.Parallel()
	for _, m := range arrayWalkModes {
		if notBuilt(m.cfg) {
			continue
		}
		for heapName, checks := range cursorHeaps {
			t.Run(m.name+"/"+heapName, func(t *testing.T) {
				t.Parallel()
				cfg := m.cfg
				test := testConfig{}
				if cfg.test != nil {
					test = *cfg.test
				}
				test.heapChecks, test.heapSteps = checks.heapChecks, checks.heapSteps
				cfg.test = &test
				rounds := 10
				if heapName == "minors" || heapName == "majors" {
					rounds = 3
				}
				// Each change in a runtime of its own, where the methods are at
				// their places until it is made.
				plain, _, _ := strings.Cut(strings.Trim(arrayWalksWant, "\n"), "\n")
				for want := range strings.Lines(strings.Trim(arrayWalksWant, "\n")) {
					want = strings.TrimSuffix(want, "\n")
					change, _, _ := strings.Cut(want, " ")
					arrayWalkRun(t, cfg, m.set, arrayWalks, fmt.Sprintf(`var s = ''; for (var i = 0; i < %d; i++) s = round('nothing', pairs()); s + '\n' + round('%s', pairs())`, rounds, change), plain+"\n"+want, 3)
				}
				arrayWalkRun(t, cfg, m.set, arrayWalksRealms, "realms()", arrayWalksRealmsWant, rounds)
			})
		}
	}
}

func arrayWalkRun(t *testing.T, cfg Config, set func(r *Runtime), setup, call, want string, rounds int) {
	t.Helper()
	r := newTestRuntime(t, cfg)
	if set != nil {
		set(r)
	}
	theirs := r.NewRealm()
	r.objSetOwnRaw(r.global, r.atoms.intern("theirs"), Obj(theirs.global), propDefault)
	if _, err := r.RunIn(theirs, compileForTest(t, arrayWalksTheirs)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(compileForTest(t, setup)); err != nil {
		t.Fatal(err)
	}
	prog := compileForTest(t, call)
	for round := range rounds {
		v, err := r.Run(prog)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Split(r.strGo(v.String()), "\n")
		for i, w := range strings.Split(want, "\n") {
			if i >= len(got) || got[i] != w {
				t.Fatalf("round %d, line %d: got\n%s\nwant\n%s", round, i, strings.Join(got, "\n"), want)
			}
		}
	}
}

// What is kept of how a realm's arrays iterate ends with the layout of either
// prototype, and not with another value in a method's place.
func TestArrayIterationCells(t *testing.T) {
	t.Parallel()
	const setup = `var A = Array.prototype, N = Object.getPrototypeOf([][Symbol.iterator]()), I = Symbol.iterator, val = A[I], nx = N.next;
		var put = (o, k, d) => Object.defineProperty(o, k, { configurable: true, ...d }); [1]`
	for _, c := range []struct {
		change, back   string
		kept, iterates bool
	}{
		{`0`, `0`, true, true},
		{`A[I] = nx`, `A[I] = val`, true, false},
		{`N.next = val`, `N.next = nx`, true, false},
		{`put(A, I, { get() { return val } })`, `put(A, I, { value: val, writable: true })`, false, false},
		{`put(N, 'next', { get() { return nx } })`, `put(N, 'next', { value: nx, writable: true })`, false, false},
		{`delete A[I]`, `A[I] = val`, false, false},
		{`delete N.next`, `N.next = nx`, false, false},
		{`A.more = 1`, `delete A.more`, false, true},
		{`for (let i = 0; i < 90; i++) A['k' + i] = i; for (let i = 0; i < 90; i++) delete A['k' + i]`, `0`, false, true},
		{`Object.prototype.more = 1`, `delete Object.prototype.more`, false, true},
	} {
		r := newTestRuntime(t, Config{})
		run := func(src string) Value {
			t.Helper()
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		a := keepValue(t, r, run(setup)).Object()
		if !r.usesIntrinsicArrayIterator(a) || r.arrayWalk.method == nil || !r.arrayWalk.method.valid || !r.arrayWalk.next.valid {
			t.Fatalf("before %s: nothing kept", c.change)
		}
		w := &r.arrayWalk
		run(c.change)
		if kept := w.method.valid && w.next.valid; kept != c.kept {
			t.Errorf("after %s: kept %v, want %v", c.change, kept, c.kept)
		}
		if got := r.usesIntrinsicArrayIterator(a); got != c.iterates {
			t.Errorf("after %s: iterates as the realm made it: %v, want %v", c.change, got, c.iterates)
		}
		run(c.back)
		if !r.usesIntrinsicArrayIterator(a) {
			t.Errorf("after %s: iterates otherwise", c.back)
		}
	}
}

// A realm that iterated arrays goes when nothing holds it: what it kept of that
// does not hold it.
func TestArrayIterationDroppedRealm(t *testing.T) { // Serial: forces collections
	r := newTestRuntime(t, Config{}) // compiled code holds its realm until it is flushed
	var gone weak.Pointer[Realm]
	done := make(chan struct{})
	go func() {
		defer close(done)
		re := r.NewRealm()
		gone = weak.Make(re)
		if _, err := r.RunIn(re, compileForTest(t, `let s = 0; for (let i = 0; i < 20; i++) for (const [k, v] of [[1, 2]]) s += v`)); err != nil {
			t.Error(err)
		}
		if re.arrayWalk.method == nil {
			t.Error("the realm kept nothing")
		}
	}()
	<-done
	for i := 0; gone.Value() != nil; i++ {
		if i == 20 {
			t.Fatal("the realm is held")
		}
		r.heap.CollectMajor()
		runtime.GC()
	}
	runtime.KeepAlive(r)
}
