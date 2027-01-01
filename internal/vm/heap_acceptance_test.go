package vm

import (
	"errors"
	"fmt"
	"math/bits"
	"runtime"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestHeapLargeMapOneInsert verifies that after inserting one entry into an old
// JavaScript Map holding 1,000,000 entries (16 MiB carded KindValueArray), a
// minor collection scans exactly one dirty card rather than the entire map.
func TestHeapLargeMapOneInsert(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	// Build a 1,000,000-entry Map (or 100,000 in -short so CI stays fast, still
	// >> 512 slots -> carded KindValueArray with >3,000 cards).
	n := 1_000_000
	if testing.Short() {
		n = 100_000
	}
	// Pre-size via JS loop so the map settles into a single old carded store
	// without growing on the measured single insert.
	src := fmt.Sprintf(`
		var m = new Map();
		for (var i = 0; i < %d; i++) m.set(i, i);
		m.size;
	`, n)
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatalf("build Map: %v", err)
	}
	if int(v.Number()) != n {
		t.Fatalf("size = %v, want %d", v.Number(), n)
	}

	// Promote the Map and its carded KindValueArray to old space and clear all
	// dirty cards.
	r.heap.CollectMajor()
	r.heap.ResetStats()

	// Insert one entry with a young object value (without resizing the table:
	// n = 1,000,000 sits below the 1,048,576 power-of-two half-table threshold,
	// and n = 100,000 sits below 131,072).
	if _, err := r.Run(compileForTest(t, `m.set(-1, { tag: 777 });`)); err != nil {
		t.Fatalf("single insert: %v", err)
	}
	r.heap.CollectMinor()
	cards := r.heap.MemoryStats().CardsScanned
	if cards != 1 {
		t.Fatalf("minor GC after one insert into %d-entry Map scanned %d cards, want 1", n, cards)
	}

	// Verify the young value survived minor GC intact.
	got, err := r.Run(compileForTest(t, `m.get(-1).tag`))
	if err != nil {
		t.Fatalf("read inserted entry: %v", err)
	}
	if got.Number() != 777 {
		t.Fatalf("m.get(-1).tag = %v, want 777", got.Number())
	}
}

// TestHeapWeakMapOldKeyYoungValue verifies that an old JS WeakMap and an old
// key retain a young object value {answer: 42} across minor and major
// collections via the EphemeronTable element barrier.
func TestHeapWeakMapOldKeyYoungValue(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	if _, err := r.Run(compileForTest(t, `var wm = new WeakMap(); var k = { id: 1 };`)); err != nil {
		t.Fatalf("setup: %v", err)
	}
	r.heap.CollectMajor()

	if _, err := r.Run(compileForTest(t, `wm.set(k, { answer: 42 });`)); err != nil {
		t.Fatalf("set young value: %v", err)
	}
	r.heap.CollectMinor()
	r.heap.CollectMajor()

	v, err := r.Run(compileForTest(t, `wm.get(k).answer`))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if v.Number() != 42 {
		t.Fatalf("wm.get(k).answer = %v, want 42", v.Number())
	}
}

// TestHeapEphemeronFixedPoint verifies ephemeron fixed-point marking across
// chained WeakMaps (m1.set(a, b); m2.set(b, {answer: 42})) regardless of the
// order in which the maps were created or visited.
func TestHeapEphemeronFixedPoint(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{})
			defer r.Close()

			var setup string
			if order == "forward" {
				setup = `
					var m1 = new WeakMap(), m2 = new WeakMap();
					var a = { name: "a" };
					{ let b = { name: "b" }; m1.set(a, b); m2.set(b, { answer: 42 }); }
				`
			} else {
				setup = `
					var m2 = new WeakMap(), m1 = new WeakMap();
					var a = { name: "a" };
					{ let b = { name: "b" }; m2.set(b, { answer: 42 }); m1.set(a, b); }
				`
			}
			if _, err := r.Run(compileForTest(t, setup)); err != nil {
				t.Fatalf("setup: %v", err)
			}
			r.heap.CollectMinor()
			r.heap.CollectMajor()
			r.heap.CollectMajor()

			v, err := r.Run(compileForTest(t, `m2.get(m1.get(a)).answer`))
			if err != nil {
				t.Fatalf("read chain: %v", err)
			}
			if v.Number() != 42 {
				t.Fatalf("got %v, want 42", v.Number())
			}
		})
	}
}

