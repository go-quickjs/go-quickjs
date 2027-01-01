package quickjs_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
)

// scopeEnded asks v, a value of a scope that has ended, in each way there is: it answers that
// it is no more, or with what a Value knows by itself.
func scopeEnded(t *testing.T, r *quickjs.Runtime, name string, v quickjs.Value) {
	t.Helper()
	closed := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, quickjs.ErrClosed) || err.Error() != "quickjs: the scope of the value has ended" && r.Context().Err() == nil {
			t.Errorf("%s: %s: %v, want that the scope has ended", name, what, err)
		}
	}
	_, err := v.Get("a")
	closed("Get", err)
	_, err = v.Index(0)
	closed("Index", err)
	closed("Set", v.Set("a", 1))
	_, err = v.Call()
	closed("Call", err)
	_, err = v.New()
	closed("New", err)
	_, err = v.Equal(v)
	closed("Equal", err)
	_, err = v.Await(context.Background())
	closed("Await", err)
	var d any
	closed("Decode", v.Decode(&d))
	if d != nil {
		t.Errorf("%s: Decode gives %v", name, d)
	}
	closed("Runtime.Set", r.Set("taken", v))
	_, err = r.Encode([]quickjs.Value{v})
	closed("Encode", err)
	_, err = r.Serialize(v, nil)
	closed("Serialize", err)
	_, err = r.NewRealm(quickjs.WithSandbox(v))
	closed("NewRealm", err)
	if v.Len() != 0 || v.Keys() != nil || v.Int() != 0 || v.Bool() || !math.IsNaN(v.Float()) {
		t.Errorf("%s: Len %d, Keys %v, Int %d, Float %v", name, v.Len(), v.Keys(), v.Int(), v.Float())
	}
	if b, ok := v.Bytes(); b != nil || ok {
		t.Errorf("%s: Bytes %v", name, b)
	}
	if got := v.String(); got != "<closed>" {
		t.Errorf("%s: String %q", name, got)
	}
	if !v.StrictEqual(v) {
		t.Errorf("%s: it is not itself", name)
	}
	if k := v.Keep(); k.Kind() != v.Kind() {
		t.Errorf("%s: Keep is a %v", name, k.Kind())
	} else if _, err := k.Get("a"); !errors.Is(err, quickjs.ErrClosed) {
		t.Errorf("%s: Keep: %v", name, err)
	}
}

// kinds are values of each kind that is kept in the runtime's heap.
var kinds = []struct{ name, src string }{
	{"an object", `({ a: 1 })`},
	{"an array", `[1, 2]`},
	{"a function", `(function () { return 1 })`},
	{"a string", `"a string".concat(" that is made")`},
	{"another string", `"another string".concat(" that is made")`},
	{"a BigInt", `2n ** 100n`},
	{"a symbol", `Symbol("s")`},
	{"bytes", `new Uint8Array([1, 2])`},
}

