//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// A construction with a class whose constructor is the one a class without
// one has -- super(...args), no fields -- is made natively as a
// construction with the class it extends (jitRegDerivedBase), as V8 skips a
// default derived constructor: its object made as the derived class makes
// one, its prototype the derived class's, the parent's body run on it.
// The call checks the class still extends that parent: made to extend
// another, it constructs with the other's body, as super() would. Each
// answer is the interpreter's -- the prototype chain, instanceof, the
// fields the parent's body sets, a parent's body that returns an object
// of its own, the parent replaced, a class with fields of its own and one
// with a constructor of its own (neither skipped) -- and the class of no
// constructor of its own is constructed natively. AWFY's Havlak
// constructs a DictIdEntry, a DictEntry's subclass, for each entry of its
// dictionaries: each had been a call of Go.
func TestJITDerivedDefaultConstruct(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `class Entry { constructor(h, k, v, n) { this.hash = h; this.key = k; this.value = v; this.next = n } }
		class IdEntry extends Entry { match(h, k) { return this.hash === h && this.key === k } }
		class Other { constructor(h, k) { this.other = h + k } }
		class Own { constructor(h) { return { own: h } } }
		class OwnSub extends Own {}
		class Fielded extends Entry { extra = 7 }
		class Explicit extends Entry { constructor(h) { super(h, 'x', 1, null); this.z = h * 3 } }
		function chain(n){let head=null,s=0;for(let i=0;i<n;i++){const e=new IdEntry(i,'k'+i,i*2,head);head=e;s+=e.value}return s+':'+head.match(n-1,'k'+(n-1))+':'+(head instanceof Entry)+':'+(head instanceof IdEntry)+':'+(Object.getPrototypeOf(head)===IdEntry.prototype)+':'+Object.keys(head).join('/')}
		function own(n){let s='';for(let i=0;i<n;i++){const o=new OwnSub(i);s=o.own+':'+(o instanceof OwnSub)+':'+(o instanceof Own)}return s}
		function fielded(n){let s=0;for(let i=0;i<n;i++){const o=new Fielded(i,'k',i,null);s+=o.extra+o.value}return s}
		function explicit(n){let s=0;for(let i=0;i<n;i++){const o=new Explicit(i);s+=o.z+o.value+(o.key==='x'?1:0)}return s}
		function reparent(){Object.setPrototypeOf(IdEntry, Other);return 'moved'}`
	cases := []string{`chain(50)`, `chain(200)`, `own(50)`, `String(fielded(50))`, `String(explicit(50))`, `chain(100)`, `reparent()`, `chain(50)`, `chain(60)`}
	want := newTestRuntime(t, Config{})
	defer func() { want.Close(); want.ReleaseClosed() }()
	r := jitRuntimeForTest(t, Config{JIT: true})
	for _, rt := range []*Runtime{want, r} {
		if _, err := rt.Run(compileForTest(t, setup)); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range cases {
		if c == `reparent()` {
			// The constructions so far, made natively: chain's calls of
			// Go are none but its method calls' and Object.keys's.
			cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("chain")).value().Object()).closure
			e := jitHintForTest(r, cl)
			if !jitEntryCodeForTest(r, e) {
				t.Fatalf("chain was not compiled: %+v", e)
			}
			found := false
			for _, x := range jitTargets(e) {
				found = found || x.parentClass() != 0
			}
			if !found {
				t.Errorf("chain constructs no derived class natively: %+v", jitTargets(e))
			}
			// Made natively, a round of 200 constructions makes a few calls
			// of Go -- Object.keys, its join -- not one each.
			before := e.ssaStats.goCalls
			if _, err := r.Run(compileForTest(t, `chain(200)`)); err != nil {
				t.Fatal(err)
			}
			// A compile meanwhile counts afresh.
			after := jitHintForTest(r, cl).ssaStats.goCalls
			calls := after - before
			if after < before {
				calls = after
			}
			if calls > 20 {
				t.Errorf("200 constructions of a derived class made %d calls of Go", calls)
			}
		}
		wv, err := want.Run(compileForTest(t, c))
		if err != nil {
			t.Fatal(err)
		}
		gv, err := r.Run(compileForTest(t, c))
		if err != nil {
			t.Fatalf("%s: %v", c, err)
		}
		if got, w := r.strGo(gv.String()), want.strGo(wv.String()); got != w {
			t.Fatalf("case %d, %s: got %s, interpreter %s", i, c, got, w)
		}
	}
}

// jitDerivedForTest is the entry of the derived class name's constructor:
// a class is a lexical binding, not the global object's, so it is found
// by its function's name: the state its register code's compiles share
// (regLearned).
func jitDerivedForTest(t *testing.T, r *Runtime, name string) *jitEntry {
	t.Helper()
	for k, x := range r.jit.regLearned {
		if fn := k.Value(); fn != nil && fn.Name == name && fn.Kind == bytecode.KindDerivedConstructor {
			return x
		}
	}
	countSkipf(t, "%s has no entry", name)
	return nil
}

// jitDerivedCalls is how many times native callers called e's code, in
// either form (jitEntryLinkForTest).
func jitDerivedCalls(e *jitEntry) uint64 {
	l := jitEntryLinkForTest(e)
	if l == nil {
		return 0
	}
	return l.in
}

