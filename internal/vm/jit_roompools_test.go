//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// roomPoolsSetup makes constructors that are closures of one code, sets of
// six to ten of them by name, and for each set a site of its own that
// constructs with them by turns: make(set, n) is the n objects, fresh(set,
// n) with constructors made anew. The sets differ in how many properties
// their objects come to: named by the body, by the classes it extends, or
// by nothing.
func roomPoolsSetup() string {
	sets := []string{"same", "wide", "oneWide", "opt", "mixin", "oneMixin", "mixinSame", "all"}
	var b strings.Builder
	b.WriteString(`
	const same = k => class { constructor(x) { this.a = x; this.b = k } };
	const wide = k => function (x) { this.a = x; for (let j = 0; j < k; j++) this['p' + j] = j };
	const opt = k => class { constructor(x) { this.a = x; if (k === 5) { this.b = 1; this.c = 1; this.d = 1; this.e = 1; this.f = 1; this.g = 1 } } };
	const P1 = class { constructor(x) { this.x = x } };
	const P8 = class { constructor(x) { this.a = x; this.b = x; this.c = x; this.d = x; this.e = x; this.f = x; this.g = x; this.h = x } };
	const P20 = class { a0; a1; a2; a3; a4; a5; a6; a7; a8; a9; b0; b1; b2; b3; b4; b5; b6; b7; b8; b9 };
	const mixin = B => class extends B { constructor(x) { super(x); this.m = x } };
	const sets = {
		same: () => [0, 1, 2, 3, 4, 5].map(same),
		wide: () => [0, 1, 3, 9, 25, 40].map(wide),
		oneWide: () => [0, 0, 0, 0, 0, 25].map(wide),
		opt: () => [0, 1, 2, 3, 4, 5].map(opt),
		mixin: () => [P1, P8, P20, P1, P8, P20].map(mixin),
		oneMixin: () => [P1, P1, P1, P1, P1, P20].map(mixin),
		mixinSame: () => [P1, P1, P1, P1, P1, P1].map(mixin),
		all: () => Array.from({ length: 41 }, (_, k) => wide(k)),
	};
	const sites = {}, live = {};
	const make = (set, n) => sites[set](live[set] ||= sets[set](), n);
	const fresh = (set, n) => sites[set](sets[set](), n);
`)
	for _, s := range sets {
		fmt.Fprintf(&b, "sites.%s = function (Fs, n) { const out = []; for (let i = 0; i < n; i++) { const F = Fs[i %% Fs.length]; out.push(new F(i)) } return out };\n", s)
	}
	return b.String()
}

// roomPoolsRun is src's value in r.
func roomPoolsRun(t *testing.T, r *Runtime, src string) Value {
	t.Helper()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	return v
}

// roomPoolsMade are the pools of r that are made, by their index.
func roomPoolsMade(r *Runtime) map[int]*abi.ObjectPool {
	made := map[int]*abi.ObjectPool{}
	if p := r.jit.roomPools; p != nil {
		for i, pool := range p.pools {
			if pool != nil {
				made[i] = pool
			}
		}
	}
	return made
}

// roomPoolsRooms is how many properties the objects of the array v have,
// how many they have room for, and how many outgrew the room they were made
// with.
func roomPoolsRooms(r *Runtime, v Value) (used, room, outgrown int) {
	for _, e := range r.objElems(v.Object()) {
		o := e.Object()
		used, room = used+int(r.objValn(o)), room+int(r.objValc(o))
		if r.objFlags(o)&objInlineProps == 0 {
			outgrown++
		}
	}
	return used, room, outgrown
}

