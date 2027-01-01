//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// jitMegaSetup makes receivers of more shapes than a read is compiled for
// (jitPropertyCases): objects of nine classes, each a subclass of Base two
// prototypes down, as Box2D's contacts are, or three, a class of its
// own's; some give themselves another field, some their prototype a
// method of Base's name, a getter, or another prototype.
const jitMegaSetup = `function inherit(y,w){function K(){};K.prototype=w.prototype;y.prototype=new K;y.prototype.constructor=y}
	function Base(){this.m_flags=0;this.m_next=null}
	Base.prototype.IsSensor=function(){return (this.m_flags&1)==1};
	Base.prototype.kind=7;
	var classes=[];
	for(let k=0;k<9;k++){const C=function(){Base.call(this);this['f'+k]=k;if(k&1)this.extra=k};
		if(k==8){const M=function(){};inherit(M,Base);inherit(C,M)}else inherit(C,Base);
		C.prototype['Evaluate'+k]=function(){};classes.push(C)}
	function list(n){let l=null;for(let i=0;i<n;i++){const o=new classes[i%9]();o.m_flags=i&3;o.m_next=l;l=o}return l}
	var objs=list(90);
	function walk(n){let s=0;for(let j=0;j<n;j++)for(let b=objs;b;b=b.m_next){if(b.IsSensor()==true)s++}return s}
	function kinds(n){let s=0;for(let j=0;j<n;j++)for(let b=objs;b;b=b.m_next)s+=b.kind;return s}
	function shadow(n){const before=walk(n);classes[3].prototype.IsSensor=function(){return true};const after=walk(n);
		delete classes[3].prototype.IsSensor;return before+":"+after+":"+walk(n)}
	function replaced(n){const f=Base.prototype.IsSensor,before=walk(n);Base.prototype.IsSensor=function(){return this.m_flags>1};
		const after=walk(n);Base.prototype.IsSensor=f;return before+":"+after+":"+walk(n)}
	function kindGetter(n){const before=kinds(n);Object.defineProperty(classes[5].prototype,"kind",{get(){return 100},configurable:true});
		const after=kinds(n);delete classes[5].prototype.kind;return before+":"+after+":"+kinds(n)}
	function reproto(n){const o=objs.m_next.m_next;const p=Object.getPrototypeOf(o);const before=kinds(n);
		Object.setPrototypeOf(o,{kind:-50,IsSensor(){return false}});const after=kinds(n)+":"+walk(n);
		Object.setPrototypeOf(o,p);return before+":"+after+":"+kinds(n)}
	function removed(n){const before=kinds(n);delete Base.prototype.kind;const after=kinds(n);Base.prototype.kind=7;return before+":"+after+":"+kinds(n)}
	function own(n){const before=kinds(n);objs.kind=1;const after=kinds(n);delete objs.kind;return before+":"+after+":"+kinds(n)}
	for(let b=objs,i=0;b;b=b.m_next,i++)if(i%3==0)b.child1=b;
	function leaves(n){let c=0;for(let j=0;j<n;j++)for(let b=objs;b;b=b.m_next){if(b.child1==null)c++}return c}
	function protoChild(n){const before=leaves(n);classes[4].prototype.child1=1;const mid=leaves(n);delete classes[4].prototype.child1;
		Object.prototype.child1=2;const after=leaves(n);delete Object.prototype.child1;return before+":"+mid+":"+after+":"+leaves(n)}
	function nullProto(n){const o=Object.create(null);o.m_next=null;o.m_flags=0;const keep=objs.m_next;objs.m_next=o;
		const r=leaves(n);objs.m_next=keep;return r}`