// A derived class's construction from native code is a native call of its
// constructor's code (ssa.CallSite's Derived), as V8 constructs one: the
// instance from a pool made for the class, the constructor's this unbound
// until its super() -- Go's -- binds it, the result the bound this. A class
// with no constructor of its own runs its parent's code, derived too, with
// itself as new.target; one with fields has them from its super(). Every
// answer is the interpreter's, and the constructions are native calls, not
// calls of Go.
func TestJITDerivedNativeConstruct(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		class A { constructor(x) { this.x = x } }
		class B extends A { constructor(x, y) { super(x); this.y = y } }
		class C extends B { constructor(x) { super(x, 2); this.z = x * this.y } }
		class S extends B {}
		class F extends A { f = 3; constructor(x) { super(x); this.g = this.f + 1 } }
		function make(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const b = new B(i, 1), c = new C(i), d = new S(i, 1), f = new F(i)
				s += b.y + c.z + d.y + f.g + (d.constructor === S ? 1 : 0)
			}
			return s
		}
		function shape() { const c = new C(1); return Object.keys(c).join() + ':' + Object.getPrototypeOf(c).constructor.name }
		// Each construction its own object: a native run's constructions,
		// each super() made by Go on its level's frame, one instance each.
		// One class's in a row, the frame Go made for the last's level not
		// the next's.
		function distinct(n) { const a = []; for (let i = 0; i < n; i++) a.push(new B(i, 1)); for (let i = 0; i < n; i++) a.push(new C(i)); return new Set(a).size + ':' + a[0].x + ':' + a[a.length - 1].x }
	`
	rounds := []string{}
	for range 10 {
		rounds = append(rounds, `make(500)`, `distinct(300)`)
	}
	rounds = append(rounds, `shape()`)
	r := jitAgreesForTest(t, setup, rounds...)
	b, c, f := jitDerivedForTest(t, r, "B"), jitDerivedForTest(t, r, "C"), jitDerivedForTest(t, r, "F")
	m := jitNativeForTest(t, r, "make")
	// Counted with the collector off, which the counts are not about.
	runtime.GC()
	defer holdCollectorNow(t)()
	bIn, cIn, fIn, goCalls := jitDerivedCalls(b), jitDerivedCalls(c), jitDerivedCalls(f), m.ssaStats.goCalls
	v, err := r.Run(compileForTest(t, `''+make(500)`))
	if err != nil || r.strGo(v.String()) != "253000" {
		t.Fatalf("make(500) = %v, %v; want 253000", v, err)
	}
	// B's code three times a pass, for new B, new S and C's super(); C's
	// and F's once.
	if d := jitDerivedCalls(b) - bIn; d != 1500 {
		t.Errorf("B's code was called natively %d times in a round, want 1500", d)
	}
	if d := jitDerivedCalls(c) - cIn; d != 500 {
		t.Errorf("C's code was called natively %d times in a round, want 500", d)
	}
	if d := jitDerivedCalls(f) - fIn; d != 500 {
		t.Errorf("F's code was called natively %d times in a round, want 500", d)
	}
	if d := m.ssaStats.goCalls - goCalls; d != 0 {
		t.Errorf("make made %d calls of Go in a round, want none", d)
	}
	if v, err := r.Run(compileForTest(t, `distinct(300)`)); err != nil || r.strGo(v.String()) != "600:0:299" {
		t.Errorf("distinct(300) = %v, %v; want 600:0:299", v, err)
	}
	// S's prototype changed: its construction runs the code of the class
	// it extends now, A's, which a base class's construction calls.
	jitAgreesForTest(t, setup, append(rounds, `(Object.setPrototypeOf(S, A), make(50))`, `make(50)`)...)
}

// What a derived constructor natively constructed does wrong throws as the
// interpreter throws it, with its error's type and message, at the
// construction: this read before super(), a second super() -- after the
// parent ran again --, a return before super(), and a return of a
// primitive; an object returned is the result, and undefined the this.
// Each does so at a loop's last construction, the others natively made
// and well: a construction that throws at every call is left to the
// existing tiers.
func TestJITDerivedNativeErrors(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		class A { constructor(x) { this.x = x } }
		class Count { constructor() { Count.n = (Count.n || 0) + 1 } }
		class Early extends A { constructor(e) { if (e) this.q = 1; super(1) } }
		class Twice extends Count { constructor(t) { super(); if (t) super() } }
		class NoSuper extends A { constructor(n) { if (!n) super(1) } }
		class RetObj extends A { constructor(o) { super(1); if (o) return { other: true } } }
		class RetPrim extends A { constructor(p) { super(1); if (p) return 5 } }
		class RetUndef extends A { constructor(u) { super(7); if (u) return undefined } }
	`
	// A function of its own for each, its construction's site calling one
	// constructor.
	for _, k := range []string{"Early", "Twice", "NoSuper", "RetObj", "RetPrim", "RetUndef"} {
		setup += `function errs` + k + `(n) {
			let last = ''
			for (let i = 0; i < n; i++) {
				try { last = JSON.stringify(new ` + k + `(i === n - 1)) } catch (e) { last = e.name + ': ' + e.message }
			}
			return last
		}
		`
	}
	want := map[string]string{
		"Early":    `ReferenceError: "this" is not bound until super() has been called`,
		"Twice":    `ReferenceError: super() has already been called`,
		"NoSuper":  `ReferenceError: a derived constructor must call super() before returning`,
		"RetObj":   `{"other":true}`,
		"RetPrim":  `TypeError: a derived constructor may return only an object or undefined`,
		"RetUndef": `{"x":7}`,
	}
	names := []string{"Early", "Twice", "NoSuper", "RetObj", "RetPrim", "RetUndef"}
	rounds := []string{}
	for range 3 {
		for _, k := range names {
			rounds = append(rounds, `errs`+k+`(50)`)
		}
	}
	rounds = append(rounds, `Count.n`)
	// With the collector off, which the counts are not about: Go had made
	// the constructions while it marked, and under GOGC=5 it marked
	// through every one of Early's.
	runtime.GC()
	defer holdCollectorNow(t)()
	r := jitAgreesForTest(t, setup, rounds...)
	for _, k := range names {
		v, err := r.Run(compileForTest(t, `''+errs`+k+`(50)`))
		if err != nil || r.strGo(v.String()) != want[k] {
			t.Errorf("errs(%s) = %v, %v; want %s", k, v, err, want[k])
		}
	}
	// The parent ran for each super(), the second's too: four runs of
	// errsTwice(50), each 51 times.
	if v, err := r.Run(compileForTest(t, `''+Count.n`)); err != nil || r.strGo(v.String()) != "204" {
		t.Errorf("Count.n = %v, %v; want 204", v, err)
	}
	for _, k := range names {
		if e := jitDerivedForTest(t, r, k); jitDerivedCalls(e) == 0 {
			t.Errorf("%s's code was never called natively", k)
		}
	}
}