// TestScopeEnds has the values of a scope answer that it has ended, those it was lent
// and those read within it, in all kinds and in copies; the values they were got from, and
// what Keep gave, go on.
func TestScopeEnds(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	all := mustEval(t, r, `globalThis.all = {}; all`)
	for _, k := range kinds {
		mustEval(t, r, `all["`+k.name+`"] = `+k.src+`; 0`)
	}
	s := r.NewScope()
	in := s.Value(all)
	type got struct {
		name                           string
		read, copied, lent, kept, from quickjs.Value
	}
	var gots []got
	for _, k := range kinds {
		read, err := in.Get(k.name)
		if err != nil {
			t.Fatal(err)
		}
		from := mustEval(t, r, `all["`+k.name+`"]`)
		lent := s.Value(from)
		if !lent.StrictEqual(read) || !read.StrictEqual(from) || read.Kind() != from.Kind() || read.String() != from.String() {
			t.Errorf("%s: of the scope it is %v, outside %v", k.name, read, from)
		}
		gots = append(gots, got{k.name, read, read, lent, read.Keep(), from})
	}
	if n := r.OpenScopes(); n != 1 {
		t.Errorf("%d scopes are open, want 1", n)
	}
	s.Close()
	s.Close()
	if n := r.OpenScopes(); n != 0 {
		t.Errorf("%d scopes are open, want none", n)
	}
	mustEval(t, r, `for (const k in all) delete all[k]; 0`)
	r.GC()
	for i, g := range gots {
		scopeEnded(t, r, g.name, g.read)
		scopeEnded(t, r, g.name+", a copy", g.copied)
		scopeEnded(t, r, g.name+", lent", g.lent)
		scopeEnded(t, r, g.name+", given to an ended scope", s.Value(g.from))
		if g.read.StrictEqual(gots[(i+1)%len(gots)].read) || g.read.StrictEqual(g.from) {
			t.Errorf("%s: what has ended is another value", g.name)
		}
		if !g.kept.StrictEqual(g.from) || g.kept.String() != g.from.String() {
			t.Errorf("%s: kept it is %v, want %v", g.name, g.kept, g.from)
		}
	}
	scopeEnded(t, r, "the scope's first", in)
	if _, err := all.Get("a"); err != nil {
		t.Error(err)
	}
}

// TestScopePlain has what lies in a Value itself never end, and a Value of a scope be
// itself where it is given to the scope again, or kept twice.
func TestScopePlain(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	s := r.NewScope()
	o := s.Value(mustEval(t, r, `({ n: 7, t: true, u: undefined, z: null })`))
	var vals []quickjs.Value
	for _, k := range []string{"n", "t", "u", "z"} {
		v, err := o.Get(k)
		if err != nil {
			t.Fatal(err)
		}
		vals = append(vals, v, s.Value(v), v.Keep())
	}
	if again := s.Value(o); !again.StrictEqual(o) {
		t.Error("a value given to its own scope is another")
	}
	s.Close()
	if got := fmt.Sprint(vals); got != "[7 7 7 true true true undefined undefined undefined null null null]" {
		t.Errorf("%s", got)
	}
	var zero quickjs.Value
	if v := r.NewScope().Value(zero); v.Int() != 0 || v.Kind() != quickjs.KindNumber {
		t.Errorf("the zero Value is %v", v)
	}
}

// TestScopeKeptForLater has a value that the host kept past its scope never be one of a
// later scope, which has its own where the first had its.
func TestScopeKeptForLater(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	n := apitest.Fewer(40, 15)
	var was []quickjs.Value
	for round := range 5 {
		list := mustEval(t, r, fmt.Sprintf(`Array.from({ length: %d }, (_, i) => i %% 2 ? { a: "%d" } : "text %d of ".concat(i))`, n, round, round))
		s := r.NewScope()
		in := s.Value(list)
		list.Release()
		var now []quickjs.Value
		for i := range n {
			v, err := in.Index(i)
			if err != nil {
				t.Fatal(err)
			}
			now = append(now, v)
		}
		for i, v := range was {
			if _, err := v.Get("a"); !errors.Is(err, quickjs.ErrClosed) || v.String() != "<closed>" {
				t.Fatalf("round %d: the %d-th value of the last is %v, %v", round, i, v, err)
			}
			if v.StrictEqual(now[i]) {
				t.Fatalf("round %d: the %d-th value of the last is this one's", round, i)
			}
		}
		s.Close()
		r.GC()
		was = now
	}
}

