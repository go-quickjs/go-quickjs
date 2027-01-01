package quickjs_test

import (
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
)

var (
	//go:embed testdata/promise_combinators.js
	promiseCombinatorsJS string
	//go:embed testdata/promise_combinators.txt
	promiseCombinatorsNode string // its lines may end as a checkout on Windows ends them
)

// TestPromiseCombinatorsMatchNode holds what a script can see of the combinators to
// Node's answers: with the realm's own Promise, which makes none of the functions and
// promises that nobody is given (plainThen), as with a subclass, a thenable, an element
// with a then or a constructor of its own, and a then, a resolve or a species that a
// script has replaced, which are given every function, the same one each time where the
// standard says so.
func TestPromiseCombinatorsMatchNode(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string][]quickjs.Option{"plain": nil, "quirks": {quickjs.WithNodeQuirks()}, "jit": {quickjs.WithJIT()}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New(opts...)
			defer rt.Close()
			for range 3 { // in a realm put back as it was
				if _, err := rt.Eval("{" + promiseCombinatorsJS + "}"); err != nil {
					t.Fatal(err)
				}
				v, err := rt.Eval("result")
				if err != nil {
					t.Fatal(err)
				}
				got, want := strings.Split(v.String(), "\n"), strings.Split(strings.ReplaceAll(promiseCombinatorsNode, "\r\n", "\n"), "\n")
				for i := range max(len(got), len(want)) {
					var g, w string
					if i < len(got) {
						g = got[i]
					}
					if i < len(want) {
						w = want[i]
					}
					if g != w {
						t.Errorf("%q, want %q", g, w)
					}
				}
			}
		})
	}
}

// TestPromiseCombinatorsReportOnce: a combinator's answer that nobody takes is reported,
// and the promises it makes nothing of are not.
func TestPromiseCombinatorsReportOnce(t *testing.T) {
	t.Parallel()
	for src, want := range map[string]string{
		`Promise.all([Promise.reject(1), 2])`:                       "[1]",
		`Promise.any([Promise.reject(3)])`:                          "[AggregateError: all promises were rejected]",
		`Promise.race([Promise.reject(4), Promise.reject(5)])`:      "[4]",
		`Promise.allSettled([Promise.reject(6)])`:                   "[]",
		`Promise.reject(7)`:                                         "[7]",
		`Promise.resolve({ then() { throw 8 } })`:                   "[8]",
		`Promise.all([Promise.reject(9)]).catch(() => 0)`:           "[]",
		`class P extends Promise {} P.all([Promise.reject(10), 1])`: "[10]",
		`class P extends Promise {} P.race([P.reject(11)])`:         "[11]",
		`Promise.try(() => { throw 12 })`:                           "[12]",
	} {
		rt := quickjs.New()
		var got []string
		rt.OnUnhandledRejection(func(v quickjs.Value) { got = append(got, v.String()) })
		if _, err := rt.Eval(src); err != nil {
			t.Fatal(err)
		}
		if g := fmt.Sprint(got); g != want {
			t.Errorf("%s: reported %s, want %s", src, g, want)
		}
		rt.Close()
	}
}

// TestPromiseCombinatorsAcrossRealms: a realm's combinator over another's promises, and
// one called on another realm's Promise, go by the constructor they were given. What an
// element is resolved to is of that one, and a then replaced in either realm is called
// for the promises of its own.
func TestPromiseCombinatorsAcrossRealms(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	other, err := rt.NewRealm()
	if err != nil {
		t.Fatal(err)
	}
	b, err := other.Eval(`({ Promise, make: v => Promise.resolve(v), fail: v => Promise.reject(v), log: [], then: Promise.prototype.then,
		loud(on) { const { then, log } = this; Promise.prototype.then = on ? function (f, r) { log.push("then of b"); return then.call(this, f, r) } : then } })`)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Set("b", b); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`var out = [];
		const show = v => Array.isArray(v) ? "[" + v.map(show) + "]" : v && v.status ? v.status + ":" + (v.value ?? v.reason) : v instanceof AggregateError || v instanceof Error ? v.name : v && v.errors ? "foreign " + v.name : String(v);
		(async () => {
			for (const kind of ["all", "allSettled", "race", "any"]) for (const loud of [false, true]) {
				b.loud(loud);
				for (const [name, C] of [["A", Promise], ["B", b.Promise]]) {
					b.log.length = 0;
					const p = C[kind]([b.make(1), 2, Promise.resolve(3)]), q = C[kind]([b.fail(4), Promise.reject(5)]);
					const mixed = Promise[kind].call(C, [b.make(6), 7]), other = b.Promise[kind].call(C, [b.make(8), 9]);
					const calls = b.log.length;
					const made = [p, q, mixed, other].map(p => p instanceof C && Object.getPrototypeOf(p) === C.prototype);
					const said = [];
					for (const x of [p, q, mixed, other]) said.push(await x.then(show, e => "no " + show(e)));
					out.push([kind, loud ? "loud" : "", name, made.every(x => x), calls].join(" ") + " " + said.join(" "));
				}
				b.loud(false);
			}
		})()`); err != nil {
		t.Fatal(err)
	}
	v, err := rt.Eval(`out.join("\n")`)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := v.String(), promiseRealmsNode; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// promiseRealmsNode is what Node 26 answers for TestPromiseCombinatorsAcrossRealms, with
