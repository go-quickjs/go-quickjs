//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// argsMappedReadSrc reads the elements of sloppy functions' arguments
// objects, mapped, which their makers let out: at0 at an index in the
// instruction, at at a computed one or a string that names one, sum in a
// loop. mk's object has more elements than it has parameters, less's
// fewer, twice's two parameters of one name. prep changes the object as
// mode says after the readers are compiled, set writes the parameter
// from outside once mk has returned.
//
// shared's inner functions have the parameter as a variable of their own
// closure, which they write between two reads of the element that aliases
// it: count a number, objs an object, by a function of theirs, through
// also the object's element itself.
const argsMappedReadSrc = `
var mode = 0, set;
function prep(o) {
	switch (mode) {
	case 1: Object.freeze(o); break;
	case 2: delete o[1]; break;
	case 3: delete o[1]; o[1] = "again"; break;
	case 4: Object.defineProperty(o, 1, {writable: false}); set(50); break;
	case 5: Object.defineProperty(o, 1, {get() { return "g" + this.length }}); break;
	case 6: Object.defineProperty(o, 1, {enumerable: false}); set(60); break;
	case 7: Object.defineProperty(o, 1, {value: 70}); break;
	case 8: o[1] = 80; break;
	case 9: delete o[1]; Object.setPrototypeOf(o, {get 1() { return "up" + this.length }}); break;
	case 10: o.length = 1; break;
	}
	return o;
}
function mk(a, b) { set = function(v) { b = v }; a = a + 1; return arguments }
function less(a, b, c) { b = 5; return arguments }
function twice(a, a) { a = a + 1; return arguments }
function at0(o) { return o[0] }
function at(o, k) { return o[k] }
function sum(o) { var s = 0; for (var i = 0; i < 3; i++) s += o[i]; return s }
function shared(p) {
	var o = arguments;
	function put(v) { p = v }
	return {
		count(n) { var s = 0; for (var i = 0; i < n; i++) { p = i; s += o[0]; p = i + 0.5; s += o[0] } return s },
		objs(n) { var s = 0; for (var i = 0; i < n; i++) { put({n: i}); s += o[0].n; put({n: 1}); s += o[0].n } return s },
		through(n) { var s = 0; for (var i = 0; i < n; i++) { o[0] = i; s += p; p = 2; s += o[0] } return s },
	};
}
var sh = shared(0), count = sh.count, objs = sh.objs, through = sh.through;
function drive(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var o = mk(i, 2, 3);
		s += at0(o) + at(o, 1) + at(o, 2) + at(o, "1") + sum(o);
	}
	return s;
}
function warm() { mode = 0; drive(200); count(200); objs(200); through(200) }
`

// TestJITMappedArgumentsReads has Go read a mapped arguments object's
// elements from native code, each its parameter's value as it stands: once
// warm no host exit at the reads, where each had left native code. An
// element the object has as no plain element of its own -- a hole, read up
// the chain, one whose attributes put it in the property table, a getter
// -- leaves, as a write of an element does. Each answer is the
// interpreter's.
func TestJITMappedArgumentsReads(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const read = "var o = mk(1, 2, 3); prep(o); at0(o) + ':' + at(o, 1) + ':' + at(o, '1') + ':' + at(o, 2)"
	cases := []struct {
		name, src, want string
		native          bool // no element read leaves native code
	}{
		{"drive", "mode = 0; '' + drive(200)", "42600", true},
		{"written since", "mode = 0; var o = mk(1, 2, 3), s = at(o, 1); set(9); s + ':' + at(o, 1) + ':' + sum(o)", "2:9:14", true},
		{"fewer arguments", "var o = less(7); at0(o) + ':' + at(o, 1)", "7:undefined", false},
		{"one name twice", "var o = twice(7, 8); at0(o) + ':' + at(o, 1)", "7:9", true},
		{"past the elements", "at(mk(1, 2, 3), 3) + ':' + at(mk(1, 2, 3), 1.5)", "undefined:undefined", false},
		{"frozen", "mode = 1; " + read, "2:2:2:3", false},
		{"deleted", "mode = 2; " + read, "2:undefined:undefined:3", false},
		{"deleted and written", "mode = 3; " + read + " + ':' + (set(4), at(o, 1))", "2:again:again:3:again", false},
		{"read-only", "mode = 4; " + read, "2:2:2:3", false},
		{"getter", "mode = 5; " + read, "2:g3:g3:3", false},
		{"not enumerable", "mode = 6; " + read, "2:60:60:3", false},
		{"defined", "mode = 7; " + read + " + ':' + (set(4), at(o, 1))", "2:70:70:3:4", false},
		{"written through", "mode = 8; " + read + " + ':' + (set(4), at(o, 1))", "2:80:80:3:4", true},
		{"up the chain", "mode = 9; " + read, "2:up3:up3:3", false},
		{"length written", "mode = 10; " + read, "2:2:2:3", true},
		{"the reader's own numbers", "'' + count(200)", "39900", true},
		{"the reader's own objects", "'' + objs(200)", "20100", true},
		{"both ways", "'' + through(200)", "20300", false},
	}
	regFourParallel(t, func(t *testing.T) {
		rts := regNativeRuntimes(t, argsMappedReadSrc)
		show := func(src string) (got [2]string) {
			for i, rt := range rts {
				v, err := rt.Run(compileForTest(t, src))
				got[i] = regNativeShow(rt, v, err)
			}
			return got
		}
		for range 40 {
			show("warm()")
		}
		for _, name := range []string{"at0", "count", "objs"} {
			if _, e := regProfitEntry(t, rts[0], name); e.life.notNative || e.life.entrySlow {
				countErrorf(t, "%s not native: notNative %v, judged slow %v", name, e.life.notNative, e.life.entrySlow)
			}
		}
		for _, tc := range cases {
			before := argsReadHosts(rts[0])
			got := show(tc.src)
			if got[0] != got[1] || got[0] != tc.want {
				t.Errorf("%s: with the JIT %q, without %q, want %q", tc.name, got[0], got[1], tc.want)
			}
			if n := argsReadHosts(rts[0]) - before; tc.native && n != 0 {
				countErrorf(t, "%s: %d host exits at element reads once warm, want 0", tc.name, n)
			}
			show("warm()")
		}
	})
}