// TestScopeWithinACall has what is read of a scope's value in a function that a script
// calls be the scope's, and stay until that ends and not the call.
func TestScopeWithinACall(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"returns", "throws", "panics"} {
		r := quickjs.New()
		s := r.NewScope()
		o := s.Value(mustEval(t, r, `globalThis.o = { at: { x: { text: "the first".concat("") } } }; o`))
		var at quickjs.Value
		if err := r.Set("read", func() error {
			var err error
			at, err = o.Get("at")
			if how == "throws" {
				return errors.New("thrown")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Eval(`try { read() } finally { o.at = null }`); (err != nil) != (how == "throws") {
			t.Fatal(err)
		}
		if how == "panics" {
			// One that is caught by the host's function goes on as if nothing had been.
			_ = r.Set("fails", func() { panic("a fault of the host's") })
			func() {
				defer func() { _ = recover() }()
				_, _ = r.Eval(`fails()`)
			}()
			if _, err := at.Get("x"); !errors.Is(err, quickjs.ErrClosed) {
				t.Errorf("of a runtime that a panic broke: %v", err)
			}
			s.Close()
			scopeEnded(t, r, "after a panic", at)
			r.Close()
			continue
		}
		r.GC()
		mustEval(t, r, fmt.Sprintf(`globalThis.l = []; for (let i = 0; i < %d; i++) l.push({ x: { text: "another" } }); 0`, apitest.Fewer(20000, 500)))
		x, err := at.Get("x")
		if err != nil {
			t.Fatal(err)
		}
		if text, err := x.Get("text"); err != nil || text.String() != "the first" {
			t.Errorf("%s: %v, %v", how, text, err)
		}
		s.Close()
		scopeEnded(t, r, how, at)
		r.Close()
	}
}

// TestScopeEndsWithinACall has what a call gives be a value that has ended where the scope
// that it is for ends during the call, and nothing be kept for that scope.
func TestScopeEndsWithinACall(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		call func(v quickjs.Value) (quickjs.Value, error)
	}{
		{"Get", func(v quickjs.Value) (quickjs.Value, error) { return v.Get("a") }},
		{"Index", func(v quickjs.Value) (quickjs.Value, error) { return v.Index(1) }},
		{"Call", func(v quickjs.Value) (quickjs.Value, error) { return v.Call() }},
		{"New", func(v quickjs.Value) (quickjs.Value, error) { return v.New() }},
		{"Decode", func(v quickjs.Value) (quickjs.Value, error) {
			var d struct{ A quickjs.Value }
			err := v.Decode(&d)
			return d.A, err
		}},
		{"Await", func(v quickjs.Value) (quickjs.Value, error) { return v.Await(context.Background()) }},
	} {
		r := quickjs.New()
		s := r.NewScope()
		if err := r.Set("end", s.Close); err != nil {
			t.Fatal(err)
		}
		o := mustEval(t, r, `
			function made() { end(); const o = { much: new Array(100).fill(0) }; globalThis.ref = new WeakRef(o); return o }
			globalThis.o = function () { return made() };
			Object.defineProperties(o, { a: { get: made }, A: { get: made }, 1: { get: made }, then: { value(f) { f.call(null, made()) } } });
			o`)
		got, err := c.call(s.Value(o))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			r.Close()
			continue
		}
		scopeEnded(t, r, c.name, got)
		got = quickjs.Value{}
		if err := r.RunJobs(); err != nil { // a WeakRef keeps what it is made of until then
			t.Fatal(err)
		}
		r.GC()
		// What Await resolves with a value is let go of as Go's collector finds it dropped.
		if v := mustEval(t, r, `ref.deref() === undefined`); !v.Bool() && c.name != "Await" {
			t.Errorf("%s: what it gave is kept", c.name)
		}
		r.Close()
	}
}

// TestScopesNest has each scope's values end with it, in whatever order they do.
func TestScopesNest(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	o := mustEval(t, r, `({ get a() { return { b: { c: "text".concat("") } } } })`)
	for _, outerFirst := range []bool{false, true} {
		outer, inner := r.NewScope(), r.NewScope()
		a, err := outer.Value(o).Get("a")
		if err != nil {
			t.Fatal(err)
		}
		b, err := inner.Value(a).Get("b")
		if err != nil {
			t.Fatal(err)
		}
		also, err := a.Get("b")
		if err != nil {
			t.Fatal(err)
		}
		first, second, gone, there := inner, outer, b, also
		if outerFirst {
			first, second, gone, there = outer, inner, also, b
		}
		first.Close()
		r.GC()
		scopeEnded(t, r, "the first", gone)
		if c, err := there.Get("c"); err != nil || c.String() != "text" {
			t.Errorf("outer first %v: %v, %v", outerFirst, c, err)
		}
		second.Close()
		scopeEnded(t, r, "the second", there)
	}
}

