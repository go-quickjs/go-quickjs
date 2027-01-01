//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The package's tests run with the arguments of each frame made of a level
// the bridge entered checked against those in the level's argument area
// (jitFrameArgsCheck), as the verifier's build does (jit_bridge_verify.go).
func init() { jitFrameArgsCheck = jitVerifyFrameArgs }

// bridgeArgsSetup is a script of callees that keep their arguments, each
// leaving native code at a Proxy's property before it reads them, and of
// strict sites that call them in tail position, each pair functions of its
// own. drive(from, to, n) calls the pairs from from to to, n times each at
// every depth of depths, out of down, which the handlers run, so that the
// bridge enters the site's code and, past tailCallDepth, the site gives its
// frame to the callee natively; its result has a line a pair and depth.
// Among the callees: one that calls a function the handlers run first
// (framed: nativegen's levelFrame), ones whose arguments object or a
// closure reading it outlives the frame, and one that grows the stack past
// it, one that hands them on, and ones that read what else of a frame the
// call decides: its receiver, its home object, new.target. Among the sites:
// ones that have made their frame the handlers' before they give it
// (framed, framedTwice), ones two and three gives away (twice, thrice), one
// whose giver Go took over (leavesBetween), one that keeps arguments of its
// own, which never gives its frame, and ones of as many arguments as such a
// call takes natively -- thirteen, twelve through Function.prototype.call --
// and of more, past what the context holds (method12 to through20), each
// with the callees that read arguments by their count alone.
var bridgeArgsSetup = func() string {
	const read = `arguments.length + "," + arguments[0] + "," + arguments[1] + "," + arguments[4] + "," + arguments[arguments.length - 1]`
	callees := [][2]string{
		{"sloppy", `function () { var k = px.v; return k + "/" + READ }`},
		{"strict", `function (a, b) { "use strict"; var k = px.v; a = 9; return k + "/" + a + b + "/" + READ }`},
		{"mapped", `function (a, b) { var k = px.v; a = a + "!"; arguments[1] = "m"; return k + "/" + a + b + "/" + READ }`},
		{"aliased", `function (a, b) { a = a + "!"; return px.v + "/" + a + b + "/" + READ }`},
		{"rest", `function (a, ...r) { var k = px.v; return k + "/" + a + "/" + r.length + ":" + r.join() }`},
		{"restLate", `function (a = px.v, ...r) { return a + "/" + r.length + ":" + r.join() }`},
		{"framed", `function () { var k = w(1) + w(2); k += px.v; return k + "/" + READ }`},
		{"loops", `function () { var k = 0; for (var j = 0; j < 3; j++) k += w(j) + px.v + arguments.length; return k + "/" + READ }`},
		{"outlives", `function () { var k = px.v; later.push(arguments); return k + arguments.length }`},
		{"closure", `function () { var k = px.v; later.push([() => arguments[1], arguments.length]); return k }`},
		{"grows", `function () { var k = px.v + grow(150); return k + "/" + READ }`},
		{"forwards", `function () { var k = px.v; return k + inner.apply(this, arguments) }`},
		{"receiver", `function () { "use strict"; var k = px.v; return k + "/" + (this && this.tag) + arguments.length }`},
		{"home", `({ __proto__: { t() { return this.tag } }, m() { "use strict"; var k = px.v; return k + (this && super.t()) + arguments.length } }).m`},
		{"newTarget", `function () { var k = px.v; return k + "/" + (new.target === undefined) + arguments.length }`},
		{"newTargetAlone", `function () { "use strict"; var k = w(1) + px.v; return k + "/" + (new.target === undefined) }`},
		{"class", `class { constructor() { this.n = arguments.length } }`},
		{"throws", `function () { var k = px.v; if (arguments[0] === "x3") throw new Error("t" + arguments.length); return k + "/" + READ }`},
	}
	sites := [][2]string{
		{"method0", `"use strict"; return function (o, x, y) { return o.m() }`},
		{"method1", `"use strict"; return function (o, x, y) { return o.m(x) }`},
		{"method2", `"use strict"; return function (o, x, y) { return o.m(x, y) }`},
		{"method5", `"use strict"; return function (o, x, y) { return o.m(x, y, 3, 4, y) }`},
		{"plain", `"use strict"; return function (o, x, y) { var f = o.m; return f(x, y) }`},
		{"through", `"use strict"; return function (o, x, y) { return o.m.call(o, x, y) }`},
		{"apply", `"use strict"; return function (o, x, y) { return o.m.apply(o, [x, y]) }`},
		{"arrow", `"use strict"; return (o, x, y) => o.m(x, y)`},
		{"framed", `"use strict"; return function (o, x, y) { var t = w(1) + w(2); return o.m(x, y + t) }`},
		{"twice", `"use strict"; function mid(o, y, x) { return o.m(y, x) } return function (o, x, y) { return mid(o, x, y) }`},
		{"thrice", `"use strict"; function last(o, x, y) { return o.m(x, y) } function mid(o, y, x) { return last(o, x, y) } return function (o, x, y) { return mid(o, y, x) }`},
		{"framedTwice", `"use strict"; function mid(o, y, x) { var t = w(1); return o.m(y + t, x) } return function (o, x, y) { var t = w(2); return mid(o, y + t, x) }`},
		{"leavesBetween", `"use strict"; function mid(o, y, x) { return o.m(y, x + px.v) } return function (o, x, y) { return mid(o, y, x) }`},
		{"keeps", `"use strict"; return function (o, x, y) { var n = arguments.length + px.v; return o.m(n, x, y) }`},
		{"notTail", `"use strict"; return function (o, x, y) { var v = o.m(x, y); return v }`},
		{"sloppy", `return function (o, x, y) { return o.m(x, y) }`},
	}
	short := len(sites)
	for _, n := range []int{12, 13, 14, 15, 16, 17, 20} {
		var list strings.Builder
		for i := 2; i < n; i++ {
			fmt.Fprintf(&list, ", y + %d", i)
		}
		sites = append(sites,
			[2]string{fmt.Sprint("method", n), fmt.Sprintf(`"use strict"; return function (o, x, y) { return o.m(x, y%s) }`, &list)},
			[2]string{fmt.Sprint("through", n), fmt.Sprintf(`"use strict"; return function (o, x, y) { return o.m.call(o, x, y%s) }`, &list)})
	}
	var b strings.Builder
	b.WriteString(bridgeArgsPrelude)
	for i, s := range sites {
		for _, c := range callees {
			if i >= short && !slices.Contains([]string{"sloppy", "strict", "rest", "framed", "forwards"}, c[0]) {
				continue
			}
			fmt.Fprintf(&b, "pairs.push({ name: %q, site: (function () { %s })(), o: { tag: 't', m: %s } });\n",
				s[0]+"/"+c[0], s[1], strings.ReplaceAll(c[1], "READ", read))
		}
	}
	return b.String()
}()