// A read of a property of its receivers' prototypes, at a site that met
// more shapes than it is compiled for, finds it natively in the runtime's
// megamorphic cache (abi.MegaCache), along the prototypes the entry names
// with their shapes, as V8's megamorphic loads probe its stub cache: a
// method of a base class, read of objects of nine subclasses; and so does
// a read of a property none of them has (abi.MegaAbsent), a child only
// some have. Every answer is the interpreter's, after a prototype's method
// is shadowed, replaced, made a getter, deleted, a prototype given the
// missing property, or an object given another prototype, none, or a
// property of its own -- with the collector marking too.
func TestJITMegamorphicPrototypes(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	cases := []string{`walk(3)`, `kinds(3)`, `walk(4)`, `leaves(3)`, `shadow(3)`, `replaced(3)`, `kindGetter(3)`, `reproto(3)`, `removed(3)`, `own(3)`,
		`walk(2)`, `leaves(4)`, `protoChild(3)`, `nullProto(3)`, `leaves(2)`}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			want := newTestRuntime(t, Config{})
			r := jitRuntimeForTest(t, Config{JIT: true})
			for _, rt := range []*Runtime{want, r} {
				if _, err := rt.Run(compileForTest(t, jitMegaSetup)); err != nil {
					t.Fatal(err)
				}
			}
			for round := 0; round < 3; round++ {
				for _, c := range cases {
					wv, werr := want.Run(compileForTest(t, "String("+c+")"))
					gv, gerr := r.Run(compileForTest(t, "String("+c+")"))
					if werr != nil || gerr != nil {
						t.Fatalf("marking %v, round %d, %s: %v, interpreter's %v", marking, round, c, gerr, werr)
					}
					if got, w := r.strGo(gv.String()), want.strGo(wv.String()); got != w {
						t.Fatalf("marking %v, round %d, %s: got %s, interpreter %s", marking, round, c, got, w)
					}
				}
			}
			want.Close()
			want.ReleaseClosed()
			// Once the cache has the entries, the reads never leave native
			// code, though they met nine shapes: in a runtime of its own,
			// whose code nothing has made leave for Go too often, and with
			// the collector held off: a collection's end empties the cache,
			// as V8's ClearStubCaches does (jitState's flush), and a method
			// read then leaves once for each receiver's shape to fill it
			// again -- walk's 17 exits, a collection ending at any time.
			jitCollectorHeldForTest(t)
			r = jitRuntimeForTest(t, Config{JIT: true})
			if _, err := r.Run(compileForTest(t, jitMegaSetup)); err != nil {
				t.Fatal(err)
			}
			for _, c := range []string{`walk(3)`, `kinds(3)`, `leaves(3)`, `walk(3)`, `kinds(3)`, `leaves(3)`} {
				if _, err := r.Run(compileForTest(t, c)); err != nil {
					t.Fatal(err)
				}
			}
			// A method added to Base.prototype gives it another shape, which
			// the code's cases no longer name: the reads find the chain as it
			// is in the cache, filled at their first exits, and leave no more.
			// (Twice: code a deoptimization invalidated meanwhile is compiled
			// again once the interpreter has run it its budget, and its
			// megamorphic reads' first exits fill the cache then.)
			for _, c := range []string{`Base.prototype.Other=function(){};kinds(2)`, `walk(2)`, `leaves(2)`, `kinds(2)`, `walk(2)`, `leaves(2)`} {
				if _, err := r.Run(compileForTest(t, c)); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"walk", "kinds", "leaves"} {
				cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern(name)).value().Object()).closure
				e, code := jitStatsOfForTest(r, cl)
				if e == nil {
					t.Fatalf("marking %v: %s was not compiled: %+v", marking, name, e)
				}
				before := e.ssaStats
				if _, err := r.Run(compileForTest(t, name+`(50)`)); err != nil {
					t.Fatal(err)
				}
				st := e.ssaStats
				if _, now := jitStatsOfForTest(r, cl); now != code || st.work-before.work < 4500 {
					t.Fatalf("marking %v: %s(50) did not run natively: %+v, before %+v", marking, name, st, before)
				}
				if left := st.hosts - before.hosts; left != 0 {
					t.Errorf("marking %v: %s(50) left native code %d times", marking, name, left)
				}
			}
		})
	}
}