// A derived constructor natively constructed that leaves native code
// before its super() or after it has Go make its frame as a derived
// construction's (jitDerivedFrame): unbound before, the instance its
// super() gives the parent; bound after, the this the rest of its body
// writes. Each answer is the interpreter's.
func TestJITDerivedNativeUnwind(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		class P { constructor(k) { this.k = k } }
		class Mid extends P { constructor(o, p) { const k = o.k; super(k); this.m = p.m + this.k } }
		var o1 = { k: 1 }, p1 = { m: 10 }, o2 = { z: 0, k: 2 }, p2 = { y: 0, m: 20 }
		function run(n, o, p) { let s = 0; for (let i = 0; i < n; i++) { const x = new Mid(o, p); s += x.k * 100 + x.m } return s + ':' + Object.keys(new Mid(o, p)).join() }
	`
	rounds := []string{}
	for range 6 {
		rounds = append(rounds, `run(200, o1, p1)`)
	}
	rounds = append(rounds, `run(200, o2, p1)`, `run(200, o1, p2)`, `run(200, o2, p2)`, `run(200, o1, p1)`)
	r := jitAgreesForTest(t, setup, rounds...)
	if e := jitDerivedForTest(t, r, "Mid"); jitDerivedCalls(e) == 0 {
		t.Errorf("Mid's code was never called natively")
	}
	if r.jit.unwound == 0 {
		t.Errorf("no native callee left native code")
	}
}

// TestJITDerivedNativeConstruct's constructions, the collector marking:
// native, as when it does not mark, each receiver shaded in its pool
// before the call takes it (mir's poolShade), every register native code
// may keep given junk across the stores the barrier makes
// (jit.StoreRefClobber); every answer is the interpreter's. Go had made
// each, entering the constructor's code (jitMarkingCallee).
func TestJITDerivedNativeMarking(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitMarkingForTest(t)
	jitClobberStoresForTest(t)
	setup := `
		class A { constructor(x) { this.x = x } }
		class B extends A { constructor(x, y) { super(x); this.y = y } }
		class C extends B { constructor(x) { super(x, 2); this.z = x * this.y } }
		function make(n) { let s = 0; for (let i = 0; i < n; i++) { const b = new B(i, 1), c = new C(i); s += b.y + c.z } return s }
	`
	rounds := []string{}
	for range 6 {
		rounds = append(rounds, `make(300)`)
	}
	r := jitAgreesForTest(t, setup, rounds...)
	for _, name := range []string{"B", "C"} {
		if e := jitDerivedForTest(t, r, name); !jitEntryCodeForTest(r, e) || jitDerivedCalls(e) == 0 {
			t.Errorf("%s was not constructed natively while the collector marked: code %v, slow %v, %+v", name, jitEntryCodeForTest(r, e), e.entrySlow, e.ssaStats)
		}
	}
}

// A derived constructor's super() of a constructor of the script's is a
// native construction of the parent, as V8's super() calls it: the
// parent found by the running function's prototype, checked as the code
// was compiled for; its this the instance, a derived parent's unbound;
// the this bound its result, an object, or else the instance. A class of
// no constructor of its own skips to the code of the one it extends, as
// V8 skips a default derived constructor. DeltaBlue's constraints'
// shape: a base of their strength, a binary and a unary class, each
// subclass's super() natively the next one's, none a call of Go. A
// parent changed meanwhile is constructed with as super() then reads it.
func TestJITDerivedNativeSuper(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		class Abs { constructor(s) { this.strength = s; this.k = s.length } }
		class Bin extends Abs { constructor(a, b, s) { super(s); this.v1 = a; this.v2 = b } }
		class Eq extends Bin { constructor(a, b, s, list) { super(a, b, s); list.push(this) } }
		class Un extends Abs { constructor(v, s) { super(s); this.out = v } }
		class Stay extends Un {}
		class Other { constructor(s) { this.other = s } }

		function chain(n) {
			const list = []
			let s = 0
			for (let i = 0; i < n; i++) {
				const e = new Eq(i, i + 1, 's', list), u = new Stay(i, 'u')
				s += e.v1 + e.v2 + u.out + (list[i] === e ? 1 : 0) + (u.constructor === Stay ? 1 : 0) + (e.strength === 's' ? 1 : 0)
			}
			return s + ':' + new Set(list).size + ':' + Object.keys(new Eq(1, 2, 'x', [])).join() + ':' + Object.keys(new Stay(1, 'y')).join()
		}
	`
	rounds := []string{}
	for range 10 {
		rounds = append(rounds, `chain(300)`)
	}
	r := jitAgreesForTest(t, setup, rounds...)
	abs := jitHintForTest(r, jitClassForTest(t, r, "Abs"))
	bin, eq, un := jitDerivedForTest(t, r, "Bin"), jitDerivedForTest(t, r, "Eq"), jitDerivedForTest(t, r, "Un")
	if abs == nil {
		t.Fatal("Abs has no entry")
	}
	runtime.GC()
	defer holdCollectorNow(t)()
	absIn, binIn, unIn := jitDerivedCalls(abs), jitDerivedCalls(bin), jitDerivedCalls(un)
	goCalls := []uint64{eq.ssaStats.goCalls, bin.ssaStats.goCalls, un.ssaStats.goCalls}
	v, err := r.Run(compileForTest(t, `chain(300)`))
	// 3i + 4 a pass, summed over 300: 3 * 44850 + 1200.
	if err != nil || r.strGo(v.String()) != "135750:300:strength,k,v1,v2:strength,k,out" {
		t.Fatalf("chain(300) = %q, %v", r.strGo(v.String()), err)
	}
	// Abs's code by Bin's super() and Un's, Bin's by Eq's, Un's by the
	// construction of Stay, which runs its code -- each pass, and the two
	// constructions after the loop.
	for _, c := range []struct {
		name  string
		got   uint64
		was   uint64
		want  uint64
		entry *jitEntry
	}{{"Abs", jitDerivedCalls(abs), absIn, 602, abs}, {"Bin", jitDerivedCalls(bin), binIn, 301, bin}, {"Un", jitDerivedCalls(un), unIn, 301, un}} {
		if c.got-c.was != c.want {
			t.Errorf("%s's code was called natively %d times in a round, want %d", c.name, c.got-c.was, c.want)
		}
	}
	for i, e := range []*jitEntry{eq, bin, un} {
		if d := e.ssaStats.goCalls - goCalls[i]; d != 0 {
			t.Errorf("%s made %d calls of Go in a round, want none", []string{"Eq", "Bin", "Un"}[i], d)
		}
	}
	// Bin made to extend Other: its super() constructs Other, as it reads
	// it then; and back again.
	jitAgreesForTest(t, setup, append(rounds, `(Object.setPrototypeOf(Bin, Other), chain(50))`, `chain(50)`,
		`(Object.setPrototypeOf(Bin, Abs), chain(50))`)...)
	// A parent that leaves native code in a super() native code made, at a
	// shape it had not met: Go finishes it, and binds the subclass's this
	// to what it gave (jitSuperBound), whether the subclass's code goes on
	// natively after the call or not.
	leave := `
		class Leave { constructor(o) { this.v = o.k; this.n = o.k * 2 } }
		class Sub extends Leave { constructor(o) { super(o); this.w = this.v + this.n } }
		class Sub2 extends Sub { constructor(o, x) { super(o); this.x = x + this.w } }
		var o1 = { k: 1 }, o2 = { q: 0, k: 2 }, o3 = { r: 0, s: 0, k: 3 }
		function make(n, o) { let s = 0; for (let i = 0; i < n; i++) { const a = new Sub(o), b = new Sub2(o, i); s += a.w + b.x + (b instanceof Sub2 ? 1 : 0) } return s + ':' + Object.keys(new Sub2(o, 1)).join() }
	`
	lr := []string{}
	for range 6 {
		lr = append(lr, `make(200, o1)`)
	}
	jitAgreesForTest(t, leave, append(lr, `make(200, o2)`, `make(200, o3)`, `make(200, o1)`, `make(200, o2)`)...)
}

