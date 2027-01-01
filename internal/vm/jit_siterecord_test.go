//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestSiteRecordLearnedFromSamples's sites in baseline code made at each
// function's first run and in optimized code compiled at each function's
// first calls, with the collector idle and marking: native code's pools of
// the spreads' objects learn into their sites' records (jitFillLiteral)
// and its copies fill a target's own room or take values apart
// (copyProps), and each answer is the specification's.
func TestJITSiteRecordLearnedFromSamples(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	modes := []struct {
		name string
		cfg  func(*testConfig)
		thr  bool
	}{
		{"baseline", func(c *testConfig) { c.jit.baselineFirst, c.jit.baselineOnly, c.jit.baselineTier = true, true, false }, false},
		{"optimized", func(c *testConfig) { c.jit.noBaseline = true }, true},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			regBothMarkingParallel(t, func(t *testing.T) {
				setTestSwitch(t, m.cfg)
				var r *Runtime
				if m.thr {
					r = jitRuntimeForTest(t, Config{JIT: true})
					r.SetJITWarmUp(1, 1)
				} else {
					r = newTestRuntime(t, Config{JIT: true}.withNative(true))
					jitDefaultsForTest(r)
				}
				defer r.Close()
				v, err := r.Run(compileForTest(t, siteRecordSrc))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != siteRecordWant {
					t.Fatalf("got  %s\nwant %s", got, siteRecordWant)
				}
				if m.thr {
					if st := r.JITStats(); st.Compiled == 0 || st.Entries == 0 {
						t.Fatalf("nothing ran optimized: %+v", st)
					}
					return
				}
				for _, name := range []string{"thenNone", "thenSome", "grows"} {
					if r.objFn(globalObject(r, name)).closure.closureCode.jitBL == nil {
						t.Errorf("%s has no baseline code", name)
					}
				}
			})
		})
	}
}

// A function's feedback mark leaves out what a new_object site learns of
// its objects (jitFeedbackMark): a spread's site, its record learned over
// its first objects, changes no mark, as a {} site's room does not.
func TestJITFeedbackMarkLeavesSiteRecords(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	// The interpreter's objects are the site's samples, whatever the process's
	// stress: f compiled at its first calls, a collection that empties its
	// native code's pool has the site settle with no record.
	jitDefaultsForTest(r)
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`var src = {a: 1, 0: 2, 1: 3}; function f(s) { return {...s} } f(src)`)
	cl := r.objFn(globalObject(r, "f")).closure
	m := jitFeedbackMark(cl)
	run(`for (var i = 0; i < 20; i++) f(src)`)
	if ic := newObjectSiteOf(t, r, "f"); siteRecord(ic) != 2 || ic.fills != 0 {
		t.Fatalf("f's site: record %d, %d samples left; want 2, settled", siteRecord(ic), ic.fills)
	}
	if got := jitFeedbackMark(cl); got != m {
		t.Errorf("mark %d after the site learned its record, %d before", got, m)
	}
}

// A spread's site whose function is compiled at its first call learns its
// record from what its native code's pool gives out (jitFillLiteral), as
// the interpreter's site learns from what it makes: the pool's objects it
// still holds, empty, are no samples (siteSamplesLetGo), and the site
// settles with the record of the objects the spread filled.
func TestJITSiteRecordLearnedCompiledFirst(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	defer r.Close()
	r.jitStress = jitStressConfig{threshold: true}
	run := func(src string) {
		t.Helper()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
	}
	run(`var src = {a: 1, 0: 2, 1: 3}; function f(s) { return {...s} } f(src)`)
	if ic := newObjectSiteOf(t, r, "f"); siteRecord(ic) != 0 || ic.fills == 0 {
		countFatalf(t, "after f's first call, its site: record %d, %d samples left; want none, learning", siteRecord(ic), ic.fills)
	}
	run(`for (var i = 0; i < 20; i++) f(src)`)
	if st := r.JITStats(); st.Compiled == 0 || st.Entries == 0 {
		countFatalf(t, "f did not run native code: %+v", st)
	}
	if ic := newObjectSiteOf(t, r, "f"); siteRecord(ic) != 2 || ic.fills != 0 {
		countFatalf(t, "f's site: record %d, %d samples left; want 2, settled", siteRecord(ic), ic.fills)
	}
}