// TestHeapWeakMapDropped verifies that a live key that outlives a dropped
// WeakMap does not retain the values stored in that WeakMap after a major
// collection.
func TestHeapWeakMapDropped(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	v, err := r.Run(compileForTest(t, `
		var liveKey = { k: 1 };
		var wm = new WeakMap();
		var val = { secret: "drop-me" };
		wm.set(liveKey, val);
		val;
	`))
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	w := watchObject(r, v.Object())

	if _, err := r.Run(compileForTest(t, `val = null; wm = null;`)); err != nil {
		t.Fatalf("drop wm: %v", err)
	}
	r.heap.CollectMajor()
	if w.alive() {
		t.Fatal("WeakMap value survived major GC after WeakMap was dropped")
	}
}

// TestHeapFinalizationStrongHolding verifies that a young held value of an old
// FinalizationRegistry that reaches its target keeps the target alive and
// queues nothing, whereas an independent held value is delivered exactly once
// after the target dies.
func TestHeapFinalizationStrongHolding(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	if _, err := r.Run(compileForTest(t, `
		var log = [];
		var fr = new FinalizationRegistry(function(held) {
			log.push(typeof held === "object" ? "cycle:" + held.tag : held);
		});
	`)); err != nil {
		t.Fatalf("setup: %v", err)
	}
	// Promote registry to old space.
	r.heap.CollectMajor()

	if _, err := r.Run(compileForTest(t, `
		(function() {
			var keepTarget = { id: "kept" };
			fr.register(keepTarget, { tag: "holds-target", ref: keepTarget });
			var deadTarget = { id: "dead" };
			fr.register(deadTarget, "delivered-once");
		})();
	`)); err != nil {
		t.Fatalf("register: %v", err)
	}
	r.heap.CollectMinor()
	r.heap.CollectMajor()
	if err := r.DrainJobs(); err != nil {
		t.Fatalf("DrainJobs 1: %v", err)
	}
	r.heap.CollectMajor()
	if err := r.DrainJobs(); err != nil {
		t.Fatalf("DrainJobs 2: %v", err)
	}

	got, err := r.Run(compileForTest(t, `log.join(",")`))
	if err != nil {
		t.Fatalf("check log: %v", err)
	}
	if s := r.strGo(got.String()); s != "delivered-once" {
		t.Fatalf("finalization log = %q, want %q", s, "delivered-once")
	}
}

// TestHeapExternOwnerTrace verifies that a callback held only by a pending
// Promise's reactions (an extern payload) survives minor and major collections
// and runs exactly once when the promise settles.
func TestHeapExternOwnerTrace(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	if _, err := r.Run(compileForTest(t, `
		var calls = 0, out = 0, settle;
		var p = new Promise(function(resolve) { settle = resolve; });
		p.then(function(x) { calls++; out = x + 1; });
		p = null;
	`)); err != nil {
		t.Fatalf("setup: %v", err)
	}
	r.heap.CollectMinor()
	r.heap.CollectMajor()
	r.heap.CollectMajor()

	if _, err := r.Run(compileForTest(t, `settle(41);`)); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if err := r.DrainJobs(); err != nil {
		t.Fatalf("DrainJobs: %v", err)
	}
	got, err := r.Run(compileForTest(t, `calls + ":" + out`))
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if s := r.strGo(got.String()); s != "1:42" {
		t.Fatalf("got %q, want %q", s, "1:42")
	}
}