// jitClassForTest is the closure of the class name's constructor: a
// class is a lexical binding, not the global object's.
func jitClassForTest(t *testing.T, r *Runtime, name string) *closure {
	t.Helper()
	v, err := r.Run(compileForTest(t, name))
	if err != nil || !v.IsObject() || r.objFn(v.Object()) == nil || r.objFn(v.Object()).closure == nil {
		t.Fatalf("%s: %v, %v", name, v, err)
	}
	return r.objFn(v.Object()).closure
}

// One super() made twice: natively the first time, and the second, this
// bound, by a call of Go (jitRegSuperMade), which constructs the parent's
// own object and then throws, as the interpreter's super() does. The
// constructor's handler takes the throw in native code (jitRegCaught): no
// run of it leaves. The instance keeps what its first super() gave it
// ("a0"), as in Node.
func TestJITDerivedNativeSuperTwice(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	jitNativeCountsForTest(t)
	// Counted with the collector off, which the counts are not about.
	runtime.GC()
	defer holdCollectorNow(t)()
	setup := `
		class Abs { constructor(s) { this.strength = s; this.k = s.length } }
		class Twice extends Abs { constructor(n) { let err = ''; for (let i = 0; i < n; i++) { try { super('a' + i) } catch (e) { err = e.name + ': ' + e.message } } this.err = err } }
		function twice(n) { let last = '', s = 0; for (let i = 0; i < n; i++) { const o = new Twice(i % 5 === 4 ? 2 : 1); s += o.k; last = JSON.stringify(o) } return s + ':' + last }
	`
	rounds := []string{}
	for range 10 {
		rounds = append(rounds, `twice(100)`)
	}
	r := jitAgreesForTestWith(t, jitStressConfig{}, setup, rounds...)
	made := func() (s jitSSAStats, twice, abs uint64) {
		for k, x := range r.jit.regLearned {
			if fn := k.Value(); fn != nil && fn.Name == "Abs" {
				abs = jitDerivedCalls(x)
			}
		}
		e := jitDerivedForTest(t, r, "Twice")
		return e.ssaStats, jitDerivedCalls(e), abs
	}
	before, twice, abs := made()
	if v, err := r.Run(compileForTest(t, `''+twice(100)`)); err != nil || r.strGo(v.String()) != `200:{"strength":"a0","k":2,"err":"ReferenceError: super() has already been called"}` {
		t.Errorf("twice(100) = %q, %v", r.strGo(v.String()), err)
	}
	// Of an evaluation's 100 constructions, each a native call, 20 make
	// super() a second time.
	after, twice2, abs2 := made()
	type counts struct{ constructed, supers, goCalls, caught, exits uint64 }
	got := counts{twice2 - twice, abs2 - abs, after.goCalls - before.goCalls, after.caught - before.caught,
		after.hosts - before.hosts + after.guards - before.guards}
	if want := (counts{constructed: 100, supers: 100, goCalls: 20, caught: 20}); got != want {
		t.Errorf("twice(100): %+v, want %+v", got, want)
	}
}

