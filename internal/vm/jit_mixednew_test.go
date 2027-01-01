//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// mixedNewSetup makes constructors of every kind, whose bodies are work,
// and run(site, names...), which gives site(K, x) -- a function that
// constructs with K at one place, or what one leaves behind -- the
// constructors named: the first alone until it is compiled, then each
// with those before it by turns, and says what each construction gave,
// each answer once.
func mixedNewSetup(work string) string {
	return strings.NewReplacer("WORK", work, "PARENT", "class P { constructor(x) { this.x = x; "+work+" } }").Replace(mixedNewSource)
}

// The bodies: one a call may be inlined with, and one with a handler,
// whose calls are always calls.
const (
	mixedNewInlined = "let t = 0; for (let i = 0; i < 3; i++) t += i; this.a = this.b = this.c = t; this.y = t; last = this;"
	mixedNewCalled  = "let t = 0; try { t += x } catch (e) { t = e } this.a = this.b = this.c = t; this.y = t; last = this;"
)

const mixedNewSource = `
	var last;
	var kinds = {
		base: (() => { class K { constructor(x) { this.x = x; WORK } }; return K })(),
		plain: (() => { function K(x) { this.x = x; WORK }; return K })(),
		object: (() => { class K { constructor(x) { this.x = x; WORK return { own: x } } }; return K })(),
		primitive: (() => { class K { constructor(x) { this.x = x; WORK return x } }; return K })(),
		undef: (() => { class K { constructor(x) { this.x = x; WORK return undefined } }; return K })(),
		derived: (() => { PARENT class K extends P { constructor(x) { super(x); WORK } }; return K })(),
		derivedUndef: (() => { PARENT class K extends P { constructor(x) { super(x); WORK return undefined } }; return K })(),
		derivedObject: (() => { PARENT class K extends P { constructor(x) { super(x); WORK return { own: x } } }; return K })(),
		derivedPrimitive: (() => { PARENT class K extends P { constructor(x) { super(x); WORK return x } }; return K })(),
		derivedDefault: (() => { PARENT class K extends P {}; return K })(),
	};
	function construct(K, x) { return new K(x) }
	function added(K, x) { const v = x - 1; return new K(v + 1) }
	function dropped(K, x) { last = undefined; new K(x); return last }
	function show(o, K, x) {
		if (o === null || typeof o !== 'object') return String(o) + '!';
		return (o instanceof K ? 'K ' : '- ') + Object.keys(o).join('') + (('own' in o ? o.own : o.x) === x ? '' : ' of another x');
	}
	function run(site, ...names) {
		const seen = names.map(() => new Set());
		const one = (k, x) => {
			const K = kinds[names[k]];
			let s;
			try { s = show(site(K, x), K, x) } catch (e) { s = e.name }
			seen[k].add(s);
		};
		for (let i = 0; i < 600; i++) one(0, i);
		for (let n = 2; n <= names.length; n++) for (let i = 0; i < 600; i++) one(i % n, i);
		if (site === added) {
			// A deoptimization of the site's code, and the same again.
			try { site(kinds[names[0]], "x") } catch (e) {}
			for (let i = 0; i < 600; i++) one(i % names.length, i);
		}
		return seen.map(s => [...s].join('|')).join(', ');
	}
	// two is a class whose super() constructs with a derived class and a
	// base one by turns, which.
	const parents = [(() => { PARENT class K extends P { constructor(x) { super(x); WORK this.d = 1 } }; return K })(), kinds.base];
	class Two extends parents[0] { constructor(x) { const r = super(x); this.same = r === this; this.z = x } }
	function supers(first) {
		const seen = [new Set(), new Set()];
		const one = (k, x) => {
			Object.setPrototypeOf(Two, parents[k]);
			let s;
			try { const o = new Two(x); s = show(o, Two, x) + ' ' + o.same } catch (e) { s = e.name }
			seen[k].add(s);
		};
		for (let i = 0; i < 600; i++) one(first, i);
		for (let i = 0; i < 1200; i++) one(i & 1, i);
		return seen.map(s => [...s].join('|')).join(', ');
	}
	`

// mixedNewGives is what a construction with each of mixedNewSetup's kinds
// gives, and, where it differs, what it leaves in last.
var mixedNewGives = map[string][2]string{
	"base":             {"K xcbay", "K xcbay"},
	"plain":            {"K xcbay", "K xcbay"},
	"object":           {"- own", "K xcbay"},
	"primitive":        {"K xcbay", "K xcbay"},
	"undef":            {"K xcbay", "K xcbay"},
	"derived":          {"K xcbay", "K xcbay"},
	"derivedUndef":     {"K xcbay", "K xcbay"},
	"derivedObject":    {"- own", "K xcbay"},
	"derivedPrimitive": {"TypeError", "TypeError"},
	"derivedDefault":   {"K xcbay", "K xcbay"},
}