// A spread's target is given the source's record by native code (copyProps)
// and by Go's copy for native code (jitCopyFast) alike, a record of its own
// from the copy's pool, with the collector idle and marking: each copy
// costs what the interpreter's does, and each answer is the interpreter's.
func TestJITSpreadIntoRecordBlock(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `var src = {a: 1, 0: "x", 1: "y", 2: "z"};
		function spread(n) { var o, s = ""; for (var i = 0; i < n; i++) { o = {...src}; s = o[0] + o[2] + o.a } return s + JSON.stringify(o) }
		function copy(n) { var o; for (var i = 0; i < n; i++) o = {...src}; return o }
		copy(500)`
	regBothMarkingParallel(t, func(t *testing.T) {
		want := newTestRuntime(t, Config{})
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.SetJITWarmUp(1, 1)
		for _, rt := range []*Runtime{want, r} {
			if _, err := rt.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 4 {
			src := `var last = spread(500); last`
			wv, err := want.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			gv, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got, want := r.strGo(gv.String()), want.strGo(wv.String()); got != want {
				t.Fatalf("round %d: got %s, interpreter %s", i, got, want)
			}
		}
		var bytes [2]float64
		for i, rt := range []*Runtime{want, r} {
			copies := compileForTest(t, `var kept = copy(4000); 0`)
			at := rt.heap.TotalAllocatedBytes()
			if _, err := rt.Run(copies); err != nil {
				t.Fatal(err)
			}
			bytes[i] = float64(rt.heap.TotalAllocatedBytes()-at) / 4000
		}
		if d := bytes[1] - bytes[0]; d < -2 || d > 2 {
			countErrorf(t, "a copy costs %.1f bytes of the engine's heap, the interpreter's %.1f", bytes[1], bytes[0])
		}
		if ic := newObjectSiteOf(t, r, "spread"); siteRecord(ic) != 3 {
			countFatalf(t, "spread's site learned a record of %d, want 3", siteRecord(ic))
		}
		learned := false
		if c := r.jit.copies; c != nil {
			for i := range c {
				if e := &c[i]; e.to != nil && e.rec > 0 {
					learned = true
					if e.pool == nil || e.pool.Size == 0 {
						t.Fatal("a copy of a record has no pool for its own")
					}
				}
			}
		}
		if !learned {
			countErrorf(t, "no spread of a record was learned for native code")
		}
		if st := r.JITStats(); st.Compiled == 0 || st.Entries == 0 {
			countFatalf(t, "nothing ran natively: %+v", st)
		}
	})
}

// Sources of one layout with few index keys and many, spread in turn: the
// record a copy is given has room for either, once Go has made one of each,
// whichever came first, and native code takes both kinds from the one pool,
// with the collector idle and marking. Each answer is the interpreter's.
func TestJITSpreadRecordsOfAnyRoom(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := `function of(n) { var o = {a: n}; for (var i = 0; i < n; i++) o[i] = "v" + i; return o }
		var none = of(1); delete none[0];
		var srcs = [of(2), of(40), of(3), of(17), none, of(64)];
		function copy(s) { return {...s} }
		function spread(n) { var o, s = ""; for (var i = 0; i < n; i++) { o = copy(srcs[i % srcs.length]); o[1] = i; s += Object.keys(o).length + ":" + o[0] + o[39] + o[63] + "," } return s }`
	regBothMarkingParallel(t, func(t *testing.T) {
		want := newTestRuntime(t, Config{})
		r := jitRuntimeForTest(t, Config{JIT: true})
		r.SetJITWarmUp(1, 1)
		out := func(rt *Runtime, src string) string {
			t.Helper()
			v, err := rt.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			return rt.strGo(v.String())
		}
		for _, rt := range []*Runtime{want, r} {
			if _, err := rt.Run(compileForTest(t, setup)); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 4 {
			if got, want := out(r, "spread(300)"), out(want, "spread(300)"); got != want {
				t.Fatalf("round %d: %s", i, firstDifference(got, want))
			}
		}
		// of(64)'s record is no word, so its copies are of no pool.
		room := 0
		if c := r.jit.copies; c != nil {
			for i := range c {
				if e := &c[i]; e.rec > 0 {
					room = max(room, int(e.pool.Room))
				}
			}
		}
		if room != 40 {
			countErrorf(t, "the copies' records have room for %d values, want 40", room)
		}
		if st := r.JITStats(); st.Compiled == 0 || st.Entries == 0 {
			countFatalf(t, "nothing ran natively: %+v", st)
		}
	})
}