// What a super() Go makes for native code throws is the constructor's
// handler's, this as it was: unbound where the parent threw, so that the
// handler's own super() binds it, and what an earlier super() bound it to
// where one had, native code then going on at the handler.
func TestJITSuperThrowsInHandler(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		class P { constructor(k, i) { this.k = k; if (k === 't') throw new RangeError('p' + i); this.i = i } }
		class Again extends P { constructor(k, i) { let e = ''; try { super(k, i) } catch (x) { e = x.message; try { e += this.k } catch (y) { e += y.name } super('ok', i + 1) } this.e = e } }
		class Bound extends P { constructor(k, i) { let e = ''; try { super('ok', i); super(k, i) } catch (x) { e = x.name + x.message + this.i } this.e = e } }
		class Loop extends P { constructor(k, i) { let e = ''; for (let j = 0; j < 3; j++) { try { super(j ? 'ok' : k, i + j) } catch (x) { e += x.message } } this.e = e } }
		class Field extends P { f = 7; constructor(k, i) { let e = ''; try { super(k, i) } catch (x) { e = x.message } if (e) super('ok', i); this.e = e + this.f } }
		class Finally extends P { constructor(k, i) { let e = 1; try { e = 2; super(k, i); e = 3 } catch (x) { return { e, m: x.message } } finally { e = 9 } this.e = e } }
		class Arrow extends P { constructor(k, i) { let e = ''; const g = () => this.i; try { super(k, i) } catch (x) { e = x.message; super('ok', i) } this.e = e + g() } }
		class Pass extends P { constructor(k, i) { super(k, i) } }
		class Nested extends Pass { constructor(k, i) { let e = ''; try { super(k, i) } catch (x) { e = x.message; try { super(k, i) } catch (y) { e += y.message } super('ok', 5) } this.e = e } }
		class Moved extends P { constructor(k, i) { let e = ''; try { super(k, i) } catch (x) { e = x.name + x.message } if (e) return { e }; this.e = e } }
		function go(K, n, m) { let s = ''; for (let i = 0; i < n; i++) { const o = new K(i % m === m - 1 ? 't' : 'n', i); s += JSON.stringify(o) + (o instanceof K) } return s }
		function moved(n) { let s = ''; Object.setPrototypeOf(Moved, Math.max); for (let i = 0; i < n; i++) s += JSON.stringify(new Moved('n', i)); Object.setPrototypeOf(Moved, P); return s + JSON.stringify(new Moved('n', 1)) }
	`
	var rounds []string
	for range 8 {
		for _, k := range []string{"Again", "Bound", "Loop", "Field", "Finally", "Arrow", "Nested", "Moved"} {
			for _, m := range []string{"1", "2", "5"} {
				rounds = append(rounds, "go("+k+", 100, "+m+")")
			}
		}
		rounds = append(rounds, "moved(50)")
	}
	for _, marking := range jitMarkingModes() {
		for _, c := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
			t.Run(fmt.Sprintf("marking=%v/%+v", marking, c), func(t *testing.T) {
				t.Parallel()
				jitNativeCountsForTest(t)
				if marking {
					jitMarkingForTest(t)
				}
				r := jitAgreesForTestWith(t, c, setup, rounds...)
				if c != (jitStressConfig{}) {
					return
				}
				if e := jitDerivedForTest(t, r, "Bound"); e.ssaStats.caught == 0 {
					countErrorf(t, "no throw of a second super() went to the handler natively: %+v", e.ssaStats)
				}
			})
		}
	}
}

// A construction with the code of the class a class of no constructor of
// its own extends (ssa.CallSite's Parent), whose code native callers may
// not call, is run by Go from its start (a call of Go), in a frame whose
// function is the one whose code it is (abi.Context's Function), which its
// super() reads its parent from: not the class constructed, its callee,
// whose parent is that function, which super() would construct again with
// its own arguments -- in AWFY's DeltaBlue, a UnaryConstraint's
// constructor, run for an EditConstraint, ran itself again with its
// strength for its variable, and its variable's methods were undefined.
// Go enters a callee so where a call of Go cannot make the call: one of
// more operands than a call of Go takes (abi.MaxGoArgs).
func TestJITDerivedParentCodeEntered(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		class Base { constructor(s) { this.s = s } }
		class Mid extends Base { constructor(v, s, a, b, c, d, e, f, g, h, i, j, k, l, m, n) { super(s); this.v = v + (n | 0) } }
		class Leaf extends Mid { tag() { return 1 } }
		function sum(o) { return o.v + o.s.length + (o instanceof Base ? 1 : 0) + o.tag() }
		function wide(n) {
			let t = 0
			for (let i = 0; i < n; i++) t += sum(new Leaf(i, 's' + i, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1))
			return t
		}
`
	for _, run := range []string{"wide"} {
		t.Run(run, func(t *testing.T) {
			want := newTestRuntime(t, Config{})
			t.Cleanup(func() { want.Close(); want.ReleaseClosed() })
			r := jitRuntimeForTest(t, Config{JIT: true})
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, setup)); err != nil {
					t.Fatal(err)
				}
			}
			src := "String(" + run + "(200))"
			agree := func() {
				t.Helper()
				wv, err := want.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				gv, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatalf("%s: %v", src, err)
				}
				if got, w := r.strGo(gv.String()), want.strGo(wv.String()); got != w {
					t.Fatalf("%s: got %s, interpreter %s", src, got, w)
				}
			}
			for range 4 {
				agree()
			}
			mid := jitDerivedForTest(t, r, "Mid")
			link := jitEntryLinkForTest(mid)
			if !jitEntryCodeForTest(r, mid) || link == nil || link.in == 0 {
				t.Fatalf("Mid's code is not called natively: %+v", mid)
			}
			// Mid's code no native caller may call: Go runs it from its
			// start.
			mid.notNative, link.entry, link.body, mid.nativeRetry = true, 0, 0, 0
			r.jitBridgeWordsForTest()
			// The register form's native callers leave a call of code
			// they may not call to Go, a call of Go (jitLink's
			// clearCode) -- here of more operands than the context
			// holds, read from the callee's window (mir's
			// windowGoCall) -- which constructs with the class, its
			// frame the interpreter's, and goes on natively after it. No
			// exit.
			hosts, goCalls := r.jit.hosts, r.jit.goCalls
			agree()
			if r.jit.goCalls == goCalls || r.jit.hosts != hosts {
				t.Errorf("Go made %d of the constructions, %d exits", r.jit.goCalls-goCalls, r.jit.hosts-hosts)
			}
		})
	}
}