// TestScopeDecodes has the Values that Decode fills in be of the scope.
func TestScopeDecodes(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	s := r.NewScope()
	o := s.Value(mustEval(t, r, `({ A: { n: 1 }, L: [{ n: 2 }, "three".concat("")], M: { k: { n: 4 } }, F: () => 5, P: { n: 6 } })`))
	var d struct {
		A quickjs.Value
		L []quickjs.Value
		M map[string]quickjs.Value
		F any
		P *quickjs.Value
	}
	if err := o.Decode(&d); err != nil {
		t.Fatal(err)
	}
	r.GC()
	f := d.F.(quickjs.Value)
	all := map[string]quickjs.Value{"A": d.A, "L0": d.L[0], "L1": d.L[1], "M": d.M["k"], "F": f, "P": *d.P}
	if five, err := f.Call(); err != nil || five.Int() != 5 {
		t.Error(five, err)
	}
	s.Close()
	for name, v := range all {
		scopeEnded(t, r, name, v)
	}
}

// TestScopeResults has what a call, a constructor and an awaited promise give be of the
// scope of the value they were asked of, and what a script threw not.
func TestScopeResults(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	s := r.NewScope()
	get := func(src string) quickjs.Value { return s.Value(mustEval(t, r, src)) }
	called, err := get(`(a => ({ a }))`).Call(1)
	if err != nil {
		t.Fatal(err)
	}
	with, err := get(`(function () { return this })`).CallWithThisContext(context.Background(), mustEval(t, r, `({})`))
	if err != nil {
		t.Fatal(err)
	}
	made, err := get(`(class { a = {} })`).New()
	if err != nil {
		t.Fatal(err)
	}
	awaited, err := get(`Promise.resolve().then(() => ({}))`).Await(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, err = get(`(() => { throw { a: 7 } })`).Call()
	var thrown *quickjs.Error
	if !errors.As(err, &thrown) {
		t.Fatal(err)
	}
	s.Close()
	for name, v := range map[string]quickjs.Value{"Call": called, "CallWithThisContext": with, "New": made, "Await": awaited} {
		scopeEnded(t, r, name, v)
	}
	if a, err := thrown.Value().Get("a"); err != nil || a.Int() != 7 {
		t.Errorf("thrown: %v, %v", a, err)
	}
}

// TestScopeAndRelease has the scope keep a value that the host releases, until it ends;
// and a Release of a value of a scope do nothing.
func TestScopeAndRelease(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	mustEval(t, r, `var freed = 0, seen = new FinalizationRegistry(() => freed++); 0`)
	for i, src := range []string{`({ a: { b: 1 } })`, `(() => { const o = { a: { b: 1 } }; return o })()`} {
		v := mustEval(t, r, `{ const o = `+src+`; seen.register(o); o }`)
		one, two := r.NewScope(), r.NewScope()
		in, in2 := one.Value(v), two.Value(v)
		v.Release()
		v.Release()
		in.Release()
		if _, err := v.Get("a"); !errors.Is(err, quickjs.ErrClosed) {
			t.Errorf("the released value: %v", err)
		}
		one.Close()
		r.GC()
		scopeEnded(t, r, "the first scope's", in)
		if a, err := in2.Get("a"); err != nil || a.Kind() != quickjs.KindObject {
			t.Errorf("the second scope's: %v, %v", a, err)
		}
		if n := mustEval(t, r, `freed`).Int(); n != i {
			t.Errorf("%d objects are gone while a scope has one, want %d", n, i)
		}
		two.Close()
		r.GC()
		mustEval(t, r, `0`)
		if n := mustEval(t, r, `freed`).Int(); n != i+1 {
			t.Errorf("%d objects are gone, want %d", n, i+1)
		}
	}
}

// TestManyScopesOfOneValue has more scopes have a value than its own root can count, and
// the host release it: it is there until the last of them ends, and then gone.
func TestManyScopesOfOneValue(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	v := mustEval(t, r, `var ref = new WeakRef({ a: { b: 7 } }); ref.deref()`)
	scopes := make([]*quickjs.Scope, 600)
	in := make([]quickjs.Value, len(scopes))
	for i := range scopes {
		scopes[i] = r.NewScope()
		in[i] = scopes[i].Value(v)
	}
	v.Release()
	gone := func() bool {
		if err := r.RunJobs(); err != nil { // a WeakRef keeps what it gave until then
			t.Fatal(err)
		}
		r.GC()
		return mustEval(t, r, `ref.deref() === undefined`).Bool()
	}
	// The first and the last, those in the middle, and the rest: whoever has it by its own
	// root and whoever has a place of its own for it.
	n := len(scopes)
	order := append([]int{0, n - 1}, rand.New(rand.NewSource(1)).Perm(n)...)
	left := n
	for k, i := range order {
		if scopes[i] == nil {
			continue
		}
		if k%50 == 0 || left == 1 {
			if a, err := in[i].Get("a"); err != nil || a.Kind() != quickjs.KindObject {
				t.Fatalf("with %d scopes left: %v, %v", left, a, err)
			}
			if gone() {
				t.Fatalf("it is gone with %d scopes left", left)
			}
		}
		scopes[i].Close()
		scopes[i] = nil
		left--
	}
	in = nil
	if !gone() {
		t.Error("it is there after all of its scopes")
	}
}

// TestScopeCountsAgainstTheLimit has what an open scope takes count against the memory limit:
// a script is stopped by it, and no longer once the scope has ended.
func TestScopeCountsAgainstTheLimit(t *testing.T) {
	t.Parallel()
	r := quickjs.New(quickjs.WithMemoryLimit(2 << 20))
	defer r.Close()
	o := mustEval(t, r, `({ a: {} })`)
	s := r.NewScope()
	in := s.Value(o)
	for range 250_000 { // of 64 bytes for seven
		if _, err := in.Get("a"); err != nil {
			t.Fatal(err)
		}
	}
	const script = `for (let i = 0, a; i < 100_000; i++) a = { i }; "done"`
	if v, err := r.Eval(script); !errors.Is(err, quickjs.ErrMemoryLimit) {
		t.Errorf("with the scope open: %v, %v, want ErrMemoryLimit", v, err)
	}
	s.Close()
	if v, err := r.Eval(script); err != nil || v.String() != "done" {
		t.Errorf("once it has ended: %v, %v", v, err)
	}
}

// TestScopeAndClose has the values of a scope that is open as the runtime closes answer as
// every other's do, and Close of the scope, and a later NewScope, do no harm.
func TestScopeAndClose(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	s, lent := r.NewScope(), r.NewScope()
	from := mustEval(t, r, `({ a: {} })`)
	o := s.Value(from)
	a, err := o.Get("a")
	if err != nil {
		t.Fatal(err)
	}
	l := lent.Value(from)
	from.Release()
	r.Close()
	for _, v := range []quickjs.Value{o, a, l} {
		if _, err := v.Get("a"); err != quickjs.ErrClosed {
			t.Errorf("%v, want ErrClosed", err)
		}
	}
	s.Close()
	lent.Close()
	scopeEnded(t, r, "after both", a)
	late := r.NewScope()
	v := late.Value(from)
	if _, err := v.Get("a"); !errors.Is(err, quickjs.ErrClosed) {
		t.Error(err)
	}
	late.Close()
}

// TestScopeOnAnotherGoroutine has a scope go from one goroutine to the next with its
// runtime: it is begun, read in, and ended by another each time.
func TestScopeOnAnotherGoroutine(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	list := mustEval(t, r, `Array.from({ length: 50 }, (_, i) => ({ i, text: "n".concat(i) }))`)
	then := func(fn func()) {
		t.Helper()
		done := make(chan struct{})
		go func() { defer close(done); fn() }()
		<-done
	}
	for range apitest.Fewer(50, 5) {
		var s *quickjs.Scope
		var in, kept quickjs.Value
		var of []quickjs.Value
		then(func() { s = r.NewScope(); in = s.Value(list) })
		then(func() {
			for i := range 50 {
				v, err := in.Index(i)
				if err != nil {
					t.Error(err)
				}
				of = append(of, v)
			}
			kept = of[7].Keep()
		})
		then(func() {
			if _, err := r.Eval(`for (let i = 0, a; i < 2000; i++) a = { i }; 0`); err != nil {
				t.Error(err)
			}
			r.GC()
		})
		then(func() {
			for i, v := range of {
				if text, err := v.Get("text"); err != nil || text.String() != fmt.Sprint("n", i) {
					t.Errorf("%d: %v, %v", i, text, err)
				}
			}
			s.Close()
		})
		then(func() { scopeEnded(t, r, "on another goroutine", of[7]) })
		then(func() { scopeEnded(t, r, "what was lent", in) })
		if i, err := kept.Get("i"); err != nil || i.Int() != 7 {
			t.Errorf("what was kept: %v, %v", i, err)
		}
		kept.Release()
	}
}

// TestScopeOfAnotherRuntime has a scope take no value of another runtime.
func TestScopeOfAnotherRuntime(t *testing.T) {
	t.Parallel()
	r, other := quickjs.New(), quickjs.New()
	defer r.Close()
	defer other.Close()
	v := mustEval(t, other, `({ a: 1 })`)
	s := r.NewScope()
	defer s.Close()
	in := s.Value(v)
	scopeEnded(t, other, "another runtime's", in)
	o := s.Value(mustEval(t, r, `({})`))
	if err := other.Set("x", o); !errors.Is(err, quickjs.ErrForeignValue) {
		t.Error(err)
	}
	if err := o.Set("x", v); !errors.Is(err, quickjs.ErrForeignValue) {
		t.Error(err)
	}
}

// TestScopeOfAFunction has a Go function whose first parameter is a *Scope be given its
// arguments in a scope that lasts for the call.
func TestScopeOfAFunction(t *testing.T) {
	t.Parallel()
	r := quickjs.New()
	defer r.Close()
	var kept []quickjs.Value
	var scope *quickjs.Scope
	note := func(s *quickjs.Scope, vs ...quickjs.Value) {
		scope = s
		kept = append(kept, vs...)
		if n := r.OpenScopes(); n != 1 {
			t.Errorf("%d scopes are open in the call, want 1", n)
		}
	}
	for name, fn := range map[string]any{
		"argument": func(s *quickjs.Scope, a quickjs.Value) quickjs.Value { note(s, a); return a },
		"read": func(s *quickjs.Scope, a quickjs.Value, n int) (quickjs.Value, error) {
			note(s, a)
			return a.Get("b")
		},
		"several": func(s *quickjs.Scope, rest ...quickjs.Value) []quickjs.Value { note(s, rest...); return rest },
		"fails":   func(s *quickjs.Scope, a quickjs.Value) error { note(s, a); return errors.New("no") },
		"throws":  func(s *quickjs.Scope, a quickjs.Value) error { note(s, a); return r.Throw(a) },
		"later": func(s *quickjs.Scope, a quickjs.Value) quickjs.Value {
			note(s, a)
			p := r.NewPromise()
			k := a.Keep()
			r.EnqueueJob(func() {
				if _, err := a.Get("b"); !errors.Is(err, quickjs.ErrClosed) {
					t.Errorf("an argument in a job: %v", err)
				}
				if err := p.Resolve(k); err != nil {
					t.Error(err)
				}
			})
			return p.Value()
		},
		"goes": func(s *quickjs.Scope, a quickjs.Value) quickjs.Value {
			note(s, a)
			return r.Go(func(context.Context) (any, error) { return 9, nil })
		},
	} {
		if err := r.Set(name, fn); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ src, want string }{
		{`argument({ a: 1 }).a`, "1"},
		{`read({ b: { c: "two".concat("") } }, 1).c`, "two"},
		{`several({ a: 3 }, { a: 4 }).map(x => x.a).join()`, "3,4"},
		{`let m; try { fails({}) } catch (e) { m = e.message } m`, "no"},
		{`let n; try { throws({ a: 5 }) } catch (e) { n = e.a } n`, "5"},
		{`later({ b: 6 }).then(x => x.b)`, "6"},
		{`goes({}).then(x => x)`, "9"},
		{`argument.length + read.length`, "3"},
	} {
		v, err := mustEval(t, r, c.src).Await(context.Background())
		if err != nil || v.String() != c.want {
			t.Errorf("%s: %v, %v, want %s", c.src, v, err, c.want)
		}
		if n := r.OpenScopes(); n != 0 {
			t.Errorf("%s: %d scopes are open after it", c.src, n)
		}
	}
	r.GC()
	if len(kept) != 8 {
		t.Errorf("%d arguments, want 8", len(kept))
	}
	for i, v := range kept {
		scopeEnded(t, r, fmt.Sprint("argument ", i), v)
	}
	scopeEnded(t, r, "what the scope is given", scope.Value(mustEval(t, r, `({})`)))
}

// TestScopesAtRandom opens and ends scopes, reads in them, keeps and releases, calls and
// collects in any order, and asks each value there is which it is: those of a scope that is
// open are what they were, those of one that has ended are no more.
func TestScopesAtRandom(t *testing.T) {
	t.Parallel()
	type val struct {
		v    quickjs.Value
		id   int
		s    *quickjs.Scope // nil of one in none
		text bool
	}
	for seed := range int64(apitest.Fewer(8, 2)) {
		r := quickjs.New()
		rnd := rand.New(rand.NewSource(seed))
		next := mustEval(t, r, `var id = 0;
			(() => { const i = id++; return { id: i, text: "text " + i, get made() { return next() } } })`)
		if err := r.Set("next", next); err != nil {
			t.Fatal(err)
		}
		var scopes []*quickjs.Scope
		over := map[*quickjs.Scope]bool{}
		var vals []val
		pick := func() *val {
			if len(vals) == 0 {
				return nil
			}
			return &vals[rnd.Intn(len(vals))]
		}
		var step func(depth int)
		add := func(v quickjs.Value, err error, id int, s *quickjs.Scope, text bool) {
			if err != nil {
				t.Fatalf("seed %d: %v", seed, err)
			}
			vals = append(vals, val{v, id, s, text})
		}
		if err := r.Set("step", func() {
			for range rnd.Intn(4) {
				step(1)
			}
		}); err != nil {
			t.Fatal(err)
		}
		step = func(depth int) {
			p, k := pick(), rnd.Intn(16)
			switch {
			case k < 2:
				scopes = append(scopes, r.NewScope())
			case k < 4 && len(scopes) > 0:
				i := rnd.Intn(len(scopes))
				scopes[i].Close()
				over[scopes[i]] = true
				scopes = append(scopes[:i], scopes[i+1:]...)
			case k == 4 || p == nil:
				v, err := next.Call()
				id, _ := v.Get("id")
				add(v, err, id.Int(), nil, false)
			case k < 7 && len(scopes) > 0 && !over[p.s]:
				s := scopes[rnd.Intn(len(scopes))]
				add(s.Value(p.v), nil, p.id, s, p.text)
			case k < 11 && !p.text && !over[p.s]:
				if rnd.Intn(2) == 0 {
					v, err := p.v.Get("text")
					add(v, err, p.id, p.s, true)
				} else {
					v, err := p.v.Get("made")
					if err != nil {
						t.Fatal(err)
					}
					id, err := v.Get("id")
					add(v, err, id.Int(), p.s, false)
				}
			case k == 11 && !over[p.s]:
				add(p.v.Keep(), nil, p.id, nil, p.text)
			case k == 12 && p.s == nil:
				p.v.Release() // and each copy of it, which Keep may have made
				for i := 0; i < len(vals); {
					if _, err := vals[i].v.Get("id"); err != nil && vals[i].s == nil {
						vals[i] = vals[len(vals)-1]
						vals = vals[:len(vals)-1]
						continue
					}
					i++
				}
			case k == 13 && depth == 0:
				mustEval(t, r, `{ step(); let l = []; for (let i = 0; i < 300; i++) l.push({ id: -1, text: "none" + i }); step(); 0 }`)
			case k == 14:
				r.GC()
			case len(vals) > 200:
				vals = vals[100:]
			}
		}
		for i := range apitest.Fewer(4000, 400) {
			step(0)
			p := pick()
			if p == nil {
				continue
			}
			id, err := p.v.Get("id")
			switch {
			case over[p.s]:
				if !errors.Is(err, quickjs.ErrClosed) || p.v.String() != "<closed>" {
					t.Fatalf("seed %d, step %d: the value %d of an ended scope is %v, %v", seed, i, p.id, p.v, err)
				}
			case p.text:
				if got, want := p.v.String(), fmt.Sprint("text ", p.id); got != want {
					t.Fatalf("seed %d, step %d: %q, want %q", seed, i, got, want)
				}
			case err != nil || id.Int() != p.id:
				t.Fatalf("seed %d, step %d: the value %d is %v, %v", seed, i, p.id, id, err)
			}
		}
		if n := r.OpenScopes(); n != len(scopes) {
			t.Errorf("seed %d: %d scopes are open, want %d", seed, n, len(scopes))
		}
		r.Close()
	}
}

// TestScopedReadsMakeNothing counts what reads in a scope make: nothing for each value, on
// Go's heap or among the host's values in the runtime's, and one allocation for the scope.
func TestScopedReadsMakeNothing(t *testing.T) {
	// Serial: counts the process's allocations (testing.AllocsPerRun).
	r := quickjs.New()
	defer r.Close()
	o := mustEval(t, r, `({ o: {}, t: "a text of some length", l: [{}] })`)
	h := apitest.Heap(r)
	slots, given := h.HostRootsLiveCount(), h.MemoryStats().HostRootsGiven
	kept := make([]*quickjs.Scope, 1000)
	for _, c := range []struct {
		name string
		want float64
		run  func(i int)
	}{
		{"a scope of 100 reads", 1, func(int) {
			s := r.NewScope()
			in := s.Value(o)
			for range 25 {
				for _, k := range []string{"o", "t", "l"} {
					v, err := in.Get(k)
					if err != nil {
						t.Fatal(err)
					}
					if k == "l" {
						_, _ = v.Index(0)
					}
				}
			}
			s.Close()
		}},
		{"a value kept in a scope of its own", 1, func(i int) {
			if s := kept[i%len(kept)]; s != nil {
				s.Close()
			}
			kept[i%len(kept)] = r.NewScope()
			v := kept[i%len(kept)].Value(o)
			_, _ = v.Get("o")
		}},
	} {
		for i := range 2 * len(kept) {
			c.run(i) // the blocks there are at the most
		}
		i := 0
		if n := testing.AllocsPerRun(1000, func() { c.run(i); i++ }); n != c.want && !apitest.Forced() { // where each read may collect, that allocates
			t.Errorf("%s: %v allocations, want %v", c.name, n, c.want)
		}
	}
	if n := h.HostRootsLiveCount(); n != slots {
		t.Errorf("%d values of the host's have a slot, want %d", n, slots)
	}
	if n := h.MemoryStats().HostRootsGiven; n != given {
		t.Errorf("%d values count as given, want none", n-given)
	}
}
