package quickjs_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// newStressed is a runtime that collects at every safepoint and overwrites
// what is dead, so that what a host has and no root keeps is gone at once.
// churn(n) reaches safepoints, and gogc() has Go's collector find the cells
// the host has dropped, whose roots the next collection gives back.
func newStressed(t *testing.T, opts ...quickjs.Option) *quickjs.Runtime {
	t.Helper()
	r := quickjs.New(opts...)
	t.Cleanup(func() { r.Close() })
	apitest.Heap(r).SetChecks(heap.Checks{Stress: heap.StressMajor, Poison: true})
	if err := r.Set("gogc", goCollects); err != nil {
		t.Fatal(err)
	}
	mustEval(t, r, `function churn(n) { let a; for (let i = 0; i < (n || 5); i++) a = [{ i }, 's' + i]; return a.length }`)
	return r
}

// goCollects has Go's collector run, and the clean-ups of what it found.
func goCollects() {
	for range 2 {
		runtime.GC()
		time.Sleep(2 * time.Millisecond)
	}
}

// TestHeapPromiseOutlivesSettling hands a promise to script long after the
// host settled it: its root is the host's Promise's, not the settling's.
func TestHeapPromiseOutlivesSettling(t *testing.T) {
	// Serial: collects Go's memory.
	r := newStressed(t)
	p := r.NewPromise()
	if err := p.Resolve(map[string]any{"k": 41}); err != nil {
		t.Fatal(err)
	}
	mustEval(t, r, "churn()")
	if err := r.Set("p", p.Value()); err != nil {
		t.Fatal(err)
	}
	mustEval(t, r, "churn(); var got; p.then(v => { churn(); got = v.k + (p instanceof Promise) })")
	if got := mustEval(t, r, "got").String(); got != "42" {
		t.Errorf("the promise gave %s, want 42", got)
	}
}

// TestHeapAwaitKeepsThePromise awaits what nothing but Await has: a promise
// of the script's, whose Value the caller drops, and the one Await makes for
// a thenable, over jobs that collect.
func TestHeapAwaitKeepsThePromise(t *testing.T) {
	// Serial: collects Go's memory.
	const steps = `let n = 0; (function step() { churn(); gogc(); if (++n < 5) Promise.resolve().then(step); else done() })()`
	for name, src := range map[string]string{
		"promise":  `(() => { let done; const p = new Promise(f => { done = () => f(0) }); const q = p.then(() => ({ ok: 1 })); setLater(() => {` + steps + `}); return q })()`,
		"thenable": `({ then(f) { const done = () => f({ ok: 1 }); ` + steps + ` } })`,
	} {
		t.Run(name, func(t *testing.T) {
			// Serial: collects Go's memory.
			r := newStressed(t)
			if err := r.Set("setLater", func(f quickjs.Value) {
				w := r.StartAsyncWork()
				w.Complete(func(error) { f.Call() })
			}); err != nil {
				t.Fatal(err)
			}
			v, err := mustEval(t, r, src).Await(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := v.Get("ok"); err != nil || ok.Int() != 1 {
				t.Errorf("got %v, %v", ok, err)
			}
		})
	}
}

// TestHeapAsyncWorkKeepsItsContext runs a result in the context its work was
// started in, which nothing else has kept.
func TestHeapAsyncWorkKeepsItsContext(t *testing.T) {
	// Serial: collects Go's memory.
	r := newStressed(t)
	prev := r.SetAsyncContext(mustEval(t, r, "({ id: 7 })"))
	w := r.StartAsyncWork()
	r.SetAsyncContext(prev)
	goCollects()
	mustEval(t, r, "churn()")
	var got string
	w.Complete(func(error) {
		id, err := r.AsyncContext().Get("id")
		got = fmt.Sprint(id, err)
	})
	if err := r.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if want := "7 <nil>"; got != want {
		t.Errorf("the context's id is %q, want %q", got, want)
	}
}

// TestHeapEvalGivesTheContextBack has a script's run, which is given a
// context of its own meanwhile, give back the one before.
func TestHeapEvalGivesTheContextBack(t *testing.T) {
	// Serial: collects Go's memory.
	r := newStressed(t)
	if err := r.Set("setContext", func(v quickjs.Value) { r.SetAsyncContext(v) }); err != nil {
		t.Fatal(err)
	}
	r.SetAsyncContext(mustEval(t, r, "({ id: 7 })"))
	mustEval(t, r, "setContext({ id: 8 }); gogc(); churn()")
	id, err := r.AsyncContext().Get("id")
	if err != nil || id.Int() != 7 {
		t.Errorf("the context's id is %v, %v, want 7", id, err)
	}
}

// TestHeapRealmOutlivesItsLastCall evaluates in a realm the host has no other
// use of: it lives until the call returns.
func TestHeapRealmOutlivesItsLastCall(t *testing.T) {
	// Serial: collects Go's memory.
	r := newStressed(t)
	for name, eval := range map[string]func(*quickjs.Realm, string) (quickjs.Value, error){
		"Eval": (*quickjs.Realm).Eval,
		"RunProgram": func(re *quickjs.Realm, src string) (quickjs.Value, error) {
			p, err := r.Compile("p.js", src)
			if err != nil {
				return quickjs.Value{}, err
			}
			return re.RunProgram(p)
		},
	} {
		re, err := r.NewRealm()
		if err != nil {
			t.Fatal(err)
		}
		if err := re.Set("gogc", goCollects); err != nil {
			t.Fatal(err)
		}
		goCollects()
		v, err := eval(re, `var o = { k: 41 }; gogc(); for (let i = 0; i < 5; i++) [i];
			globalThis.z = o; Object.keys(z).length + z.k + [1, 2].map(x => x).length`)
		if err != nil || v.Int() != 44 {
			t.Errorf("%s: %v, %v, want 44", name, v, err)
		}
	}
}

// TestRealmMethodsKeepRealm reads realm.go: a method that uses the engine's
// realm keeps the Realm whose root the realm lives by. Go's collector may
// find a receiver dead before its method is done, wherever that is, which no
// run can be relied on to show.
func TestRealmMethodsKeepRealm(t *testing.T) {
	t.Parallel()
	f, err := parser.ParseFile(token.NewFileSet(), "realm.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	uses := 0
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv == nil {
			continue
		}
		star, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
		if !ok || star.X.(*ast.Ident).Name != "Realm" {
			continue
		}
		var realm, keeps bool
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				realm = realm || n.Sel.Name == "realm"
			case *ast.DeferStmt:
				s, ok := n.Call.Fun.(*ast.SelectorExpr)
				keeps = keeps || ok && s.Sel.Name == "KeepAlive"
			}
			return true
		})
		if realm {
			uses++
			if !keeps {
				t.Errorf("%s uses the engine's realm and does not defer runtime.KeepAlive(re)", fn.Name.Name)
			}
		}
	}
	if uses < 4 {
		t.Errorf("%d methods use the engine's realm, want the 4 there are or more", uses)
	}
}

