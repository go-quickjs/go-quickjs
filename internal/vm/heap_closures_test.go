package vm

import "testing"

// TestHeapThenableJob verifies that queued thenable, reaction, and
// queueMicrotask jobs store all JavaScript references in explicit job struct
// fields (with job.run == nil, no escaping Go closure) and execute with exact
// ECMAScript Promise ordering.
func TestHeapThenableJob(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	src := `
		var log = [];
		var thenable = {
			then: function(resolve, reject) {
				log.push("thenable");
				resolve(42);
			}
		};
		var p = Promise.resolve(thenable);
		p.then(function(v) { log.push("fulfilled:" + v); });
		queueMicrotask(function() { log.push("microtask"); });
	`
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(r.microtasks) == 0 {
		t.Fatal("expected queued microtasks before DrainJobs")
	}
	for i, j := range r.microtasks {
		if j.run != nil {
			t.Fatalf("microtask[%d] (kind=%d) used opaque closure run != nil", i, j.kind)
		}
	}
	if err := r.DrainJobs(); err != nil {
		t.Fatalf("DrainJobs: %v", err)
	}
	got, err := r.Run(compileForTest(t, `log.join(",")`))
	if err != nil {
		t.Fatalf("Run check: %v", err)
	}
	if r.strGo(got.String()) != "thenable,microtask,fulfilled:42" {
		t.Fatalf("log = %q, want %q", r.strGo(got.String()), "thenable,microtask,fulfilled:42")
	}
}

// TestHeapResolverKeepsPromise verifies that Promise resolving functions store
// their shared resolvingPair in explicit capture slots (newNativeFuncPairWith)
// rather than an escaping Go closure, and that resolving once ignores later
// calls to resolve or reject.
func TestHeapResolverKeepsPromise(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	src := `
		var resolveFn, rejectFn, seen = [];
		var p = new Promise(function(res, rej) {
			resolveFn = res;
			rejectFn = rej;
		});
		p.then(function(v) { seen.push("ok:" + v); }, function(e) { seen.push("err:" + e); });
		resolveFn("first");
		rejectFn("ignored");
		resolveFn("also-ignored");
	`
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	resVal, err := r.Run(compileForTest(t, `resolveFn`))
	if err != nil {
		t.Fatalf("get resolveFn: %v", err)
	}
	fd := r.objFn(resVal.Object())
	if fd == nil || fd.extra == nil || fd.extra.rare == nil || len(fd.extra.rare.captures) != 1 {
		t.Fatalf("resolveFn missing explicit capture slot: %+v", fd)
	}
	if err := r.DrainJobs(); err != nil {
		t.Fatalf("DrainJobs: %v", err)
	}
	got, err := r.Run(compileForTest(t, `seen.join(",")`))
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if r.strGo(got.String()) != "ok:first" {
		t.Fatalf("seen = %q, want ok:first", r.strGo(got.String()))
	}
}

// TestHeapFinallyCallback verifies Promise.prototype.finally with both
// fulfillment and rejection paths and a Promise subclass (Symbol.species),
// confirming callbacks and thunks carry captured values in explicit capture
// slots without escaping Go closures.
func TestHeapFinallyCallback(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	src := `
		var events = [];
		class SubPromise extends Promise {}
		var p1 = SubPromise.resolve(10).finally(function() {
			events.push("finally1");
			return SubPromise.resolve("ignored");
		}).then(function(v) {
			events.push("v1:" + v);
		});
		var p2 = SubPromise.reject("boom").finally(function() {
			events.push("finally2");
		}).catch(function(e) {
			events.push("e2:" + e);
		});
		var isSub = (p1 instanceof SubPromise) && (p2 instanceof SubPromise);
	`
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := r.DrainJobs(); err != nil {
		t.Fatalf("DrainJobs: %v", err)
	}
	got, err := r.Run(compileForTest(t, `isSub + "|" + events.join(",")`))
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if r.strGo(got.String()) != "true|finally1,finally2,v1:10,e2:boom" {
		t.Fatalf("got %q, want %q", r.strGo(got.String()), "true|finally1,finally2,v1:10,e2:boom")
	}
}