// A super() native code makes calls its parent natively (ssa.CallSite's
// Super) -- never inlined in it: the frame a super() constructs with is
// the parent's own, its this the instance's binding, its function the
// running one's prototype. A parent its code may inline with the calls it
// makes was taken for one of the native calls a compile again inlines,
// its super() then made by Go at an
// exit each time, its target no native call of the code's: in AWFY's
// DeltaBlue, a UnaryConstraint's super() of AbstractConstraint, which
// calls Strength.of, at every construction; here Abs calls norm. Each round agrees with the
// interpreter; in the warm rounds the subclass's code leaves native code
// at no super().
func TestJITDerivedSuperNotInlined(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		function norm(s) { return s.length * 7 + s.charCodeAt(0) }
		class Abs { constructor(s) { this.strength = norm(s); this.s = s } }
		class Un extends Abs { constructor(v, s) { super(s); this.out = v } }
		class Stay extends Un {}
		function make(n) {
			let t = 0
			for (let i = 0; i < n; i++) { const u = new Un(i, 'ab'), w = new Stay(i, 'c'); t += u.out + u.strength + w.strength }
			return t
		}`
	rounds := []string{}
	for range 8 {
		rounds = append(rounds, `make(300)`)
	}
	r := jitAgreesForTest(t, setup, rounds...)
	un := jitDerivedForTest(t, r, "Un")
	var fn *bytecode.Function
	// Its life's pcs are register pcs (jitLearned's reg).
	if k, ok := jitRegKeyOfLifeForTest(r, un); ok {
		fn = k.Value()
	}
	for _, x := range un.inlines {
		if rc := fn.RegCode(); rc != nil && int(x.pc) < len(rc.Code) {
			if op := rc.Code[x.pc].Op(); op == bytecode.RSuperCall || op == bytecode.RSuperForward || op == bytecode.RSuperSpread {
				t.Errorf("Un's code inlines its super() at %d", x.pc)
			}
		}
	}
	link := jitEntryLinkForTest(un)
	if link == nil {
		t.Fatalf("Un's code has no link: %+v", un)
	}
	hosts, in := un.ssaStats.hosts, link.in
	if _, err := r.Run(compileForTest(t, `make(300)`)); err != nil {
		t.Fatal(err)
	}
	// Called natively at each construction, Un's and Stay's, which runs
	// Un's code, and leaving at none.
	if d := link.in - in; d < 600 {
		t.Errorf("Un's code was called natively %d times in a round of 600 constructions", d)
	}
	if d := un.ssaStats.hosts - hosts; d != 0 {
		t.Errorf("Un's code left native code %d times in a round", d)
	}
}

// A derived constructor that makes arrows is constructed natively too: an
// arrow made once its super() has bound this captures this's value, which
// the binding holds from then on, Go making the arrow on the native
// callee's frame; one made before super() shares a binding not yet
// initialized, which only a frame of the VM's has, and its making leaves
// native code, Go finishing the construction. A constructor whose arrows
// all come after its super()s (jitRegArrowBeforeSuper) has its super() made
// natively, and Go, making an arrow on a frame it entered the code with,
// binds the frame's this as that super() bound it (jitBindThis). Each
// arrow, called later, reads the this its constructor bound -- and one
// read before super(), called before it, throws the interpreter's
// ReferenceError. Every answer is the interpreter's, and the constructions
// of the classes whose arrows come after super() are native calls, with
// no call of Go of the constructing function's.
func TestJITDerivedNativeConstructArrows(t *testing.T) {
	jitOSRAtCompileForTest(t)
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		class A { constructor(x) { this.x = x } }
		class B extends A { constructor(x, y) { super(x); this.y = y; this.get = () => this.x + this.y } }
		class C extends B { constructor(x) { super(x, 2); const k = 3; this.add = (d) => this.get() + d + k } }
		class E extends A { constructor(x) { const f = () => this.x * 10; super(x); this.f = f } }
		class T extends A { constructor(x, early) { const f = () => this.x; if (early) f(); super(x); this.f = f } }
		class L extends A { constructor(x) { let f; for (let i = 0; i < 2; i++) { if (i) super(x); else f = () => this.x + 1 } this.f = f } }
		class W extends A { constructor(x) { super(x); let s = 0; for (let i = 0; i < 3; i++) s += i; this.f = () => this.x + s; this.v = this.f() } }
		class P extends A { constructor(x) { const f = () => this.x * 10; let s = 0; for (let i = 0; i < 3; i++) s += i; super(x + s); this.f = f; this.v = f() } }
		var last
		function make(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				const b = new B(i, 1), c = new C(i)
				s += b.y + c.y + c.x
				last = [b, c]
			}
			return s
		}
		function probe() { return last[0].get() + ':' + last[1].add(5) + ':' + Object.keys(last[1]).join() }
		function early(n) {
			let s = 0
			for (let i = 0; i < n; i++) {
				try { s += new T(i, i % 50 === 49).f() + new E(i).f() + new L(i).f() } catch (e) { s += e.constructor === ReferenceError ? 1000 : -1 }
			}
			return s
		}
	`
	rounds := []string{}
	for range 10 {
		rounds = append(rounds, `make(300)`, `probe()`, `early(100)`, `[new W(1).f(), new W(2).v, new P(1).f(), new P(2).v].join()`)
	}
	r := jitAgreesForTest(t, setup, rounds...)
	for _, name := range []string{"W", "P"} {
		if w := jitDerivedForTest(t, r, name); !jitEntryCodeForTest(r, w) || w.ssaStats.entries == 0 {
			t.Errorf("%s's own code never entered by Go: %+v", name, w)
		}
	}
	b, c := jitDerivedForTest(t, r, "B"), jitDerivedForTest(t, r, "C")
	m := jitNativeForTest(t, r, "make")
	runtime.GC()
	defer holdCollectorNow(t)()
	bIn, cIn, goCalls := jitDerivedCalls(b), jitDerivedCalls(c), m.ssaStats.goCalls
	if v, err := r.Run(compileForTest(t, `''+make(300)`)); err != nil || r.strGo(v.String()) != "45750" {
		t.Fatalf("make(300) = %s, %v; want 45750", r.strGo(v.String()), err)
	}
	// B's code twice a pass, for new B and C's super(); C's once.
	if d := jitDerivedCalls(b) - bIn; d != 600 {
		t.Errorf("B's code was called natively %d times in a round, want 600", d)
	}
	if d := jitDerivedCalls(c) - cIn; d != 300 {
		t.Errorf("C's code was called natively %d times in a round, want 300", d)
	}
	if d := m.ssaStats.goCalls - goCalls; d != 0 {
		t.Errorf("make made %d calls of Go in a round, want none", d)
	}
	if v, err := r.Run(compileForTest(t, `probe()`)); err != nil || r.strGo(v.String()) != "300:309:x,y,get,add" {
		t.Errorf("probe() = %s, %v; want 300:309:x,y,get,add", r.strGo(v.String()), err)
	}
	jitDifferential(t, setup+`; [make(200), probe(), early(100), make(200), probe(), new W(1).f(), new W(2).v, new P(1).f(), new P(2).v].join()`)
}