// TestHeapRealmSwitch verifies that switching between realms A and B with
// collections in B and RegExp legacy statics written in A preserves A's
// RegExp.input across a subsequent minor collection in B.
func TestHeapRealmSwitch(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	a := r.Realm
	b := r.NewRealm()
	rb := r.NewRealmRoot(b)
	defer r.ReleaseHostRoot(rb)

	// Run in B and promote both realms to old space.
	if _, err := r.RunIn(b, compileForTest(t, `var bVal = "from-b";`)); err != nil {
		t.Fatalf("B setup: %v", err)
	}
	r.heap.CollectMajor()

	// Back in A, run a RegExp match with a freshly allocated young subject string
	// so A's legacyRegExp holds a young String reference.
	if _, err := r.RunIn(a, compileForTest(t, `
		var subj = "prefix-" + "alpha-42" + "-suffix";
		/(alpha)-(\d+)/.exec(subj);
		subj = null;
	`)); err != nil {
		t.Fatalf("A match: %v", err)
	}

	// Switch to B and run a minor collection while A is inactive.
	if _, err := r.RunIn(b, compileForTest(t, `
		for (var i = 0; i < 200; i++) ({ junk: "j" + i });
	`)); err != nil {
		t.Fatalf("B work: %v", err)
	}
	r.heap.CollectMinor()

	// Back in A, RegExp.input and $1/$2 must still be exact.
	got, err := r.RunIn(a, compileForTest(t, `RegExp.input + "|" + RegExp.$1 + "|" + RegExp.$2`))
	if err != nil {
		t.Fatalf("A check: %v", err)
	}
	want := "prefix-alpha-42-suffix|alpha|42"
	if s := r.strGo(got.String()); s != want {
		t.Fatalf("got %q, want %q", s, want)
	}
}

// TestHeapConstructorRoot verifies that after all instances of a JS
// constructor are dropped and collected by major GC, constructing a new
// instance still yields the exact layout and property values.
func TestHeapConstructorRoot(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	if _, err := r.Run(compileForTest(t, `
		function Point(x, y) { this.x = x; this.y = y; }
		var tmp = [];
		for (var i = 0; i < 64; i++) tmp.push(new Point(i, i * 2));
		tmp = null;
	`)); err != nil {
		t.Fatalf("setup: %v", err)
	}
	r.heap.CollectMajor()
	r.heap.CollectMajor()

	got, err := r.Run(compileForTest(t, `
		var p = new Point(7, 11);
		[p.x, p.y, p instanceof Point, Object.keys(p).join(",")].join("|");
	`))
	if err != nil {
		t.Fatalf("reconstruct: %v", err)
	}
	if s := r.strGo(got.String()); s != "7|11|true|x,y" {
		t.Fatalf("got %q, want %q", s, "7|11|true|x,y")
	}
}

// TestHeapCallCacheReuse verifies that a call site invoking a freshly created
// closure each turn, whose dead predecessor's heap slot may be reused after a
// minor collection, always executes the new closure's code rather than a stale
// cached entry.
func TestHeapCallCacheReuse(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	if _, err := r.Run(compileForTest(t, `
		function invoke(fn) { return fn(); }
		function makeA(k) { return function() { return "A:" + k; }; }
		function makeB(k) { return function() { return "B:" + (k * 2); }; }
	`)); err != nil {
		t.Fatalf("setup: %v", err)
	}

	for turn := 0; turn < 60; turn++ {
		var src, want string
		if turn%2 == 0 {
			src = fmt.Sprintf(`invoke(makeA(%d))`, turn)
			want = fmt.Sprintf("A:%d", turn)
		} else {
			src = fmt.Sprintf(`invoke(makeB(%d))`, turn)
			want = fmt.Sprintf("B:%d", turn*2)
		}
		got, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatalf("turn %d: %v", turn, err)
		}
		if s := r.strGo(got.String()); s != want {
			t.Fatalf("turn %d: got %q, want %q", turn, s, want)
		}
		r.heap.CollectMinor()
	}
}

// TestHeapShapeSideYoung verifies that for-in key strings populated on the
// side table of a shape owned only by old objects survive a minor collection
// (verifying TouchRecord on shape side-table population).
func TestHeapShapeSideYoung(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	if _, err := r.Run(compileForTest(t, `
		var oldObj = { alphaKey: 1, betaKey: 2, gammaKey: 3 };
	`)); err != nil {
		t.Fatalf("setup: %v", err)
	}
	// Promote oldObj and its shape to old space before for-in populates side.forIn.
	r.heap.CollectMajor()

	// Run for-in to populate shape.side.forIn with young key strings, then collect minor.
	if _, err := r.Run(compileForTest(t, `
		var first = [];
		for (var k in oldObj) first.push(k);
	`)); err != nil {
		t.Fatalf("first for-in: %v", err)
	}
	r.heap.CollectMinor()

	got, err := r.Run(compileForTest(t, `
		var second = [];
		for (var k in oldObj) second.push(k);
		second.join(",");
	`))
	if err != nil {
		t.Fatalf("second for-in: %v", err)
	}
	if s := r.strGo(got.String()); s != "alphaKey,betaKey,gammaKey" {
		t.Fatalf("got %q, want %q", s, "alphaKey,betaKey,gammaKey")
	}
}