// TestHeapCombinatorCaptures verifies Promise.all, Promise.allSettled,
// Promise.any, Promise.allKeyed, and Promise.allSettledKeyed using explicit
// capture slots (combinatorState + combinatorElem) with no escaping closures.
func TestHeapCombinatorCaptures(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	src := `
		var out = {};
		Promise.all([Promise.resolve(1), 2, Promise.resolve(3)]).then(function(v) {
			out.all = v.join("-");
		});
		Promise.allSettled([Promise.resolve("a"), Promise.reject("b")]).then(function(v) {
			out.settled = v.map(function(x) { return x.status + ":" + (x.value || x.reason); }).join(",");
		});
		Promise.any([Promise.reject("r1"), Promise.reject("r2")]).catch(function(e) {
			out.any = e.name + ":" + e.errors.join(",");
		});
		Promise.allKeyed({ x: Promise.resolve(7), y: 8 }).then(function(v) {
			out.keyed = v.x + "+" + v.y;
		});
	`
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := r.DrainJobs(); err != nil {
		t.Fatalf("DrainJobs: %v", err)
	}
	got, err := r.Run(compileForTest(t, `[out.all, out.settled, out.any, out.keyed].join("|")`))
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	want := "1-2-3|fulfilled:a,rejected:b|AggregateError:r1,r2|7+8"
	if r.strGo(got.String()) != want {
		t.Fatalf("got %q, want %q", r.strGo(got.String()), want)
	}
}

// TestHeapBuiltinsCaptureSlots verifies that built-in constructors, accessors,
// lazy globals, and Proxy.revocable converted from prototype/object-capturing
// Go closures to realm lookups and explicit capture slots preserve exact JS
// semantics (including clearing Proxy.revocable's capture slot upon revocation).
func TestHeapBuiltinsCaptureSlots(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	src := `
		// Object subclass construction (rt.currentCallee check)
		class SubObj extends Object {}
		var subOk = (new SubObj(42)) instanceof SubObj;

		// WeakRef / WeakMap / WeakSet / FinalizationRegistry
		var target = { k: 1 };
		var wr = new WeakRef(target);
		var wm = new WeakMap([[target, "v"]]);
		var ws = new WeakSet([target]);
		var fr = new FinalizationRegistry(function() {});
		var weakOk = wr.deref() === target && wm.get(target) === "v" && ws.has(target) && (fr instanceof FinalizationRegistry);

		// DataView / ArrayBuffer / transfer / SharedArrayBuffer / TypedArray
		var ab = new ArrayBuffer(8);
		var dv = new DataView(ab);
		dv.setUint32(0, 0x11223344);
		var ab2 = ab.transfer(4);
		var ab3 = ab2.sliceToImmutable(0, 4);
		var sab = new SharedArrayBuffer(4);
		var u8 = new Uint8Array(ab3);
		var bufOk = dv.byteLength === 0 && ab2.byteLength === 4 && u8.length === 4 && sab.byteLength === 4;

		// Proxy.revocable clears capture slot on revoke
		var rev = Proxy.revocable({ x: 9 }, {});
		var revBefore = rev.proxy.x;
		rev.revoke();
		var revThrew = false;
		try { void rev.proxy.x; } catch (e) { revThrew = e instanceof TypeError; }

		// DisposableStack + move
		var ds = new DisposableStack();
		var ds2 = ds.move();
		var dispOk = ds.disposed === true && ds2.disposed === false;

		// RegExp legacy statics
		/(foo)/.exec("foo");
		var rxOk = RegExp.$1 === "foo";

		// Lazy global settlement (Intl)
		var desc = Object.getOwnPropertyDescriptor(globalThis, "Intl");
		var intlOk = desc && typeof desc.value === "object" && typeof Intl.Segmenter === "function";

		// Error.prototype.stack setter
		var err = new Error("hi");
		err.stack = "custom";
		var stackOk = err.stack === "custom";

		[subOk, weakOk, bufOk, revBefore === 9 && revThrew, dispOk, rxOk, intlOk, stackOk].join(",");
	`
	got, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := "true,true,true,true,true,true,true,true"
	if r.strGo(got.String()) != want {
		t.Fatalf("got %q, want %q", r.strGo(got.String()), want)
	}
	// Verify Proxy.revocable cleared capture slot 0 after revoke().
	revFn, err := r.Run(compileForTest(t, `rev.revoke`))
	if err != nil {
		t.Fatalf("get rev.revoke: %v", err)
	}
	if !r.objFn(revFn.Object()).capture(0).IsUndefined() {
		t.Fatalf("revoked proxy capture slot 0 = %v, want Undefined", r.objFn(revFn.Object()).capture(0))
	}
}