// The megamorphic cache's fills allocate nothing: an entry along a chain
// -- a prototype's property, one none of them has, an addition -- is
// written in place, its chain into one of its set's own (megaTables), as
// V8's stub cache's entries are. Each fill had allocated its chain, before
// the walk had even decided to fill: a megamorphic site meeting a new
// prototype at each turn (Object.create({ x: j }), then o.y = 1) allocated
// two at each, which the collector marked, object_create_fresh's 325 ns
// become 467. More receivers than the cache's ways, of shapes of their
// own, displace each other's entries, and every entry left still answers
// along a chain no other entry of its set holds.
func TestJITMegaFillAllocatesNothing(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	holdCollector(t)
	r := jitRuntimeForTest(t, Config{JIT: true})
	const n = 3 * abi.MegaEntries
	if _, err := r.Run(compileForTest(t, fmt.Sprintf(`
		var before = [], after = []
		for (let i = 0; i < %d; i++) {
			const C = function () {}
			C.prototype.x = i
			before.push(new C())
			const o = new C()
			o.y = 1
			after.push(o)
		}`, n))); err != nil {
		t.Fatal(err)
	}
	r.jitState()
	r.jit.megaBack()
	objs := func(name string) []Object {
		arr := r.objGetOwn(r.global, r.atoms.intern(name)).value()
		out := make([]Object, n)
		for i := range out {
			v, err := r.getValueProp(arr, Atom(atomIndexTag|uint32(i)))
			if err != nil || !v.IsObject() {
				t.Fatal(v, err)
			}
			out[i] = v.Object()
		}
		return out
	}
	before, after := objs("before"), objs("after")
	x, y, none := r.atoms.intern("x"), r.atoms.intern("y"), r.atoms.intern("none")
	fill := func() {
		for i := range n {
			r.jitMegaFillProto(before[i], x)
			r.jitMegaFillProto(before[i], none)
			r.jitMegaFillAdd(after[i], r.objShape(before[i]), y)
		}
	}
	fill()
	if got := allocsPerRun(t, r, 5, 0, fill); got != 0 {
		t.Fatalf("%d fills allocated %v times", 3*n, got)
	}
	answered := 0
	for i := n - 64; i < n; i++ {
		if r.jit.megaAnswers(before[i], x) {
			answered++
		}
	}
	if answered < 32 {
		t.Fatalf("%d of the last 64 receivers' reads answered: too few fills to test", answered)
	}
	chained, near, adds := 0, 0, 0
	for base := 0; base < abi.MegaEntries; base += abi.MegaWays {
		set := r.jit.mega[base:][:abi.MegaWays]
		for w, e := range set {
			if e.Index&abi.MegaNear != 0 {
				near++ // names its prototype, along no chain
			}
			if e.Chain == nil || e.Index&abi.MegaCell != 0 {
				continue
			}
			chained++
			if e.Next != 0 {
				adds++
			}
			if !slices.Contains(chainAddrs(r.jit.megaHeld.chains[base:][:abi.MegaWays]), (*abi.MegaChain)(e.Chain)) {
				t.Fatalf("entry %d of set %d: a chain not of its set's own", w, base)
			}
			for _, o := range set[w+1:] {
				if o.Index&abi.MegaCell == 0 && o.Chain == e.Chain {
					t.Fatalf("set %d: two entries share a chain", base)
				}
			}
		}
	}
	if chained+near != abi.MegaEntries || chained < abi.MegaEntries/2 || near == 0 || adds == 0 {
		t.Fatalf("%d of %d entries along a chain and %d of a first prototype, %d additions: the cache not filled with chains to test", chained, abi.MegaEntries, near, adds)
	}
}

// chainAddrs is the addresses of chains' elements.
func chainAddrs(chains []abi.MegaChain) []*abi.MegaChain {
	out := make([]*abi.MegaChain, len(chains))
	for i := range chains {
		out[i] = &chains[i]
	}
	return out
}

// Scopes made as objects, each on a fresh parent, as an interpreter
// written in JavaScript makes them. Neither the read nor the addition
// should give a prototype used once a layout of its own. A second
// object on the same prototype still does (newCreated).
func TestJITPrototypesUsedOnceKeepTheirLayout(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const setup = `
		var last;
		function scopes(n) {
			var j, s = 0, a, b;
			for (j = 0; j < n; j++) {
				a = Object.create({ base: j });
				a.i = j;
				b = Object.create(a);
				b.v = 1;
				s += b.base + b.i + b.v;
			}
			last = a;
			return s;
		}`
	r, run := jitTierRuntimeForTest(t, 1, setup)
	for range 5 {
		run(`scopes(500)`)
	}
	if st := r.JITStats(); st.SSAEntries == 0 {
		t.Fatalf("scopes never ran natively: %+v", st)
	}
	if v, err := r.Run(compileForTest(t, `''+scopes(500)`)); err != nil || r.strGo(v.String()) != "250000" {
		t.Fatalf("scopes(500) = %v, %v; want 250000", v, err)
	}
	a := globalObject(r, "last")
	if r.objFlags(a)&objPolyProto == 0 || r.objShape(a) == nil || r.objShape(a).unique {
		t.Fatal("the middle object lost its shared layout")
	}
	p := r.objProto(a)
	if p == 0 || r.objShape(p) == nil || r.objShape(p).unique {
		t.Fatalf("the last turn's parent, used once as a prototype, has a layout of its own: %+v", p)
	}
}