// TestHeapWeakAtomReuse verifies that a dynamic property key dropped and swept
// on major GC can have its atom slot reused by a new dynamic key without
// corrupting exact text, colliding with another key, or altering a live
// object's existing keys.
func TestHeapWeakAtomReuse(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	r.atoms.keepDead = false // the numbers' use again is what it tests

	if _, err := r.Run(compileForTest(t, `
		var keeper = {};
		keeper["keep_key_0001"] = 99;
		(function() {
			var dead = {};
			for (var i = 0; i < 128; i++) {
				dead["ephem_key_" + String(i).padStart(4, "0")] = i;
			}
		})();
	`)); err != nil {
		t.Fatalf("setup: %v", err)
	}
	freeBefore := len(r.atoms.free)
	r.heap.CollectMajor()
	freeAfter := len(r.atoms.free)
	if freeAfter <= freeBefore {
		t.Fatalf("expected dead dynamic atoms to be swept into free list: before=%d after=%d", freeBefore, freeAfter)
	}

	got, err := r.Run(compileForTest(t, `
		var fresh = {};
		for (var i = 0; i < 128; i++) {
			fresh["reborn_key_" + String(i).padStart(4, "0")] = i + 1000;
		}
		[
			keeper["keep_key_0001"],
			Object.keys(keeper).join(","),
			fresh["reborn_key_0000"],
			fresh["reborn_key_0127"],
			fresh["ephem_key_0000"] === undefined,
			Object.keys(fresh)[0],
			Object.keys(fresh)[127]
		].join("|");
	`))
	if err != nil {
		t.Fatalf("reuse check: %v", err)
	}
	want := "99|keep_key_0001|1000|1127|true|reborn_key_0000|reborn_key_0127"
	if s := r.strGo(got.String()); s != want {
		t.Fatalf("got %q, want %q", s, want)
	}
}

// TestHeapTempAtomRoot verifies that HandleScope.PinAtom keeps temporary
// dynamic atoms alive across a major collection inside a JSON.stringify Proxy
// ownKeys/get trap and inside a getter that deletes its own property.
func TestHeapTempAtomRoot(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	// Expose a helper that forces a major GC and interns fresh keys to reuse
	// any prematurely swept atom slots.
	gcFn := r.newNativeFunc("gcAndChurn", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		collectBelow(rt, rt.heap.CollectMajor)
		for i := 0; i < 64; i++ {
			rt.atoms.intern(fmt.Sprintf("churn_atom_%03d", i))
		}
		return Undefined, nil
	})
	r.objSetOwnRaw(r.Global(), r.atoms.intern("gcAndChurn"), Obj(gcFn), propDefault)

	// Case 1: Proxy ownKeys returns a key found nowhere else; get trap triggers major GC.
	got1, err := r.Run(compileForTest(t, `
		var proxyKey = "proxy_only_" + "unique_key";
		var p = new Proxy({}, {
			ownKeys() {
				var k = proxyKey;
				proxyKey = null;
				return [k];
			},
			getOwnPropertyDescriptor(t, k) {
				gcAndChurn();
				return { enumerable: true, configurable: true, value: 123 };
			},
			get(t, k) {
				gcAndChurn();
				return k === "proxy_only_unique_key" ? 123 : -1;
			}
		});
		JSON.stringify(p);
	`))
	if err != nil {
		t.Fatalf("proxy stringify: %v", err)
	}
	if s := r.strGo(got1.String()); s != `{"proxy_only_unique_key":123}` {
		t.Fatalf("proxy stringify = %q, want %q", s, `{"proxy_only_unique_key":123}`)
	}

	// Case 2: Object whose getter deletes its own property and triggers major GC.
	got2, err := r.Run(compileForTest(t, `
		var obj = {};
		var dynKey = "deleted_in_" + "getter_key";
		Object.defineProperty(obj, dynKey, {
			enumerable: true,
			configurable: true,
			get() {
				delete this["deleted_in_getter_key"];
				gcAndChurn();
				return 456;
			}
		});
		dynKey = null;
		JSON.stringify(obj);
	`))
	if err != nil {
		t.Fatalf("getter stringify: %v", err)
	}
	if s := r.strGo(got2.String()); s != `{"deleted_in_getter_key":456}` {
		t.Fatalf("getter stringify = %q, want %q", s, `{"deleted_in_getter_key":456}`)
	}
}