// An arrow a derived constructor made in a frame of the VM's shares the
// constructor's this binding (lexThisRef); once a super() has bound it,
// it changes no more, and a native call of the arrow gives it the
// binding's value as its this, checking at each call that the binding is
// bound (mir's arrowBound). One called before its constructor's super()
// is Go's call, which throws the interpreter's ReferenceError. Every
// answer is the interpreter's, and the loop calling the bound arrows makes
// no call of Go.
func TestJITArrowSharedBindingCalled(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		class A { constructor(x) { this.x = x } }
		class H extends A { constructor(x) { super(x); this.h = () => this.x * 2; this.g = (d) => this.h() + d } }
		// Made in the interpreter (with is no native code's), whose arrows
		// share the binding.
		function mk(i) { with ({}) { return new H(i) } }
		var hs = []
		for (let i = 0; i < 40; i++) hs.push(mk(i))
		function callAll(n) { let s = 0; for (let k = 0; k < n; k++) for (let j = 0; j < hs.length; j++) { const o = hs[j]; s += o.g(k) + o.h() } return s }
		class U extends A { constructor(x, early) { const f = () => this.x; let s = 0; for (let i = 0; i < 2; i++) s += i; if (early) s += f(); super(x + s); this.f = f } }
		function us(n) { let s = 0; for (let i = 0; i < n; i++) { try { s += new U(i, i % 40 === 39).f() } catch (e) { s += e instanceof ReferenceError ? 1000 : -1 } } return s }
		// One arrow's function met at callIt's call bound and, from inside
		// its constructor before super(), not.
		function callIt(f, n) { let s = 0; for (let i = 0; i < n; i++) s += f(); return s }
		class V extends A { constructor(x, early) { const f = () => this.x + 1; if (early) callIt(f, 1); super(x); this.f = f } }
		function mkV(i, early) { with ({}) { return new V(i, early) } }
		var vs = []
		for (let i = 0; i < 20; i++) vs.push(mkV(i, false))
		function drive(n) { let s = 0; for (let k = 0; k < n; k++) for (let j = 0; j < vs.length; j++) s += callIt(vs[j].f, 2); return s }
		function early(n) { let s = 0; for (let i = 0; i < n; i++) { try { mkV(i, true) } catch (e) { s += e instanceof ReferenceError ? 1 : -1000 } } return s }
	`
	rounds := []string{}
	for range 6 {
		rounds = append(rounds, `callAll(20)`, `us(80)`, `drive(10)`, `early(5)`)
	}
	r := jitAgreesForTest(t, setup, rounds...)
	if fd := r.objFn(r.objGetOwn(r.objElems(r.objGetOwn(r.global, r.atoms.intern("hs")).value().Object())[0].Object(), r.atoms.intern("h")).value().Object()); fd.extra == nil || fd.extra.lexThisRef == nil || !fd.extra.lexThisRef.init {
		t.Fatalf("hs[0].h shares no bound binding: %+v", fd.extra)
	}
	m := jitNativeForTest(t, r, "callAll")
	runtime.GC()
	defer holdCollectorNow(t)()
	goCalls := m.ssaStats.goCalls
	if v, err := r.Run(compileForTest(t, `''+callAll(20)`)); err != nil || r.strGo(v.String()) != "70000" {
		t.Fatalf("callAll(20) = %s, %v; want 70000", r.strGo(v.String()), err)
	}
	if d := m.ssaStats.goCalls - goCalls; d != 0 {
		t.Errorf("callAll made %d calls of Go in a round, want none", d)
	}
	jitDifferential(t, setup+`; [callAll(10), us(80), callAll(10), drive(10), early(5), drive(5)].join()`)
}

// An arrow a derived constructor made in a frame of the VM's, sharing
// its this binding, bound, is learned at a native call from the function
// called, which no site's cache holds (jitRegSharedArrow), given code for
// its native callers (jitRegKnownCallee), and called natively; its own
// code reads this by this_bound as its register 1, which holds the value
// bound wherever the code runs -- Go enters it only once the binding is
// bound, writing the value there (jitRegThisBound), a native call only so
// (mir's arrowBound) -- checked, Go throwing where it is not, as V8's
// code checks the hole of the this its context holds. Before, a call of
// one was Go's at every call: its site learned nothing, and its code,
// called natively, left native code at every read of this (jitRegWhole
// leaves a level's this to the exit), judged to leave too often. Every
// answer is the interpreter's, one read before super() throwing its
// ReferenceError, and each call of the loop's is native.
func TestJITArrowSharedBindingNative(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `
		class A { constructor(x) { this.x = x } }
		class H extends A { constructor(x) { super(x); this.h = () => this.x * 2 } }
		class E extends A { constructor(x) { const f = () => this.x; f(); super(x) } }
		// Made in the interpreter (with is no native code's), whose arrows
		// share the binding.
		function mk(i) { with ({}) { return new H(i) } }
		var hs = []
		for (let i = 0; i < 40; i++) hs.push(mk(i))
		function callAll(n) { let s = 0; for (let k = 0; k < n; k++) for (let j = 0; j < hs.length; j++) s += hs[j].h(); return s }
		function early() { try { with ({}) new E(1) } catch (e) { return e.constructor.name } }`
	rounds := []string{}
	for range 6 {
		rounds = append(rounds, `callAll(20)`, `early()`)
	}
	r := jitAgreesForTest(t, setup, rounds...)
	v, err := r.Run(compileForTest(t, `hs[0].h`))
	if err != nil || !v.IsObject() || r.objFn(v.Object()) == nil {
		t.Fatalf("hs[0].h: %v, %v", v, err)
	}
	cl := r.objFn(v.Object()).closure
	m := jitNativeForTest(t, r, "callAll")
	runtime.GC()
	defer holdCollectorNow(t)()
	in, goCalls := jitLinkInForTest(r, cl), m.ssaStats.goCalls
	if v, err := r.Run(compileForTest(t, `''+callAll(20)`)); err != nil || r.strGo(v.String()) != "31200" {
		t.Fatalf("callAll(20) = %s, %v; want 31200", r.strGo(v.String()), err)
	}
	if d := jitLinkInForTest(r, cl) - in; d != 800 {
		t.Errorf("the arrows were called natively %d times in a round of 800", d)
	}
	if d := m.ssaStats.goCalls - goCalls; d != 0 {
		t.Errorf("callAll made %d calls of Go in a round, want none", d)
	}
	if v, err := r.Run(compileForTest(t, `early()`)); err != nil || r.strGo(v.String()) != "ReferenceError" {
		t.Errorf("early() = %s, %v; want ReferenceError", r.strGo(v.String()), err)
	}
}

// TestJITConstructsWithWhichClass: whether native code constructs with a class, and with
// which code, is asked of classes without constructors, each of which extends the one
// before it, over each kind of base.
func TestJITConstructsWithWhichClass(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	// sub's classes are all of one code, which the first of them have run.
	if _, err := r.Run(compileForTest(t, `
		function sub(C, n) { while (n-- > 0) C = class extends C {}; return C }
		var bases = {
			base: class { constructor() { this.a = 1 } },
			plain: function () { this.a = 1 },
			fields: class extends Object { f = 1 },
			own: class extends Object { constructor() { super(); this.a = 1 } },
			native: Array,
			bound: Object.assign(function () {}.bind(), {prototype: {}}),
		};
		for (var k in bases) for (var i = 0; i < 5; i++) new bases[k], new (sub(bases[k], 1)), new (sub(bases[k], 2))`)); err != nil {
		t.Fatal(err)
	}
	class := func(base string, n int) Object {
		v, err := r.Run(compileForTest(t, fmt.Sprintf("globalThis.last = sub(bases.%s, %d)", base, n)))
		if err != nil {
			t.Fatal(err)
		}
		return v.Object()
	}
	// A class is constructed with its own code, or with that of the class it extends
	// where that one is constructed with its own: so by turns.
	for base, own := range map[string]bool{"base": true, "plain": true, "fields": true, "own": true, "native": false, "bound": false} {
		for _, n := range []int{0, 1, 2, 3, 4, 5, 8, 9} {
			o := class(base, n)
			want := own == (n%2 == 0)
			if got := r.jitRegConstructable(o, 0); got != want {
				t.Errorf("%d classes over %s: constructed with its own code %v, want %v", n, base, got, want)
			}
			parent := Object(0)
			if n > 0 && !want {
				parent = r.objProto(o)
			}
			if got := r.jitRegDerivedBase(o, 0); got != parent {
				t.Errorf("%d classes over %s: constructed with the class %#x, want %#x", n, base, got, parent)
			}
		}
	}
}