// argsMappedKeptSrc reads one of a mapped arguments object's element and
// the parameter it aliases, writes the other, and uses what it read:
// wr's store has met names, indices, arrays and typed arrays, so it is
// Go's (ssa.GoKeyedWrite), wa's arrays alone, and paramDirect's own mapped
// objects alone.
const argsMappedKeptSrc = `
function wr(a, k, w) { a[k] = w }
function wa(a, k, w) { a[k] = w }
for (var j = 0; j < 40; j++) {
	wr({}, "k" + j % 9, 1); wr({["q" + j % 7]: 1}, j % 5, 1);
	wr([1, 2, 3], j % 3, 1); wa([1, {}, 3], j % 3, j & 1 ? {} : 1); wr(new Float64Array(4), j % 4, 1);
}
var other = {v: -1};
function make(p) {
	var o = arguments;
	function put(v) { p = v }
	function show(t) { return typeof t === "object" ? t.v : t }
	return {
		set: put,
		elemParam(k, w) { const t = o[k]; p = w; return show(t) + ":" + (p === w) + ":" + (o[k] === w) },
		elemPut(k, w) { const t = o[k]; put(w); return show(t) + ":" + (p === w) + ":" + (o[k] === w) },
		elemStore(k, w) { const t = o[k]; wr(o, k, w); return show(t) + ":" + (p === w) + ":" + (o[k] === w) },
		paramStore(k, w) { const t = p; wr(o, k, w); return show(t) + ":" + (p === w) + ":" + (o[k] === w) },
		paramArray(k, w) { const t = p; wa(o, k, w); return show(t) + ":" + (p === w) + ":" + (o[k] === w) },
		paramDirect(k, w) { const t = p; o[k] = w; return show(t) + ":" + (p === w) + ":" + (o[k] === w) },
	};
}
var m = make(0);
function run(f, n, kind, w) {
	var ok = 0;
	for (var i = 0; i < n; i++) {
		var x = kind === 0 ? {v: i} : kind === 1 ? "s" + i : i + 0.5;
		var want = (kind === 0 ? i : x) + ":true:true";
		if ((m.set(x), f(0, w)) === want) ok++;
	}
	return ok;
}
`

// TestJITMappedArgumentsKeepWhatIsRead checks that a value read from a
// mapped arguments object's element is still that value once its
// parameter has been written, and one read from the parameter once the
// element has: an object, a string and a number, each written over with
// an object and with a number, and each write seen by both.
func TestJITMappedArgumentsKeepWhatIsRead(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regFourParallel(t, func(t *testing.T) {
		rts := regNativeRuntimes(t, argsMappedKeptSrc)
		for round := range 8 {
			for _, f := range []string{"elemParam", "elemPut", "elemStore", "paramStore", "paramArray", "paramDirect"} {
				for kind := range 3 {
					for _, w := range []string{"other", "7"} {
						src := fmt.Sprintf("'' + run(m.%s, 100, %d, %s)", f, kind, w)
						for i, rt := range rts {
							v, err := rt.Run(compileForTest(t, src))
							if got := regNativeShow(rt, v, err); got != "100" {
								t.Errorf("round %d, %s, JIT %v: %s right of 100", round, src, i == 0, got)
							}
						}
					}
				}
			}
		}
		fv, err := rts[0].Run(compileForTest(t, "m.elemParam"))
		if err != nil {
			t.Fatal(err)
		}
		if e := rts[0].objFn(fv.Object()).closure.closureCode.jitReg; e == nil || e.code == nil {
			t.Error("elemParam was not compiled")
		}
	})
}

// argsReadHosts is r's host exits at element reads.
func argsReadHosts(r *Runtime) uint64 {
	h := r.RegNativeStats().HostOps
	return h["get_index"] + h["get_index_imm"]
}