// The objects of closures of one code have the room each closure's own come
// to need, as those of the interpreter do, whatever another closure's need:
// settled once for the code, the room of a mixin's over parents of one and
// of twenty fields was the twenty's for all, four times what they used.
func TestJITRoomPoolsWaste(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, set := range []string{"same", "wide", "oneWide", "opt", "mixin", "oneMixin", "mixinSame"} {
		t.Run(set, func(t *testing.T) {
			t.Parallel()
			var used, room, outgrown [2]int
			for i, r := range []*Runtime{newTestRuntime(t, Config{}), jitRuntimeForTest(t, Config{JIT: true})} {
				if r.jit != nil {
					r.jitStress = jitStressConfig{}
				}
				roomPoolsRun(t, r, roomPoolsSetup()+"for (let i = 0; i < 40; i++) make('"+set+"', 300)")
				used[i], room[i], outgrown[i] = roomPoolsRooms(r, roomPoolsRun(t, r, "make('"+set+"', 6000)"))
				if i == 1 && len(roomPoolsMade(r)) == 0 {
					countFatalf(t, "no construction known by its code")
				}
			}
			if used[1] != used[0] || room[1]*100 > room[0]*105 || outgrown[1] != outgrown[0] {
				countErrorf(t, "6000 objects of %d properties with room for %d, %d outgrown; the interpreter's %d, %d and %d", used[1], room[1], outgrown[1], used[0], room[0], outgrown[0])
			}
		})
	}
}

// A constructor of a code whose earlier closures' objects came to eight
// properties more than the code names starts with room for as many, and
// gives it back once its own objects stay at one.
func TestJITRoomPoolsGivenBack(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = jitStressConfig{}
	_, room, _ := roomPoolsRooms(r, roomPoolsRun(t, r, roomPoolsSetup()+`
		// Kept, or a collection lets go of the code with them.
		const kept = [8, 8, 8, 8, 8, 8, 8, 8, 8, 8, 8, 8].map(wide);
		sites.wide(kept.slice(0, 6), 6000);
		sites.wide(kept.slice(6), 6000);
		const small = wide(0);
		sites.wide([small], 60).slice(10)`))
	if room != 50*9 {
		countErrorf(t, "the first 50 objects made natively have room for %d properties, want 9 each", room)
	}
	used, room, _ := roomPoolsRooms(r, roomPoolsRun(t, r, `sites.wide([small], 3000); sites.wide([small], 100)`))
	if used != 100 || room != 100 {
		countErrorf(t, "100 objects of the constructor once settled have %d properties and room for %d, want 100 of each", used, room)
	}
}

// Every object a pool holds is as one just made for its room, whatever
// constructions of whatever constructors and sites took from it before and
// however they ended, but for the layout of the next one, written over it
// before a construction takes it.
func TestJITRoomPoolsBlank(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		for _, stress := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
			t.Run(fmt.Sprintf("marking=%v/deopt=%d", marking, stress.deopt), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				r := jitRuntimeForTest(t, Config{JIT: true, MaxCallDepth: roomPoolsDepth})
				r.jitStress = stress
				looked := 0
				blank := func() {
					for i, pool := range roomPoolsMade(r) {
						room := uint32(i - 1)
						if room == 0 {
							room = 3
						}
						for j, ref := range pool.Refs {
							o := Object(ref)
							if j >= int(pool.Count) {
								if o != 0 {
									t.Errorf("cell %d of the pool of room %d holds an object taken", j, i-1)
								}
								continue
							}
							looked++
							if next := j == int(pool.Count)-1; !next && r.objShape(o) != nil {
								t.Errorf("object %d of %d of room %d has a layout of its own", j, pool.Count, i-1)
							}
							if r.objValn(o) != 0 || r.objValc(o) < room || r.objClass(o) != ClassObject || r.objFlags(o) != objExtensible|objInlineProps || len(r.objElems(o)) != 0 {
								t.Errorf("object %d of %d of room %d: %d of %d properties, class %v, flags %v", j, pool.Count, i-1, r.objValn(o), r.objValc(o), r.objClass(o), r.objFlags(o))
							}
						}
					}
				}
				look := r.NewFunction("look", 0, func(*Runtime, Value, []Value) (Value, error) {
					blank()
					return Undefined, nil
				})
				if err := r.SetProp(Obj(r.Global()), r.Intern("look"), look); err != nil {
					t.Fatal(err)
				}
				roomPoolsRun(t, r, roomPoolsSetup()+roomPoolsThrowing)
				for range 2 {
					for _, src := range []string{`make('same', 150)`, `make('wide', 150)`, `make('mixin', 150)`, `thrown(300)`, `refused(150)`, `make('all', 400)`, `fresh('oneMixin', 100)`} {
						roomPoolsRun(t, r, src+`; look()`)
						blank()
					}
				}
				if looked == 0 {
					countErrorf(t, "no pool had an object")
				}
			})
		}
	}
}