// TestHeapReleasedValue asks a value that was released, and a copy of it, for
// what they named: they answer as a closed runtime's do.
func TestHeapReleasedValue(t *testing.T) {
	t.Parallel()
	r := newStressed(t)
	for _, src := range []string{"({ a: { b: 1 } })", "[1, 2]", "(x => x)", "'a string' + churn()", "10n ** 40n", "Symbol('s')"} {
		v := mustEval(t, r, src)
		kind, copied := v.Kind(), v
		if v.IsObject() {
			kind = quickjs.KindObject // of an array and a function no more is known
		}
		v.Release()
		mustEval(t, r, "churn()")
		if got := copied.Kind(); got != kind {
			t.Errorf("%s: a released value is a %v, was a %v", src, got, kind)
		}
		_ = copied.String()
		if _, err := copied.Get("a"); !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("%s: Get: %v, want ErrClosed", src, err)
		}
		if _, err := copied.Call(); !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("%s: Call: %v, want ErrClosed", src, err)
		}
		if err := r.Set("x", copied); !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("%s: Set: %v, want ErrClosed", src, err)
		}
		if _, err := r.Serialize(copied, nil); !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("%s: Serialize: %v, want ErrClosed", src, err)
		}
		if err := r.SetModuleValues("released-mod", map[string]quickjs.Value{"v": copied}); !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("%s: SetModuleValues: %v, want ErrClosed", src, err)
		}
		if _, err := r.NewRealm(quickjs.WithSandbox(copied)); !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("%s: NewRealm(WithSandbox): %v, want ErrClosed", src, err)
		}
		if err := r.Throw(copied); !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("%s: Throw: %v, want ErrClosed", src, err)
		}
		if err := r.DetachArrayBuffer(copied); !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("%s: DetachArrayBuffer: %v, want ErrClosed", src, err)
		}
	}
}