// TestHeapInitReservationFailure verifies that when OS cage reservation fails
// at every size (or a subsequent ValueStack mapping fails), no mapping leaks,
// the first VM operation returns the init error, and Close/ReleaseClosed is
// safe and idempotent.
func TestHeapInitReservationFailure(t *testing.T) {
	t.Parallel()
	errRefused := errors.New("test: address space refused")

	// Case 1: Reserve/MapChunk fails at every size.
	var activeMaps int
	r1 := newTestRuntime(t, Config{
		HeapHooks: &heap.ReserveHooks{
			MaxCageBytes: 4 << 20,
			Reserve: func(size uint64) ([]byte, error) {
				return nil, errRefused
			},
			MapChunk: func(size uint64) ([]byte, error) {
				return nil, errRefused
			},
			Release: func(uintptr, uint64) error {
				activeMaps--
				return nil
			},
		},
	})
	if !errors.Is(r1.InitErr(), errRefused) {
		t.Fatalf("r1.InitErr() = %v, want %v", r1.InitErr(), errRefused)
	}
	if _, err := r1.Run(compileForTest(t, `1 + 1`)); !errors.Is(err, errRefused) {
		t.Fatalf("r1.Run() err = %v, want %v", err, errRefused)
	}
	r1.Close()
	r1.ReleaseClosed()
	r1.Close()
	if activeMaps != 0 {
		t.Fatalf("activeMaps = %d, want 0", activeMaps)
	}

	// Case 2: First reservation (cage) succeeds, subsequent ValueStack commit fails.
	calls := 0
	var leaked int
	r2 := newTestRuntime(t, Config{
		HeapHooks: &heap.ReserveHooks{
			MaxCageBytes: 4 << 20,
			Reserve: func(size uint64) ([]byte, error) {
				calls++
				if calls == 1 {
					leaked++
					return make([]byte, size), nil
				}
				return nil, errRefused
			},
			MapChunk: func(size uint64) ([]byte, error) {
				calls++
				if calls == 1 {
					leaked++
					return make([]byte, size), nil
				}
				return nil, errRefused
			},
			Commit: func(b []byte) error {
				return errRefused
			},
			Release: func(uintptr, uint64) error {
				leaked--
				return nil
			},
		},
	})
	if r2.InitErr() == nil {
		t.Fatal("expected non-nil InitErr when ValueStack commit fails")
	}
	if _, err := r2.Run(compileForTest(t, `1 + 1`)); !errors.Is(err, r2.InitErr()) {
		t.Fatalf("r2.Run() err = %v, want %v", err, r2.InitErr())
	}
	r2.Close()
	r2.ReleaseClosed()
	if leaked != 0 {
		t.Fatalf("leaked mappings = %d, want 0", leaked)
	}
}

// chunkedHeap is whether addresses have 32 bits, so that a heap lies in chunks
// mapped one by one and not in a cage.
const chunkedHeap = bits.UintSize == 32 || runtime.GOARCH == "wasm"