// roomPoolsDepth is how deep the calls of a runtime go that runs refused: to
// the depth runtimes have by default, a collection at every safepoint took most
// of a test's time to go through the stack.
const roomPoolsDepth = 200

// roomPoolsThrowing makes constructions that end between the object's
// taking and its first property: thrown's by a throw in a parameter's
// default, before anything of the body, or in its first statement; and
// refused's never made, for want of stack or as the constructor's
// prototype is replaced with none. Each notes the objects its bodies were
// given, and answers how many, how many different and how many with
// properties not theirs.
const roomPoolsThrowing = `
	let seen = [];
	const boom = x => { if (x % 3 === 1) throw new RangeError('boom ' + x); return x };
	const early = k => class { constructor(x, y = boom(x)) { seen.push(this); if (x % 3 === 2) boom(1); this.k = k; this.y = y } };
	const earlyMixin = B => class extends B { constructor(x) { boom(x); super(x); seen.push(this); this.m = x } };
	const earlies = [0, 1, 2, 3, 4, 5].map(early).concat([P1, P8, P1, P8, P1, P8].map(earlyMixin));
	const tally = made => [seen.length, new Set(seen).size, made.length, new Set(made).size, new Set(made.map(o => Object.keys(o).join())).size].join();
	function thrown(n) {
		seen = [];
		const made = [];
		for (let i = 0; i < n; i++) {
			const F = earlies[i % 12];
			try { made.push(new F(i)) } catch (e) { if (e.message.slice(0, 4) !== 'boom') throw e }
		}
		return tally(made);
	}
	const deepFs = [0, 1, 2, 3, 4, 5].map(k => class { constructor(x) { seen.push(this); this.x = x; if (x > 0) this.in = new deepFs[(k + 1) % 6](x - 1) } });
	function refused(n) {
		seen = [];
		const made = [];
		for (let i = 0; i < n; i++) made.push(new deepFs[i % 6](i % 5));
		try { new deepFs[0](1e9) } catch (e) { if (!(e instanceof RangeError)) throw e }
		const deep = seen.length > n * 3, twice = seen.length - new Set(seen).size;
		seen = [];
		const F = same(1), G = same(2), proto = F.prototype;
		for (let i = 0; i < n; i++) made.push(new (i & 1 ? F : G)(i));
		return [deep, twice, made.length, new Set(made).size].join();
	}
`

// A construction that ends between the object's taking and its first
// property gives the object to nobody: no object is a second
// construction's, and none has properties another was given.
func TestJITRoomPoolsThrows(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range jitMarkingModes() {
		for _, stress := range []jitStressConfig{{}, {threshold: true}, {threshold: true, budget: 3, deopt: 7}} {
			t.Run(fmt.Sprintf("marking=%v/threshold=%v/deopt=%d", marking, stress.threshold, stress.deopt), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				r := jitRuntimeForTest(t, Config{JIT: true, MaxCallDepth: roomPoolsDepth})
				r.jitStress = stress
				roomPoolsRun(t, r, roomPoolsSetup()+roomPoolsThrowing)
				for range 3 {
					for _, c := range []struct{ src, want string }{
						// Of 480, a third throw in the default or before super(), a
						// third in a class's first statement: 80 and 160 + 80 made.
						{`thrown(480)`, "320,320,240,240,3"},
						{`refused(240)`, "true,0,480,480"},
					} {
						if got := r.strGo(roomPoolsRun(t, r, c.src).String()); got != c.want {
							t.Errorf("%s: %s, want %s", c.src, got, c.want)
						}
					}
				}
			})
		}
	}
}