// b another context's.
const promiseRealmsNode = `all  A true 0 [1,2,3] no 5 [6,7] [8,9]
all  B true 0 [1,2,3] no 4 [6,7] [8,9]
all loud A true 0 [1,2,3] no 5 [6,7] [8,9]
all loud B true 9 [1,2,3] no 4 [6,7] [8,9]
allSettled  A true 0 [fulfilled:1,fulfilled:2,fulfilled:3] [rejected:4,rejected:5] [fulfilled:6,fulfilled:7] [fulfilled:8,fulfilled:9]
allSettled  B true 0 [fulfilled:1,fulfilled:2,fulfilled:3] [rejected:4,rejected:5] [fulfilled:6,fulfilled:7] [fulfilled:8,fulfilled:9]
allSettled loud A true 0 [fulfilled:1,fulfilled:2,fulfilled:3] [rejected:4,rejected:5] [fulfilled:6,fulfilled:7] [fulfilled:8,fulfilled:9]
allSettled loud B true 9 [fulfilled:1,fulfilled:2,fulfilled:3] [rejected:4,rejected:5] [fulfilled:6,fulfilled:7] [fulfilled:8,fulfilled:9]
race  A true 0 2 no 5 7 9
race  B true 0 1 no 4 6 8
race loud A true 0 2 no 5 7 9
race loud B true 9 1 no 4 6 8
any  A true 0 2 no AggregateError 7 9
any  B true 0 1 no foreign AggregateError 6 8
any loud A true 0 2 no AggregateError 7 9
any loud B true 9 1 no foreign AggregateError 6 8`

// TestPromiseCombinatorsFitAMemoryLimit: 25,000 plain values settle within 9 MB, with
// all of their jobs waiting at once, as 200,000 do within 64.
func TestPromiseCombinatorsFitAMemoryLimit(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"all", "allSettled", "any", "race"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New(quickjs.WithMemoryLimit(9 << 20))
			defer rt.Close()
			apitest.CollectSeldom(rt, 1000)
			if _, err := rt.Eval(`var said = "", a = new Array(25000).fill(1);
				Promise.` + kind + `(a).then(() => { said = "resolved" }, () => { said = "rejected" }); 0`); err != nil {
				t.Fatal(err)
			}
			if v, _ := rt.Get("said"); v.String() != "resolved" {
				t.Errorf("it says %q", v.String())
			}
		})
	}
}

// TestPromiseCombinatorsUnderAMemoryLimit: an element that asks for no function of its
// own still counts, so that a long array ends the call at the limit, and the script with
// it: no promise takes the error.
func TestPromiseCombinatorsUnderAMemoryLimit(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"all", "allSettled", "any", "race"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New(quickjs.WithMemoryLimit(32 << 20))
			defer rt.Close()
			apitest.CollectSeldom(rt, 1000)
			_, err := rt.Eval(`var said = "", a = new Array(1e6).fill(1);
				Promise.` + kind + `(a).then(() => { said = "resolved" }, () => { said = "rejected" }); said = "went on"`)
			if !errors.Is(err, quickjs.ErrMemoryLimit) {
				t.Errorf("ended with %v, want %v", err, quickjs.ErrMemoryLimit)
			}
			if v, _ := rt.Get("said"); v.String() != "" {
				t.Errorf("the script %s", v.String())
			}
		})
	}
}