// TestHeapNoMemoryForTheGlobals has the system refuse memory at each commit
// that making a runtime asks for, the first to the last: New returns, the
// runtime runs nothing and says why, and its mapping is back before anything
// closes it.
func TestHeapNoMemoryForTheGlobals(t *testing.T) {
	t.Parallel()
	if chunkedHeap {
		t.Skip("a 32-bit heap commits nothing: it maps each chunk")
	}
	made := false
	for allowed := 0; !made; allowed++ {
		if allowed > 1000 {
			t.Fatal("no runtime was made with 1,000 commits")
		}
		commits, released := 0, 0
		r := newTestRuntime(t, Config{HeapHooks: &heap.ReserveHooks{
			MaxCageBytes: 64 << 20,
			Commit: func([]byte) error {
				if commits++; commits > allowed {
					return errors.New("no memory")
				}
				return nil
			},
			OnRelease: func(uintptr, uint64) { released++ },
		}})
		if made = r.InitErr() == nil; made {
			if allowed < 2 {
				t.Errorf("a runtime was made with %d commits: the test refuses nothing", allowed)
			}
			continue
		}
		if released != 1 || !r.HeapClosed() {
			t.Errorf("%d commits allowed: %d mappings released, the heap closed: %v; want 1 as New returns", allowed, released, r.HeapClosed())
		}
		if _, err := r.Run(compileForTest(t, `1 + 1`)); !errors.Is(err, r.InitErr()) {
			t.Errorf("%d commits allowed: Run = %v, want %v", allowed, err, r.InitErr())
		}
		r.Close()
		r.ReleaseClosed()
		if released != 1 {
			t.Errorf("%d commits allowed: %d mappings released after Close, want 1", allowed, released)
		}
	}
}

// TestLazyGlobalsUnderEngineHeapGC verifies that lazy global namespace builders
// (Intl, Temporal) and script table preparation (prepareIn/makeTables) defer
// engine-heap collections while assembling constructors, prototypes, and
// closure tables, so a minor or major trigger crossed mid-build never collects
// an unattached object or sweeps a freshly interned dynamic atom.
func TestLazyGlobalsUnderEngineHeapGC(t *testing.T) {
	t.Parallel()
	// Ensure sharedAtoms is published so dynamic atoms like "NumberFormat" and
	// "supportedValuesOf" are allocated dynamically in subsequent runtimes.
	r0 := newTestRuntime(t, Config{})
	r0.Close()

	for _, padKB := range []int{4, 16, 32, 64} {
		r := newTestRuntime(t, Config{})
		// Position allocSinceMinor just below the 4 MiB default MinorTrigger so
		// allocations inside buildIntl / buildTemporal cross MinorTrigger mid-build.
		src := fmt.Sprintf(`
			var filler = "x".repeat(%d);
			var nf = new Intl.NumberFormat("en").format(12345);
			var dtf = typeof new Intl.DateTimeFormat("en").format(new Date(0));
			var filler2 = "y".repeat(%d);
			var pd = Temporal.PlainDate.from("2026-04-05").toString();
			nf + "|" + dtf + "|" + pd + "|" + typeof Intl.supportedValuesOf + "|" + filler.length + "|" + filler2.length
		`, (4<<20)-(padKB<<10), (4<<20)-(padKB<<10))
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			r.Close()
			t.Fatalf("padKB=%d: lazy globals under minor trigger: %v", padKB, err)
		}
		want := fmt.Sprintf("12,345|string|2026-04-05|function|%d|%d", (4<<20)-(padKB<<10), (4<<20)-(padKB<<10))
		if got := r.strGo(v.String()); got != want {
			r.Close()
			t.Fatalf("padKB=%d: got %q, want %q", padKB, got, want)
		}
		r.Close()
	}

	// Cross the major GC threshold before preparing a second script whose
	// closureCode.names interns "NumberFormat" and whose closureCode.consts
	// allocates "en" during makeTables: "NumberFormat" must not be swept and
	// reused by "supportedValuesOf" when buildIntl runs.
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `var big = "7".repeat(20 * 1024 * 1024); 0`)); err != nil {
		t.Fatalf("setup big string: %v", err)
	}
	v, err := r.Run(compileForTest(t, `new Intl.NumberFormat("en").format(42)`))
	if err != nil {
		t.Fatalf("Intl.NumberFormat after major trigger in makeTables: %v", err)
	}
	if got := r.strGo(v.String()); got != "42" {
		t.Fatalf("got %q, want %q", got, "42")
	}
}