// The room of a constructor changes while code that constructs with it is
// compiled, and runs: its objects are of the new room at once, the code
// the same. And the rooms at the largest a root has and past it.
func TestJITRoomPoolsChange(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	compiles := 0
	jitTestSwitch(t, func(jc *jitTestConfig) {
		jc.compileNote = func(_ *Runtime, cl *closure, _ int) {
			if cl.fn.Name == "grows" {
				compiles++
			}
		}
	})
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = jitStressConfig{}
	setup := roomPoolsSetup() + `
		const Fs = [0, 0, 0, 0, 0, 0].map(wide);
		function grows(n, at) {
			const out = [];
			for (let i = 0; i < n; i++) {
				const o = new Fs[i % 6](i);
				if (i >= at) for (let j = 0; j < 6; j++) o['q' + j] = j;
				out.push(o);
			}
			return out;
		}
		for (let i = 0; i < 20; i++) grows(600, 1e9);`
	roomPoolsRun(t, r, setup)
	was := compiles
	if was == 0 {
		countSkipf(t, "grows was not compiled")
	}
	used, room, _ := roomPoolsRooms(r, roomPoolsRun(t, r, `grows(600, 1e9)`))
	if used != 600 || room != 600 {
		countErrorf(t, "600 objects of %d properties with room for %d, want 600 of each", used, room)
	}
	// Within one run, no more than in the interpreter: the first few outgrow the
	// room, the rest have it.
	interp := newTestRuntime(t, Config{})
	roomPoolsRun(t, interp, setup)
	const change = `grows(6000, 3000).slice(3000)`
	wantUsed, wantRoom, wantOut := roomPoolsRooms(interp, roomPoolsRun(t, interp, change))
	used, room, out := roomPoolsRooms(r, roomPoolsRun(t, r, change))
	if used != wantUsed || room > wantRoom || out > wantOut || out > 100 {
		countErrorf(t, "3000 objects of %d properties with room for %d, %d outgrown; the interpreter's %d, %d and %d", used, room, out, wantUsed, wantRoom, wantOut)
	}

	for _, n := range []int{maxBlockRoom - 9, maxBlockRoom - 1, maxBlockRoom, maxBlockRoom + 1, maxRoom - 1, maxRoom, 300} {
		want := fmt.Sprintf("%d,%d,true", 6*(n+1), 600)
		src := fmt.Sprintf(`(() => {
			const Fs = Array(6).fill(%d).map(wide);
			let last, all = new Set(), bad = 0;
			for (let k = 0; k < 12; k++) { const o = sites.all(Fs, 300); if (k > 9) for (const x of o) { all.add(x); last = x; if (Object.keys(x).length !== %d || x.p%d !== %d) bad++ } }
			return [6 * Object.keys(last).length, all.size, bad === 0].join();
		})()`, n, n+1, n-1, n-1)
		if got := r.strGo(roomPoolsRun(t, r, src).String()); got != want {
			t.Errorf("objects of %d properties: %s, want %s", n+1, got, want)
		}
		if p := r.jit.roomPools; p.pools[0] != nil {
			t.Fatal("the pool of no room is made")
		}
	}
}

// The pools of rooms no construction took from for a flush age are let go of;
// a construction after that has its pool made again.
func TestJITRoomPoolsLetGo(t *testing.T) {
	// Its clock is its own, for the JIT's look for what is out of use.
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	tick := uint64(1)
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.clocks = func(*jitState) (uint64, bool) { return tick, true } })
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitStress = jitStressConfig{}
	roomPoolsRun(t, r, roomPoolsSetup())
	held := func() (pools, objects int) {
		for _, pool := range roomPoolsMade(r) {
			pools, objects = pools+1, objects+int(pool.Count)
		}
		return pools, objects
	}
	for range 15 {
		roomPoolsRun(t, r, `make('all', 4100)`)
	}
	pools, objects := held()
	if pools < 30 || pools > 50 {
		countErrorf(t, "%d pools of %d objects, want 30 to 50", pools, objects)
	}
	for range 2 {
		collectApart(r)
		tick += 100 * r.jit.flushAge()
		roomPoolsRun(t, r, `0`)
	}
	if pools, objects = held(); pools != 0 || objects != 0 {
		countErrorf(t, "%d pools of %d objects held with none taken from, want none", pools, objects)
	}
	for range 15 {
		roomPoolsRun(t, r, `make('all', 4100)`)
	}
	if pools, _ = held(); pools < 30 {
		countErrorf(t, "%d pools once constructed from again, want 30 at least", pools)
	}
}