// TestHeapReleasedValueNoAlias verifies that released values and their copies
// are rejected before side effects (module publishing, buffer detachment,
// transfer lists), cannot recover unrelated fresh objects through
// SetAsyncContext, and are rejected by CloneCodec.Revive and rethrowing a
// released *Error.
func TestHeapReleasedValueNoAlias(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()

	// Failed SetModuleValues with a released value must not publish the module.
	rel := mustEval(t, r, "({ a: 1 })")
	relCopy := rel
	rel.Release()
	if err := r.SetModuleValues("never-published", map[string]quickjs.Value{"v": relCopy}); !errors.Is(err, quickjs.ErrClosed) {
		t.Fatalf("SetModuleValues: %v, want ErrClosed", err)
	}
	if _, err := r.EvalModule("/check", `import { v } from "never-published"; v`); err == nil {
		t.Fatal("failed SetModuleValues published module")
	}

	// Failed Serialize with a released value in Transfer must not detach a sibling buffer.
	buf := mustEval(t, r, "var ab = new ArrayBuffer(16); ab")
	if _, err := r.Serialize(buf, &quickjs.CloneOptions{Transfer: []quickjs.Value{buf, relCopy}}); !errors.Is(err, quickjs.ErrClosed) {
		t.Fatalf("Serialize transfer: %v, want ErrClosed", err)
	}
	if got := mustEval(t, r, "ab.byteLength").Float(); got != 16 {
		t.Fatalf("sibling ArrayBuffer detached on failed Serialize: byteLength=%v", got)
	}

	// Released ArrayBuffer passed to DetachArrayBuffer must not detach.
	ab2 := mustEval(t, r, "var ab2 = new ArrayBuffer(8); ab2")
	ab2Copy := ab2
	ab2.Release()
	if err := r.DetachArrayBuffer(ab2Copy); !errors.Is(err, quickjs.ErrClosed) {
		t.Fatalf("DetachArrayBuffer: %v, want ErrClosed", err)
	}
	if got := mustEval(t, r, "ab2.byteLength").Float(); got != 8 {
		t.Fatalf("released ArrayBuffer detached: byteLength=%v", got)
	}

	// CloneCodec.Revive returning a released value must fail with ErrClosed.
	branded := mustEval(t, r, "({})")
	if !branded.SetCloneBrand(1) {
		t.Fatal("SetCloneBrand failed")
	}
	s, err := r.Serialize(branded, &quickjs.CloneOptions{
		Codec: &quickjs.CloneCodec{
			Serialize: func(v quickjs.Value) (any, bool, error) { return "tok", true, nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var revived bool
	if _, err := r.Deserialize(s, &quickjs.CloneCodec{
		Revive: func(token any) (quickjs.Value, error) {
			revived = true
			return relCopy, nil
		},
	}); !errors.Is(err, quickjs.ErrClosed) || !revived {
		t.Fatalf("Deserialize Revive released: revived=%v err=%v, want true/ErrClosed", revived, err)
	}

	// Rethrowing a released *Error must not expose its released object.
	_, thrownErr := r.Eval(`throw { tag: "orig" }`)
	var jsErr *quickjs.Error
	if !errors.As(thrownErr, &jsErr) {
		t.Fatalf("expected *quickjs.Error, got %T", thrownErr)
	}
	jsErr.Value().Release()
	if err := r.Set("rethrow", func() error { return thrownErr }); err != nil {
		t.Fatal(err)
	}
	if got := mustEval(t, r, `try { rethrow(); "none" } catch (e) { String(e.tag) }`).String(); got != "undefined" {
		t.Fatalf("rethrown released *Error exposed tag=%q", got)
	}

	// SetAsyncContext reuse check across GC and fresh object allocation.
	old, fresh := make([]quickjs.Value, 3000), make([]quickjs.Value, 3000)
	for i := range old {
		old[i] = r.NewObject()
		old[i].Release()
	}
	r.GC()
	for i := range fresh {
		fresh[i] = r.NewObject()
		if err := fresh[i].Set("new", i); err != nil {
			t.Fatal(err)
		}
	}
	for i, v := range old {
		r.SetAsyncContext(v)
		w := r.AsyncContext()
		if !w.IsUndefined() {
			t.Fatalf("old[%d]: AsyncContext returned %v, want undefined", i, w.Kind())
		}
	}
}

// TestHeapAwaitGetterClosesRuntime verifies that awaiting a thenable whose
// then getter calls Runtime.Close returns ErrClosed and releases the heap
// exactly once, while ordinary thenables and throwing getters still behave as
// expected.
func TestHeapAwaitGetterClosesRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Thenable whose getter closes the runtime.
	r := quickjs.New()
	vmRT := hostaccess.VM(r)
	if err := r.Set("stop", func() { _ = r.Close() }); err != nil {
		t.Fatal(err)
	}
	v := mustEval(t, r, "({ get then() { stop(); } })")
	if _, err := v.Await(ctx); !errors.Is(err, quickjs.ErrClosed) {
		t.Fatalf("Await after Close: got %v, want ErrClosed", err)
	}
	if n := vmRT.HeapUnmapCount(); n != 1 {
		t.Fatalf("HeapUnmapCount = %d, want 1", n)
	}

	// Ordinary thenable and throwing getter.
	r2 := quickjs.New()
	defer r2.Close()
	okThen := mustEval(t, r2, "({ then(res) { res(7); } })")
	got, err := okThen.Await(ctx)
	if err != nil || got.Float() != 7 {
		t.Fatalf("ordinary thenable: got %v, %v; want 7, nil", got, err)
	}
	badThen := mustEval(t, r2, `({ get then() { throw new TypeError("boom"); } })`)
	if _, err := badThen.Await(ctx); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("throwing then getter: got %v, want TypeError boom", err)
	}
}

// TestHeapModuleErrorKept imports a module that failed to link again and
// again: it throws the error it failed with, which the module alone has.
func TestHeapModuleErrorKept(t *testing.T) {
	t.Parallel()
	r := newStressed(t)
	r.SetModuleLoader(func(specifier, referrer string) (string, string, error) {
		if specifier == "dep" {
			return "export let a = 1", specifier, nil
		}
		return "import { nope } from 'dep'", specifier, nil
	})
	mustEval(t, r, "var got = []")
	for range 3 {
		mustEval(t, r, `import('bad').catch(e => { churn(); got.push(e.name + e.message.includes('nope')); e = null })`)
		mustEval(t, r, "churn()")
	}
	if got, want := mustEval(t, r, "got.join()").String(), "SyntaxErrortrue,SyntaxErrortrue,SyntaxErrortrue"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// TestHeapUnhandledRejections reports rejections one after another, to a
// host that collects at each: those still to report are kept.
func TestHeapUnhandledRejections(t *testing.T) {
	t.Parallel()
	r := newStressed(t)
	var got []string
	r.OnUnhandledPromiseRejection(func(reason, _ quickjs.Value) {
		mustEval(t, r, "churn()")
		m, err := reason.Get("m")
		got = append(got, fmt.Sprint(m, err))
	})
	mustEval(t, r, "for (let i = 0; i < 4; i++) Promise.reject({ m: 'r' + i }); churn()")
	if got, want := fmt.Sprint(got), "[r0 <nil> r1 <nil> r2 <nil> r3 <nil>]"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// TestHostLoopsCollect: a host that sets, reads and makes values, and calls
// no script, has the runtime collect what it drops as one that does. It came
// to no safepoint, and the heap grew by all it ever made, whatever the limit.
func TestHostLoopsCollect(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 100_000)
	for _, tc := range []struct {
		name string
		n    int
		do   func(r *quickjs.Runtime, i int) error
	}{
		{"set strings", 5_000, func(r *quickjs.Runtime, i int) error { return r.Set("k"+strconv.Itoa(i%10), long) }},
		{"set objects", 100_000, func(r *quickjs.Runtime, i int) error {
			return r.Set("k"+strconv.Itoa(i%10), map[string]any{"a": i, "b": []any{i, "s"}})
		}},
		{"get a property made anew", 6_000, func(r *quickjs.Runtime, i int) error {
			_, err := r.Get("long")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := quickjs.New(quickjs.WithMemoryLimit(32 << 20))
			defer r.Close()
			if _, err := r.Eval(`Object.defineProperty(globalThis, "long", {get: () => "y".repeat(100000) + Math.random()}); 0`); err != nil {
				t.Fatal(err)
			}
			h := apitest.Heap(r)
			most := uint64(0)
			for i := range tc.n {
				if err := tc.do(r, i); err != nil {
					t.Fatalf("%d: %v", i, err)
				}
				most = max(most, h.MemoryStats().CommittedHeapBytes)
			}
			// The values the host was given go once Go's collector has
			// found them dropped, which it is asked to look for: 100 MB on
			// one CPU, 500 with no collection as a call ends.
			if most > 256<<20 {
				t.Errorf("the heap grew to %d MB, of a megabyte that is alive", most>>20)
			}
		})
	}
}

// TestHostKeepsTheKeysItReads: an object converted for Go has a getter that
// deletes the properties after it, and collects: what is left of their names
// is the list the conversion goes by, and a name that died has another's
// number. The deleted ones are read as undefined.
func TestHostKeepsTheKeysItReads(t *testing.T) {
	t.Parallel()
	const src = `
		var pad, n = 0;
		const object = () => {
			const at = n++, o = {get first() {
				for (let i = 0; i < 2000; i++) delete o["key" + at + "_" + i];
				for (let i = 0; i < 3000; i++) { const p = {}; p["other" + n++] = i; pad = p }
				return "first";
			}};
			for (let i = 0; i < 2000; i++) o["key" + at + "_" + i] = "deleted";
			return o;
		};`
	r := quickjs.New()
	defer r.Close()
	bad, calls := 0, 0
	check := func(m map[string]any) {
		calls++
		if len(m) != 2001 {
			bad++
		}
		for k, v := range m {
			if k == "first" && v != "first" || k != "first" && (v != nil || !strings.HasPrefix(k, "key")) {
				bad++
			}
		}
	}
	if err := r.Set("typed", check); err != nil {
		t.Fatal(err)
	}
	if err := r.Set("natural", func(v any) { check(v.(map[string]any)) }); err != nil {
		t.Fatal(err)
	}
	apitest.Heap(r).SetChecks(heap.Checks{Stress: heap.StressMajor, Every: 500, Poison: true})
	if _, err := r.Eval(src + `for (let i = 0; i < 2; i++) { typed(object()); natural(object()) }`); err != nil {
		t.Fatal(err)
	}
	if bad != 0 || calls != 4 {
		t.Errorf("%d keys or values are another's, in %d calls", bad, calls)
	}
}

// TestFetchKeepsItsFailure: the exception a module graph's fetch has failed
// with is the fetch's alone while the loader is called for the next module,
// where a loader may run script.
func TestFetchKeepsItsFailure(t *testing.T) {
	t.Parallel()
	for _, thrown := range []bool{false, true} {
		for _, imported := range []bool{false, true} {
			t.Run(fmt.Sprintf("thrown=%v/import=%v", thrown, imported), func(t *testing.T) {
				t.Parallel()
				r := newStressed(t, quickjs.WithModuleFetchLimit(1))
				calls := 0
				r.SetAsyncModuleLoader(func(_ context.Context, req quickjs.ModuleRequest, done func(quickjs.LoadedModule, error)) {
					calls++
					switch req.Specifier {
					case "./bad":
						var err error = errors.New("no such module")
						if thrown {
							err = r.ThrowTypeError("no such module")
						}
						go done(quickjs.LoadedModule{}, err)
					case "./next":
						if _, err := r.Eval(`gogc(); var pad = []; for (let i = 0; i < 500; i++) pad.push(new Error("another" + i)); gogc()`); err != nil {
							t.Error(err)
						}
						done(quickjs.LoadedModule{Source: "", Resolved: "/next"}, nil)
					default:
						done(quickjs.LoadedModule{Source: `import "./bad"; import "./next"`, Resolved: req.Specifier}, nil)
					}
				})
				var got string
				if imported {
					p, err := r.Eval(`import("/main").then(() => "loaded", e => e.name + ": " + e.message)`)
					if err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
					defer cancel()
					v, err := p.Await(ctx)
					if err != nil {
						t.Fatal(err)
					}
					got = v.String()
				} else {
					_, err := r.EvalModule("/main", `import "./bad"; import "./next"`)
					if err == nil {
						t.Fatal("loaded")
					}
					got = err.Error()
				}
				want := `TypeError: cannot resolve "./bad": no such module`
				if thrown {
					want = "TypeError: no such module"
				}
				if !strings.HasPrefix(got, want) || calls < 2 {
					t.Errorf("%q in %d calls, want %q", got, calls, want)
				}
			})
		}
	}
}

// TestHeapHostPromiseSecondSettlement verifies that once a host Promise has
// been settled through Resolve, Reject, or RejectError, subsequent calls do
// nothing—even after GC reclaims and reuses the original resolver slots—and
// that a thenable whose getter re-enters settlement leaves the first result
// intact.
func TestHeapHostPromiseSecondSettlement(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	ctx := context.Background()

	// Bulk reuse check across repeated settlement and GC reuse.
	var first, second []*quickjs.Promise
	for range 1000 {
		p := r.NewPromise()
		if err := p.Resolve(42); err != nil {
			t.Fatal(err)
		}
		first = append(first, p)
	}
	r.GC()
	for range 1000 {
		second = append(second, r.NewPromise())
	}
	for i, p := range first {
		if err := p.Resolve(1000 + i); err != nil {
			t.Fatal(err)
		}
		if err := p.Reject(2000 + i); err != nil {
			t.Fatal(err)
		}
		p.RejectError(errors.New("late"))
	}
	for i, p := range second {
		if v, err := p.Value().Await(ctx); !errors.Is(err, quickjs.ErrNeverSettles) {
			t.Fatalf("second[%d] settled with %v, %v; want ErrNeverSettles", i, v, err)
		}
	}

	// Mixed orders and RejectError.
	p1 := r.NewPromise()
	if err := p1.Resolve("first"); err != nil {
		t.Fatal(err)
	}
	if err := p1.Resolve("second"); err != nil {
		t.Fatal(err)
	}
	if err := p1.Reject("nope"); err != nil {
		t.Fatal(err)
	}
	p1.RejectError(errors.New("nope"))
	if v, err := p1.Value().Await(ctx); err != nil || v.String() != "first" {
		t.Fatalf("p1 = %v, %v; want first, nil", v, err)
	}

	p2 := r.NewPromise()
	if err := p2.Reject("err1"); err != nil {
		t.Fatal(err)
	}
	if err := p2.Reject("err2"); err != nil {
		t.Fatal(err)
	}
	if err := p2.Resolve("ok"); err != nil {
		t.Fatal(err)
	}
	if _, err := p2.Value().Await(ctx); err == nil || !strings.Contains(err.Error(), "err1") {
		t.Fatalf("p2 err = %v, want err1", err)
	}

	// Thenable whose getter re-enters settlement while the first Resolve runs.
	p3 := r.NewPromise()
	if err := r.Set("reenter", func() {
		_ = p3.Resolve("inner-resolve")
		_ = p3.Reject("inner-reject")
		p3.RejectError(errors.New("inner-error"))
	}); err != nil {
		t.Fatal(err)
	}
	thenable := mustEval(t, r, `({ get then() { reenter(); return function(res) { res("outer"); }; } })`)
	if err := p3.Resolve(thenable); err != nil {
		t.Fatal(err)
	}
	if v, err := p3.Value().Await(ctx); err != nil || v.String() != "outer" {
		t.Fatalf("p3 = %v, %v; want outer, nil", v, err)
	}
}

// TestHeapFinalizationQueuedDuringCleanup verifies that cells queued by a GC
// triggered inside another cleanup callback stay traced in their registry
// until delivery starts, rather than being pruned by the first drain
// (finalizationData.prune).
func TestHeapFinalizationQueuedDuringCleanup(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	if err := r.Set("collect", r.GC); err != nil {
		t.Fatal(err)
	}
	mustEval(t, r, `
		var log = [], tgt = {}, fr = new FinalizationRegistry(x => {
			log.push(x.n);
			if (x.n === 1) { tgt = null; collect(); }
		});
		fr.register({}, { n: 1 });
		for (let i = 0; i < 1000; i++) fr.register(tgt, { n: 2 });
		0
	`)
	r.GC()
	if err := r.RunJobs(); err != nil {
		t.Fatalf("first RunJobs: %v", err)
	}
	r.GC()
	keep := make([]quickjs.Value, 3000)
	for i := range keep {
		keep[i] = r.NewObject()
		if err := keep[i].Set("n", 99); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.RunJobs(); err != nil {
		t.Fatalf("second RunJobs: %v", err)
	}
	if got := mustEval(t, r, "JSON.stringify([log.length, ...new Set(log)])").String(); got != "[1001,1,2]" {
		t.Fatalf("log = %s, want [1001,1,2]", got)
	}
	runtime.KeepAlive(keep)
}

// TestHeapFinalizationUnregisterQueuedToken verifies that a live unregister
// token remains able to cancel a cell whose target died and was queued for
// delivery, that shared tokens cancel all matching queued cells, that a dead
// token on a queued cell is cleared without suppressing delivery, and that a
// queued cell can be unregistered from inside another callback.
func TestHeapFinalizationUnregisterQueuedToken(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	if err := r.Set("collect", r.GC); err != nil {
		t.Fatal(err)
	}

	// Queued cells with a live token. They are held until the script that
	// unregisters them, at whose end they would be delivered: a collection may
	// be made anywhere (QJS_GC_STRESS).
	mustEval(t, r, `
		var log = [], token = {}, fr = new FinalizationRegistry(x => log.push(x)), held = [{}, {}];
		fr.register(held[0], 42, token);
		fr.register(held[1], 43, token);
		0
	`)
	if got := mustEval(t, r, "held = null; collect(); fr.unregister(token)").String(); got != "true" {
		t.Fatalf("first unregister = %s, want true", got)
	}
	if got := mustEval(t, r, "fr.unregister(token)").String(); got != "false" {
		t.Fatalf("second unregister = %s, want false", got)
	}
	if err := r.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if got := mustEval(t, r, "JSON.stringify(log)").String(); got != "[]" {
		t.Fatalf("log = %s, want []", got)
	}

	// Token that dies while its cell is queued still delivers the cleanup.
	mustEval(t, r, `
		var log2 = [], tok2 = {}, fr2 = new FinalizationRegistry(x => log2.push(x));
		fr2.register({}, 99, tok2);
		0
	`)
	r.GC()
	mustEval(t, r, "tok2 = null; 0")
	r.GC()
	if err := r.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if got := mustEval(t, r, "JSON.stringify(log2)").String(); got != "[99]" {
		t.Fatalf("log2 = %s, want [99]", got)
	}

	// Unregistering a newly queued cell from inside a first cleanup callback.
	mustEval(t, r, `
		var log3 = [], tgt3 = {}, tok3 = {}, cancelled = false;
		var fr3 = new FinalizationRegistry(x => {
			log3.push(x);
			if (x === 1) {
				tgt3 = null;
				collect();
				cancelled = fr3.unregister(tok3);
			}
		});
		fr3.register({}, 1);
		fr3.register(tgt3, 2, tok3);
		0
	`)
	r.GC()
	if err := r.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if err := r.RunJobs(); err != nil {
		t.Fatal(err)
	}
	if got := mustEval(t, r, "JSON.stringify([cancelled, log3])").String(); got != "[true,[1]]" {
		t.Fatalf("nested unregister = %s, want [true,[1]]", got)
	}
}

// scriptKey is a map's key whose text a script makes, as a host's method may.
type scriptKey struct {
	rt   *quickjs.Runtime
	name string
}

func (k scriptKey) String() string {
	v, err := k.rt.Eval(`churn(); "` + k.name + `"`)
	if err != nil {
		return err.Error()
	}
	return v.String()
}

// TestHeapResultsOfAFunctionAreKept has a Go function's results converted while the
// host's own code runs script between two of them: what is converted already is in
// a list of Go's, which no collection reads. There are many, since a word left on
// the goroutine's stack keeps one or two.
func TestHeapResultsOfAFunctionAreKept(t *testing.T) {
	t.Parallel()
	const n = 30
	type names = map[scriptKey]string
	one := func(rt *quickjs.Runtime, i int) names { return names{{rt, "k"}: fmt.Sprint("value ", i)} }
	var want []string
	for i := range n {
		want = append(want, fmt.Sprintf(`{"k":"value %d"}`, i))
	}
	for name, f := range map[string]func(rt *quickjs.Runtime) any{
		"a list": func(rt *quickjs.Runtime) any {
			return func() (l []names) {
				for i := range n {
					l = append(l, one(rt, i))
				}
				return l
			}
		},
		"several results": func(rt *quickjs.Runtime) any {
			in := make([]reflect.Type, n)
			for i := range in {
				in[i] = reflect.TypeFor[names]()
			}
			return reflect.MakeFunc(reflect.FuncOf(nil, in, false), func([]reflect.Value) (l []reflect.Value) {
				for i := range n {
					l = append(l, reflect.ValueOf(one(rt, i)))
				}
				return l
			}).Interface()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := newStressed(t)
			if err := rt.Set("f", f(rt)); err != nil {
				t.Fatal(err)
			}
			v, err := rt.Eval(`JSON.stringify(f())`)
			if err != nil {
				t.Fatal(err)
			}
			if w := "[" + strings.Join(want, ",") + "]"; v.String() != w {
				t.Fatalf("got %s, want %s", v, w)
			}
		})
	}
}

// TestSerializeCollects clones values whose getters drop them and have both
// collectors run: what a clone has met, and what it has still to go through, are its
// to keep. So is what the host transfers, while its codec runs a script for another.
func TestSerializeCollects(t *testing.T) {
	// Serial: collects Go's memory.
	const setup = `
		function drop() { churn(); gogc(); churn() }
		function get(v) { return { get a() { drop(); return v } } }`
	for _, c := range []struct{ name, src, show, want string }{
		{"objects", `(() => { const o = { x: { n: 1 }, get y() { delete this.x; drop(); return { n: 2 } }, z: [{ n: 3 }, get("s" + 1)] }; o.o = o; return o })()`,
			`[v.x.n, v.y.n, v.z[0].n, v.z[1].a, v.o === v].join()`, "1,2,3,s1,true"},
		{"a map", `(() => { const m = new Map([[{ k: 1 }, get("v" + 1)], [get("k" + 2), { v: 2 }], ["b" + 3, 10n ** 30n]]);
			const e = [...m]; Object.defineProperty(e[0][0], "k", { get() { m.clear(); e.length = 0; drop(); return 5 }, enumerable: true }); return m })()`,
			`[...v].map(([k, w]) => [k.k ?? k.a ?? k, w.a ?? w.v ?? w].join(":")).join()`, "5:v1,k2:2,b3:1000000000000000000000000000000"},
		{"an error", `(() => { const e = new TypeError("m" + 1, { cause: get("c" + 1) }); Object.defineProperty(e, "stack", { get() { drop(); return "st" + 2 } }); return e })()`,
			`[v instanceof TypeError, v.message, v.stack, v.cause.a].join()`, "true,m1,st2,c1"},
		{"buffers", `(() => { const b = new Uint8Array([1, 2, 3]); return [get(b), new DataView(b.buffer, 1), new Date(5), /x/g, Object("w" + 1), Object(2n ** 70n)] })()`,
			`[v[0].a.join("-"), v[1].getUint8(0), v[0].a.buffer === v[1].buffer, +v[2], v[3], v[4], v[5]].join()`, "1-2-3,2,true,5,/x/g,w1,1180591620717411303424"},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Serial: collects Go's memory.
			r := newStressed(t)
			mustEval(t, r, setup)
			v, err := r.Eval(c.src)
			if err != nil {
				t.Fatal(err)
			}
			s, err := r.Serialize(v, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := r.Deserialize(s, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Set("v", got); err != nil {
				t.Fatal(err)
			}
			if got := mustEval(t, r, c.show).String(); got != c.want {
				t.Errorf("the clone is %s, want %s", got, c.want)
			}
		})
	}
	t.Run("transferred", func(t *testing.T) {
		// Serial: collects Go's memory.
		r := newStressed(t)
		mustEval(t, r, setup)
		codec := &quickjs.CloneCodec{
			Transfer: func(quickjs.Value) (any, bool, error) {
				_, err := r.Eval(`drop()`)
				return "port", true, err
			},
			Revive: func(token any) (quickjs.Value, error) { return r.Eval(`"revived"`) },
		}
		send := func() (*quickjs.Serialized, error) {
			opts := &quickjs.CloneOptions{Codec: codec}
			made := make(chan struct{})
			go func() { // whose stack no collection reads: this one's would have the objects still
				defer close(made)
				for i := range 8 { // more than Go keeps on the stack
					v, err := r.Eval([]string{`({})`, `new Uint8Array([7, 8]).buffer`}[i%2])
					if err != nil {
						t.Error(err)
					}
					opts.Transfer = append(opts.Transfer, v)
				}
			}()
			<-made
			return r.Serialize(mustEval(t, r, `"nothing"`), opts)
		}
		s, err := send()
		if err != nil {
			t.Fatal(err)
		}
		if v, err := r.Deserialize(s, codec); err != nil || v.String() != "nothing" {
			t.Errorf("got %v, %v", v, err)
		}
	})
}

// TestSerializeLeavesNoGarbage: a getter that a clone runs may be a program, whose
// garbage goes as it does anywhere. It had stayed until the clone was done.
func TestSerializeLeavesNoGarbage(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	h := apitest.Heap(r)
	if h == nil {
		t.Fatal("the runtime has no heap")
	}
	if !h.ScansStack() {
		t.Skip("no collection is made under an engine's function where no stack is read")
	}
	most := uint64(0)
	if err := r.Set("look", func() { most = max(most, h.MemoryStats().CommittedHeapBytes) }); err != nil {
		t.Fatal(err)
	}
	v, err := r.Eval(`({ get a() { let g; for (let i = 0; i < 1e6; i++) { g = [i]; if (i % 1e5 == 0) look() } look(); return 1 } })`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Serialize(v, nil); err != nil {
		t.Fatal(err)
	}
	// A million arrays are 56 MB.
	if most > 24<<20 {
		t.Errorf("the engine's heap came to %d bytes under a clone's getter, want less than %d", most, 24<<20)
	}
}