// TestHeapSitesForgottenHolder has a site forget the holder that died of
// those it met, and the memory meter, which walks the site, meet none.
func TestHeapSitesForgottenHolder(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	r.heap.SetChecks(heap.Checks{Poison: true})
	stressRun(t, r, `
		function rd(o) { return o.m(); }
		var held = [
			new (class { a = 1; m() { return 0; } }), new (class { b = 1; m() { return 1; } }),
			new (class { c = 1; m() { return 2; } }), new (class { d = 1; m() { return 3; } }),
		];
		for (let n = 0; n < 5; n++) for (let i = 0; i < 4; i++) rd(held[i]);
		""`)
	stressRun(t, r, `held[2] = null; ""`)
	r.heap.CollectMajor()
	r.ApartHeap() // panics at a dead object
	if got := stressRun(t, r, `"" + rd(held[0]) + rd(held[1]) + rd(held[3])`); got != "013" {
		t.Errorf("got %s, want 013", got)
	}
}

// TestHeapDeadTemplatesCaches holds a function's template in Go after a
// collection found it dead. Its sites' caches are left as they are, since a
// pause has better to do; whoever makes a function of it again finds them empty,
// also where the numbers of the layouts that died are others' by then. The
// function that it names for the JIT, which died with it, it names no more.
//
// A collection more than the test's own, as a cycle of Go's may bring, can find
// the class dead and the function not, by a word on the stack, and forget the class
// before the template dies: such a run says nothing of what is left, and another is
// made.
func TestHeapDeadTemplatesCaches(t *testing.T) {
	t.Parallel()
	for name, again := range map[string]func(r *Runtime, tmpl *closure){
		"a record":       func(r *Runtime, tmpl *closure) { r.registerTemplateClosure(tmpl) },
		"what is shared": func(r *Runtime, tmpl *closure) { r.sharedFuncOf(tmpl) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for try := 0; !deadTemplateFor(t, again) && !t.Failed(); try++ {
				if try < 20 {
					continue
				}
				if heapSteps.Every == 0 { // else each collection may be such
					t.Errorf("no dead template of %d has its sites as they were", try+1)
				}
				return
			}
		})
	}
}

// deadTemplateFor is a run of the above, and reports whether the template's sites
// were as they had been when it was dead.
func deadTemplateFor(t *testing.T, again func(r *Runtime, tmpl *closure)) bool {
	r := newTestRuntime(t, Config{})
	r.heap.SetChecks(heap.Checks{Poison: true})
	r.atoms.keepDead = false // a template given a record again is what it tests
	stressRun(t, r, `
		class A { m() { return 1; } }
		var f = function (o) { return o.m(); };
		for (let i = 0; i < 5; i++) f(new A());
		""`)
	cc := r.objFn(globalObject(r, "f")).closure.closureCode
	tmpl := r.templateTable[cc.recordID]
	filled := func() (n int) {
		for i := range cc.ic {
			if c := &cc.ic[i]; c.p1 != 0 || c.shape != nil && c.shape != noShape {
				n++
			}
		}
		for i := range cc.regCalls {
			if cc.regCalls[i].callee != 0 {
				n++
			}
		}
		return n
	}
	learned := filled()
	if learned == 0 {
		t.Fatal("f's sites learned nothing")
	}
	r.setSome(cc, globalObject(r, "f")) // as where f's code may be compiled
	// This one looks at the function named, and has it listed no more.
	r.heap.CollectMinor()
	if jitBuilt && cc.someFn == 0 {
		t.Fatal("f's template names no function of it")
	}
	stressRun(t, r, `f = null; A.prototype.m = null; ""`)
	r.heap.CollectMajor()
	left := filled()
	if !cc.recordDead || cc.recordID != 0 || left != learned && left != 0 {
		t.Fatalf("f's template is dead: %v, of number %d, with %d of %d sites as they were", cc.recordDead, cc.recordID, left, learned)
	}
	if cc.someFn != 0 {
		t.Error("f's template is dead and names a function of it, which the JIT would read once it has a record again")
	}
	stressRun(t, r, `
		var kept = [];
		for (let i = 0; i < 200; i++) { let o = { ["n" + i]: i }; o.m = function () { return 2; }; kept.push(o); }
		""`)
	r.heap.CollectMajor()
	again(r, tmpl)
	if n := filled(); n != 0 || cc.recordDead || cc.recordID == 0 {
		t.Errorf("%d sites hold what they learned before; dead %v, of number %d", n, cc.recordDead, cc.recordID)
	}
	return left == learned
}