// bridgeArgsPrelude is what bridgeArgsSetup's pairs and tests run with.
const bridgeArgsPrelude = `
var px = new Proxy({ v: 1 }, {});
function w(x) { var env = { x: x }; with (env) { return x + 1 } }
function grow(n) { return n === 0 ? 0 : 1 + grow(n - 1) }
var inner = function (a, b) { return arguments.length + "," + a + "," + b + (this && this.tag) };
var later = [], pairs = [], depths = [0, 10, 40, 100, 400];
function down(p, n, d) {
	if (d > 0) return [down(p, n, d - 1)][0];
	var out = "", site = p.site, o = p.o;
	for (var i = 0; i < n; i++) {
		var x = i % 3 === 2 ? { toString() { return "o" } } : "x" + i;
		try { out += site(o, x, i) + ";" } catch (e) { out += e.message + ";" }
	}
	for (var i = 0; i < later.length; i++) {
		var a = later[i];
		out += (typeof a[0] === "function" && a.length === 2 ? a[0]() + ":" + a[1] : a.length + ":" + a[0] + ":" + a[1]) + ";";
	}
	later = [];
	return out;
}
function drive(from, to, n) {
	var out = "";
	for (var i = from; i < to; i++) for (var j = 0; j < depths.length; j++)
		out += pairs[i].name + "@" + depths[j] + " " + down(pairs[i], n, depths[j]) + "\n";
	return out;
}`