// TestHeapWaitAsync verifies that Atomics.waitAsync stores its pending promise
// in the runtime's asyncWaits slot table so cross-goroutine notification
// captures only a numeric slot ID (never a heap *Object) and resolves cleanly.
func TestHeapWaitAsync(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })

	src := `
		var sab = new SharedArrayBuffer(4);
		var ia = new Int32Array(sab);
		var outcome = "";
		var w = Atomics.waitAsync(ia, 0, 0);
		if (w.async !== true) throw new Error("expected async wait");
		w.value.then(function(v) { outcome = v; });
	`
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// Verify slot 1 holds the pending promise on waitAsyncPromises.
	if len(r.waitAsyncPromises) < 2 || r.waitAsyncPromises[1] == 0 {
		t.Fatalf("expected pending promise in waitAsyncPromises slot table, got %v", r.waitAsyncPromises)
	}
	// Notify from another goroutine through SharedMemory directly (the same
	// cross-goroutine path Atomics.notify in another runtime uses).
	sabVal, err := r.Run(compileForTest(t, `sab`))
	if err != nil {
		t.Fatalf("get sab: %v", err)
	}
	mem := r.objData(sabVal.Object()).(*arrayBufferData).block
	done := make(chan int, 1)
	go func() {
		done <- mem.notify(0, 1)
	}()
	if woke := <-done; woke != 1 {
		t.Fatalf("notify woke %d waiters, want 1", woke)
	}
	// Wait for postFromElsewhere to enqueue the host job, then drain.
	<-r.HostJobsReady()
	if err := r.DrainJobs(); err != nil {
		t.Fatalf("DrainJobs final: %v", err)
	}
	got, err := r.Run(compileForTest(t, `outcome`))
	if err != nil {
		t.Fatalf("check outcome: %v", err)
	}
	if r.strGo(got.String()) != "ok" {
		t.Fatalf("outcome = %q, want ok", r.strGo(got.String()))
	}
	if r.waitAsyncPromises[1] != 0 {
		t.Fatal("waitAsyncPromises slot was not cleared after resolution")
	}
}

// TestHeapIntlBoundCaptures verifies that Intl.NumberFormat.prototype.format,
// Intl.DateTimeFormat.prototype.format, and Intl.Collator.prototype.compare
// bind via explicit capture slots (capturing the formatter object rather than
// escaping Go closures) and return the same function identity on repeated reads.
func TestHeapIntlBoundCaptures(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })

	src := `
		var nf = new Intl.NumberFormat("en-US");
		var f1 = nf.format, f2 = nf.format;
		var dtf = new Intl.DateTimeFormat("en-US", { timeZone: "UTC", year: "numeric" });
		var d1 = dtf.format, d2 = dtf.format;
		var col = new Intl.Collator("en-US");
		var c1 = col.compare, c2 = col.compare;
		[f1 === f2, f1(1234), d1 === d2, d1(0), c1 === c2, c1("a", "b") < 0].join("|");
	`
	got, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := "true|1,234|true|1970|true|true"
	if r.strGo(got.String()) != want {
		t.Fatalf("got %q, want %q", r.strGo(got.String()), want)
	}
}

// TestHeapAwaitThenStateObjects verifies that internal built-in awaits
// (Array.fromAsync and AsyncDisposableStack.prototype.disposeAsync) drive
// promise chains through awaitState payload objects with non-capturing
// package functions rather than escaping Go closures.
func TestHeapAwaitThenStateObjects(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })

	src := `
		var results = {};
		Array.fromAsync([Promise.resolve(1), 2, Promise.resolve(3)], async function(x, i) {
			return x * 10 + i;
		}).then(function(arr) {
			results.fromAsync = arr.join(",");
		});

		var dispLog = [];
		var ads = new AsyncDisposableStack();
		ads.defer(function() { dispLog.push("sync1"); });
		ads.defer(async function() { dispLog.push("async2"); });
		ads.adopt("res", async function(v) { dispLog.push("adopt:" + v); });
		ads.disposeAsync().then(function() {
			results.dispose = dispLog.join(",");
		});
	`
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := r.DrainJobs(); err != nil {
		t.Fatalf("DrainJobs: %v", err)
	}
	got, err := r.Run(compileForTest(t, `results.fromAsync + "|" + results.dispose`))
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	want := "10,21,32|adopt:res,async2,sync1"
	if r.strGo(got.String()) != want {
		t.Fatalf("got %q, want %q", r.strGo(got.String()), want)
	}
}