// A short chain may have two objects of the same shape with different
// prototypes. Its entry must check each link, including the one loaded
// from a slot, before it can answer a read or an absence.
func TestJITMegaChainPrototypeSlot(t *testing.T) {
	t.Parallel()
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			if _, err := r.Run(compileForTest(t, `
				var mid = Object.create({x: 1}), child = Object.create(mid);
				var other = Object.create(Object.create({x: 2}));
				var changed = Object.create(Object.create({y: 4, x: 5}));
			`)); err != nil {
				t.Fatal(err)
			}
			r.jitState()
			r.jit.megaBack()
			mid, child, other := globalObject(r, "mid"), globalObject(r, "child"), globalObject(r, "other")
			if r.objFlags(mid)&objPolyProto == 0 || r.objShape(mid) != r.objShape(r.objProto(other)) || r.objShape(child) != r.objShape(other) {
				t.Fatal("expected shared shapes with distinct prototypes")
			}
			shape := r.objShape(mid)
			x, y := r.atoms.intern("x"), r.atoms.intern("y")
			r.jitMegaFillProto(child, x)
			if !r.jitMegaFillProto(child, y) || r.objShape(mid) != shape || r.objFlags(mid)&objPolyProto == 0 {
				t.Fatal("filling a short chain changed its prototype's layout or lost the absence")
			}
			for _, key := range []Atom{x, y} {
				if !r.jit.megaAnswers(child, key) || !r.jit.megaAnswers(other, key) {
					t.Fatal("identical layouts should share a chain")
				}
				if r.jit.megaAnswers(globalObject(r, "changed"), key) {
					t.Fatal("a different layout beyond a shared link matched")
				}
			}
			v, err := r.Run(compileForTest(t, `
				Object.setPrototypeOf(mid, {x: 3, y: 4});
				[child.x, child.y, other.x].join("|")
			`))
			if err != nil || r.strGo(v.String()) != "3|4|2" {
				t.Fatalf("reads after changing the prototype: %v, %v", v, err)
			}
			if r.jit.megaAnswers(child, x) || r.jit.megaAnswers(child, y) {
				t.Fatal("a chain still answered through a replaced prototype")
			}
			if _, err := r.Run(compileForTest(t, `
				var left = Object.create(Object.create({x: 1}));
				var right = Object.create(Object.create({x: 2}));
				function read(o) { return o.x + (o.y || 0) }
				for (let i = 0; i < 10000; i++) {
					if (read(i & 1 ? left : right) !== (i & 1 ? 1 : 2))
						throw Error("wrong holder");
				}
				if (read(changed) !== 9) throw Error("stale layout");
			`)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A miss may use the data slot its fill found, but only for that read.
// Changing a prototype to an accessor must send the next read to script.
func TestJITMegaFillRead(t *testing.T) {
	t.Parallel()
	regBothMarkingParallel(t, func(t *testing.T) {
		r := jitRuntimeForTest(t, Config{JIT: true})
		run := func(src string) Value {
			t.Helper()
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		run(fmt.Sprintf(`var parent = { x: 42 }, near = Object.create(parent), far = near, hits = 0;
			for (var i = 0; i < %d; i++) far = Object.create(far)`, abi.MegaDepth))
		r.jitState().megaBack()
		x, missing := r.atoms.intern("x"), r.atoms.intern("missing")
		for _, name := range []string{"near", "far"} {
			o := globalObject(r, name)
			if slot, ok := r.jitMegaFillRead(Obj(o), x); !ok || slot == nil || !slot.IsNumber() || slot.Number() != 42 {
				t.Fatalf("%s.x: got %v, %v", name, slot, ok)
			}
			if slot, ok := r.jitMegaFillRead(Obj(o), missing); !ok || slot == nil || !slot.IsUndefined() {
				t.Fatalf("%s.missing: got %v, %v", name, slot, ok)
			}
		}
		run(`Object.defineProperty(parent, "x", { get() { hits++; return this === near ? 1 : 2 } })`)
		for _, name := range []string{"near", "far"} {
			if slot, ok := r.jitMegaFillRead(Obj(globalObject(r, name)), x); ok || slot != nil {
				t.Fatalf("%s.x: fill answered an accessor", name)
			}
		}
		if got := r.strGo(run(`[hits, near.x, far.x, hits].join()`).String()); got != "0,1,2,2" {
			t.Fatalf("getter calls: got %s", got)
		}
	})
}