// TestBridgeTailKeptArguments has levels the bridge entered give their
// frames natively, past tailCallDepth, to code that keeps its arguments,
// which then leaves native code: the frame Go makes of the level has the
// callee's arguments, those its call gave it, not the entered function's
// none (jitBridgeGivenArgs) -- however Go comes to make it, at an exit or
// a call of Go (jitBridgeFrame), or for the handlers' call the level makes
// (nativegen's levelFrame), and of a frame made before the give too
// (bridgeArgsSetup). Every pair and depth reads as in the interpreter, in
// every tier: from the handlers with the optimizing tier alone, with
// baseline code from the first run, with the callees not compiled, on the
// Go handler table, with compiles in the background, with every code
// deoptimized early, idle and while the collector marks.
func TestBridgeTailKeptArguments(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	pairs := func(t *testing.T, r *Runtime) int {
		v, err := r.Run(compileForTest(t, "pairs.length"))
		if err != nil {
			t.Fatal(err)
		}
		return int(v.Number())
	}
	const n = 8
	ref := newTestRuntime(t, Config{}.withNative(false))
	defer ref.Close()
	if _, err := ref.Run(compileForTest(t, bridgeArgsSetup)); err != nil {
		t.Fatal(err)
	}
	all := pairs(t, ref)
	v, err := ref.Run(compileForTest(t, fmt.Sprintf("drive(0, %d, %d)", all, n)))
	if err != nil {
		t.Fatal(err)
	}
	want := ref.strGo(v.String())
	if !strings.Contains(want, "method2/sloppy@40 1/2,x0,0,undefined,0;") {
		t.Fatalf("the interpreter's answers: %.300s", want)
	}
	for _, m := range []struct {
		name                             string
		baseline, noNative, noCallee, bg bool
		marking                          bool
		stress                           jitStressConfig
	}{
		{name: "optimized"},
		{name: "optimized, marking", marking: true},
		{name: "baseline first", baseline: true},
		{name: "baseline first, marking", baseline: true, marking: true},
		{name: "callees interpreted", noCallee: true},
		{name: "Go handlers", noNative: true},
		{name: "background", bg: true, baseline: true},
		{name: "deoptimized", stress: jitStressConfig{budget: 3, deopt: 7}},
	} {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			if m.baseline {
				setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineFirst = true, true })
			}
			if m.marking {
				jitMarkingForTest(t)
			}
			nativeMarking(t, m.marking)
			r := newTestRuntime(t, Config{JIT: true}.withNative(!m.noNative))
			defer r.Close()
			r.jitStress = m.stress
			r.SetJITWarmUp(1, 1)
			r.SetJITBackground(m.bg)
			run := func(src string) string {
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatal(err)
				}
				return r.strGo(v.String())
			}
			if _, err := r.Run(compileForTest(t, bridgeArgsSetup)); err != nil {
				t.Fatal(err)
			}
			jitClosureOfForTest(t, r, "down").closureCode.jitRegRefused = true
			if m.noCallee {
				if _, err := r.Run(compileForTest(t, "for (var i = 0; i < pairs.length; i++) globalThis['callee' + i] = pairs[i].o.m")); err != nil {
					t.Fatal(err)
				}
				for i := range all {
					jitClosureOfForTest(t, r, fmt.Sprint("callee", i)).closureCode.jitRegRefused = true
				}
			}
			args := len(r.argStack)
			var got string
			drive := func() {
				got = run(fmt.Sprintf("drive(0, %d, %d)", all, n))
				bridgeStackEmptyForTest(t, r, args)
			}
			for range 3 {
				drive()
			}
			// In the background a busy worker may have had none of the code
			// ready yet that gives levels away: the rounds go on, each after
			// the compiles asked for so far are in.
			for more := 0; m.bg && more < 20 && r.jit.bridgeGivenArgs == 0; more++ {
				jitWaitDrainForTest(r)
				drive()
			}
			bad := 0
			g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
			for i := range w {
				if i >= len(g) || g[i] != w[i] {
					if bad++; bad < 12 {
						t.Errorf("got  %.200s\nwant %.200s", g[min(i, len(g)-1)], w[i])
					}
				}
			}
			if bad != 0 {
				t.Errorf("%d of %d pairs and depths differ", bad, len(w)-1)
			}
			if bridged, _, _ := r.JITBridgeCounts(); !m.noNative && bridged == 0 {
				countErrorf(t, "the bridge entered nothing")
			}
			t.Logf("given levels' arguments: %d", r.jit.bridgeGivenArgs)
			if !m.noNative && !m.noCallee && r.jit.bridgeGivenArgs == 0 {
				countErrorf(t, "Go took over no level given to code that keeps its arguments")
			}
		})
	}
}
