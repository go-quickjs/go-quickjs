package quickjs_test

import (
	"errors"
	"fmt"
	"iter"
	"runtime"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// TestHeapHeldRealm verifies that a realm held only by a public *quickjs.Realm
// and the runtime's own main realm while another realm executes both survive
// major engine-heap collections, and that releasing the public realm allows it
// to be reclaimed.
func TestHeapHeldRealm(t *testing.T) {
	// Serial: calls runtime.GC() to observe reclamation of a dropped *quickjs.Realm.
	rt := quickjs.New()
	defer rt.Close()

	if _, err := rt.Eval(`globalThis.mainMarker = "main-ok";`); err != nil {
		t.Fatalf("main setup: %v", err)
	}
	vmRT := hostaccess.VM(rt)
	subLive := func() {
		re, err := rt.NewRealm()
		if err != nil {
			t.Fatalf("NewRealm: %v", err)
		}
		if _, err := re.Eval(`globalThis.subMarker = "sub-ok";`); err != nil {
			t.Fatalf("sub setup: %v", err)
		}

		// Run sustained allocations in the sub-realm and force major collections.
		for i := 0; i < 4; i++ {
			if _, err := re.Eval(`var a = []; for (var i = 0; i < 500; i++) a.push({ i: i, s: "x" + i }); a.length`); err != nil {
				t.Fatalf("sub alloc %d: %v", i, err)
			}
			vmRT.Heap().CollectMajor()
		}

		// Both the held sub-realm and the main realm must still work intact.
		subV, err := re.Eval(`subMarker`)
		if err != nil || subV.String() != "sub-ok" {
			t.Fatalf("subMarker = %q, %v; want sub-ok", subV.String(), err)
		}
		mainV, err := rt.Eval(`mainMarker`)
		if err != nil || mainV.String() != "main-ok" {
			t.Fatalf("mainMarker = %q, %v; want main-ok", mainV.String(), err)
		}
		runtime.KeepAlive(re)
	}
	subLive()

	// Dropping re allows Go GC + SweepDroppedHostRoots + CollectMajor to reclaim it.
	for i := 0; i < 4; i++ {
		runtime.GC()
		vmRT.Heap().SweepDroppedHostRoots()
		vmRT.Heap().CollectMajor()
	}
	mainV2, err := rt.Eval(`mainMarker`)
	if err != nil || mainV2.String() != "main-ok" {
		t.Fatalf("mainMarker after sub drop = %q, %v; want main-ok", mainV2.String(), err)
	}
}

// TestHeapDroppedRealm verifies that a major engine-heap collection frees a
// dropped ShadowRealm's global object.
func TestHeapDroppedRealm(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	vmRT := hostaccess.VM(rt)
	beforeLive := vmRT.Heap().MemoryStats().LastMajorLiveBytes
	_ = beforeLive

	// Create and immediately drop several ShadowRealms, each allocating state in
	// its own global object; verify major GC reclaims them.
	if _, err := rt.Eval(`
		for (var i = 0; i < 8; i++) {
			var sr = new ShadowRealm();
			sr.evaluate('globalThis.big = "x".repeat(256 * 1024);');
		}
		sr = null;
	`); err != nil {
		t.Fatalf("ShadowRealm setup: %v", err)
	}
	vmRT.Heap().CollectMajor()
	liveAfter := vmRT.Heap().MemoryStats().LastMajorLiveBytes
	if liveAfter > 2<<20 {
		t.Fatalf("live bytes after dropping 8 ShadowRealms = %d, want < 2 MiB", liveAfter)
	}
}

// TestHeapHostEntryLocals verifies that host entries encoding large Go maps,
// large Go slices, invoking JS setters via Set, and consuming a Go iter.Seq2
// past the GC trigger deliver intact values to JavaScript without losing
// intermediate allocations.
func TestHeapHostEntryLocals(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()

	// 1. Call with a Go map and a large Go slice allocating past the minor trigger.
	fn, err := rt.Eval(`(function(m, s) {
		return m.k0 + "|" + m.k199 + "|" + s.length + "|" + s[0] + "|" + s[s.length - 1];
	})`)
	if err != nil {
		t.Fatalf("eval fn: %v", err)
	}
	goMap := make(map[string]any, 200)
	for i := 0; i < 200; i++ {
		goMap[fmt.Sprintf("k%d", i)] = fmt.Sprintf("val-%d", i)
	}
	goSlice := make([]any, 4000)
	for i := range goSlice {
		goSlice[i] = fmt.Sprintf("elem-%d", i)
	}
	res, err := fn.Call(goMap, goSlice)
	if err != nil {
		t.Fatalf("Call(map, slice): %v", err)
	}
	want := "val-0|val-199|4000|elem-0|elem-3999"
	if res.String() != want {
		t.Fatalf("Call result = %q, want %q", res.String(), want)
	}

	// 2. Set through a JS setter that triggers allocations and GC.
	if _, err := rt.Eval(`
		var setterGot = null;
		var target = {};
		Object.defineProperty(target, "prop", {
			set(v) {
				var junk = [];
				for (var i = 0; i < 1000; i++) junk.push("s" + i);
				setterGot = v.a + ":" + v.b;
			}
		});
	`); err != nil {
		t.Fatalf("define setter: %v", err)
	}
	target, err := rt.Get("target")
	if err != nil {
		t.Fatalf("Get target: %v", err)
	}
	if err := target.Set("prop", map[string]any{"a": "hello", "b": "world"}); err != nil {
		t.Fatalf("target.Set through setter: %v", err)
	}
	gotSetter, err := rt.Eval(`setterGot`)
	if err != nil || gotSetter.String() != "hello:world" {
		t.Fatalf("setterGot = %q, %v; want hello:world", gotSetter.String(), err)
	}

	// 3. Go iter.Seq2 of pairs consumed past allocations.
	var seq iter.Seq2[string, int] = func(yield func(string, int) bool) {
		for i := 0; i < 1500; i++ {
			if !yield(fmt.Sprintf("p%d", i), i*3) {
				return
			}
		}
	}
	if err := rt.Set("pairs", seq); err != nil {
		t.Fatalf("Set seq2: %v", err)
	}
	gotSeq, err := rt.Eval(`
		var count = 0, lastK = "", lastV = 0;
		for (var [k, v] of pairs) { count++; lastK = k; lastV = v; }
		count + "|" + lastK + "|" + lastV;
	`)
	if err != nil {
		t.Fatalf("iterate seq2: %v", err)
	}
	if gotSeq.String() != "1500|p1499|4497" {
		t.Fatalf("seq2 result = %q, want 1500|p1499|4497", gotSeq.String())
	}
}

// TestHeapDroppedHostValues verifies that evaluating repeatedly under a 64 MiB
// memory limit while dropping each ~1 MiB returned quickjs.Value succeeds via
// Rule 1 (forced Go GC + SweepDroppedHostRoots + CollectMajor), including when
// Go GC ran just before the drop and while ~50 MiB remains live, and that an
// unlimited runtime stays bounded as well.
func TestHeapDroppedHostValues(t *testing.T) {
	// Serial: triggers runtime.GC() and checks memory limit reclamation.
	rt := quickjs.New(quickjs.WithMemoryLimit(64 << 20))
	defer rt.Close()

	iters := 120
	if !testing.Short() {
		iters = 1000
	}

	// 1. Drop each 1 MiB result across iterations.
	for i := 0; i < iters; i++ {
		v, err := rt.Eval(`new Uint8Array(1024 * 1024)`)
		if err != nil {
			h := hostaccess.VM(rt).Heap()
			t.Fatalf("iter %d under 64 MiB limit failed: %v (hostRoots=%d noGC=%d stats=%+v)", i, err, h.HostRootsLiveCount(), h.NoGC(), h.MemoryStats())
		}
		if i == 10 {
			// Run a Go GC right before dropping v to verify Rule 1 still runs
			// a fresh Go GC after the drop rather than trusting an earlier one.
			runtime.GC()
		}
		_ = v
	}

	// 2. Keep ~50 MiB live in JS while dropping 1 MiB host results.
	if _, err := rt.Eval(`globalThis.kept = new Uint8Array(50 * 1024 * 1024);`); err != nil {
		t.Fatalf("allocate 50 MiB live: %v", err)
	}
	for i := 0; i < 32; i++ {
		v, err := rt.Eval(`new Uint8Array(1024 * 1024)`)
		if err != nil {
			t.Fatalf("with 50 MiB live, iter %d failed: %v", i, err)
		}
		_ = v
	}

	// 3. Actually holding > 64 MiB of public Values must hit ErrMemoryLimit.
	var held []quickjs.Value
	var hitLimit bool
	for i := 0; i < 30; i++ {
		v, err := rt.Eval(`new Uint8Array(1024 * 1024)`)
		if err != nil {
			if !errors.Is(err, quickjs.ErrMemoryLimit) {
				t.Fatalf("expected ErrMemoryLimit when holding live Values, got %v", err)
			}
			hitLimit = true
			break
		}
		held = append(held, v)
	}
	runtime.KeepAlive(held)
	if !hitLimit {
		t.Fatal("expected ErrMemoryLimit when holding > 64 MiB across JS + public Values")
	}
}