// mixedNewOrders are the constructors a site meets, in order.
var mixedNewOrders = [][]string{
	{"derived", "base"},
	{"base", "derived"},
	{"derived", "plain"},
	{"derived", "object"},
	{"derived", "primitive"},
	{"derived", "undef"},
	{"derivedUndef", "base"},
	{"derivedObject", "base"},
	{"derivedPrimitive", "base"},
	{"base", "derivedPrimitive"},
	{"derivedDefault", "base"},
	{"base", "derivedDefault"},
	{"derived", "derivedUndef", "base"},
	{"derived", "base", "derivedUndef"},
	{"base", "derived", "object"},
	{"derived", "primitive", "derivedPrimitive", "undef"},
	{"derived", "derivedUndef", "derivedObject", "base"},
	{"object", "primitive", "derived", "derivedDefault"},
	// More than the functions a site constructs natively.
	{"derived", "base", "undef", "derivedUndef", "primitive", "plain"},
}

// A construction gives the object, whichever of the constructors its site
// has met runs: a base one's result, if not an object, is its receiver, a
// derived one's its own. The code asked the first it had met alone, and a
// site that met a derived class first gave a base class's undefined; so
// did a super() whose class came to extend another.
func TestJITMixedConstructors(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	stress := map[string]jitStressConfig{
		"tiers":      {},
		"threshold":  {threshold: true},
		"budget":     {threshold: true, budget: 3, deopt: 7},
		"background": {threshold: true, budget: 3, deopt: 7, background: true, checks: 3},
	}
	if builtWithCheckptr() {
		// Its code is never left part way: its paths are among budget's.
		delete(stress, "threshold")
	}
	for name, sc := range stress {
		for i, marking := range append(jitMarkingModes(), true) {
			work, which := mixedNewCalled, map[bool]string{false: "/idle", true: "/marking"}[marking]
			if i == len(jitMarkingModes()) {
				work, which = mixedNewInlined, "/inlined"
			}
			t.Run(name+which, func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				for _, order := range mixedNewOrders {
					for k, site := range []string{"construct", "added", "dropped"} {
						want := make([]string, len(order))
						for i, kind := range order {
							want[i] = mixedNewGives[kind][k/2]
						}
						r := mixedNewRuntime(t, sc, work)
						for range 2 {
							mixedNewIs(t, r, fmt.Sprintf("run(%s, '%s')", site, strings.Join(order, "', '")), strings.Join(want, ", "))
						}
						r.Close()
						r.ReleaseClosed()
					}
				}
				for _, first := range []string{"0", "1"} {
					r := mixedNewRuntime(t, sc, work)
					for range 2 {
						mixedNewIs(t, r, "supers("+first+")", "K xcbaydsamez true, K xcbaysamez true")
					}
					r.Close()
					r.ReleaseClosed()
				}
			})
		}
	}
}

func mixedNewRuntime(t *testing.T, sc jitStressConfig, work string) *Runtime {
	t.Helper()
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	if r.jitStress = sc; sc.threshold {
		r.jitCallThreshold, r.jitICThreshold = 1, 1
	}
	if _, err := r.Run(compileForTest(t, mixedNewSetup(work))); err != nil {
		t.Fatal(err)
	}
	return r
}

func mixedNewIs(t *testing.T, r *Runtime, src, want string) {
	t.Helper()
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	if got := r.strGo(v.String()); got != want {
		t.Errorf("%s:\ngot  %s\nwant %s", src, got, want)
	}
}

// The site TestJITMixedConstructors is about: one whose code constructs
// natively with a derived class, which it met first, and with a base one,
// neither inlined.
func TestJITMixedConstructorsNative(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, mixedNewSetup(mixedNewCalled))); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		mixedNewIs(t, r, "run(construct, 'derived', 'base')", "K xcbay, K xcbay")
	}
	e := jitCodeForTest(r, "construct")
	if e == nil {
		t.Fatal("construct has no code")
	}
	var kinds []bytecode.FuncKind
	for i := range e.nativeCalls {
		if cl := e.nativeCalls[i].closure(); cl != nil {
			kinds = append(kinds, cl.fn.Kind)
		}
	}
	if len(kinds) != 2 || kinds[0] != bytecode.KindDerivedConstructor || kinds[1] == bytecode.KindDerivedConstructor {
		t.Errorf("construct constructs natively with functions of kinds %v, want a derived constructor and a base one", kinds)
	}
}
