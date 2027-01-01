package quickjs_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
)

// givesOfScope are the calls of TestCallsKeepWhatTheyWorkOn that give a value of the scope
// that what they work on is of.
var givesOfScope = map[string]bool{
	"Get of a getter": true, "Get of a proxy": true, "Index": true, "Call": true, "CallWithThis": true,
	"Call of a bound function": true, "CallContext": true, "New": true, "Await of a promise": true, "Await of a thenable": true,
}

// TestCallsKeepWhatTheyWorkOn goes through the calls into the runtime that may run a
// script: what a call works on is its own until it ends, and so are values of a scope
// that ends meanwhile.
func TestCallsKeepWhatTheyWorkOn(t *testing.T) {
	t.Parallel()
	type given = []quickjs.Value
	text := func(v quickjs.Value, err error) string {
		if err != nil {
			return err.Error()
		}
		var s any
		if err := v.Decode(&s); err != nil {
			return err.Error()
		}
		return fmt.Sprint(s)
	}
	failed := func(err error) string { return fmt.Sprint(err) }
	ctx := context.Background()
	for _, c := range []struct {
		name string
		want string
		src  string // an array of the values that the call is given
		call func(rt *quickjs.Runtime, v given, drop func()) string
	}{
		{"Get of a getter", "of it", `[{ get a() { drop(); return this.b }, b: "of it" }]`, func(_ *quickjs.Runtime, v given, drop func()) string { return text(v[0].Get("a")) }},
		{"Get of a proxy", "of it", `[new Proxy({ b: "of it" }, { get(o) { drop(); return o.b } })]`, func(_ *quickjs.Runtime, v given, drop func()) string { return text(v[0].Get("a")) }},
		{"Index", "of it", `[{ get 1() { drop(); return this.b }, b: "of it" }]`, func(_ *quickjs.Runtime, v given, drop func()) string { return text(v[0].Index(1)) }},
		{"Set", "<nil>given", `[{ set a(v) { drop(); this.b = v.c; out = this.b }, b: 0 }, { c: "given" }]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			err := v[0].Set("a", v[1])
			return failed(err) + text(rt.Get("out"))
		}},
		{"Set of a list", "<nil>onetwo", `[{ set a(v) { drop(); out = v[0].c + v[1].c } }, { c: "one" }, { c: "two" }]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			err := v[0].Set("a", []quickjs.Value{v[1], v[2]})
			return failed(err) + text(rt.Get("out"))
		}},
		{"Len", "3", `[{ get length() { drop(); return { valueOf() { drop(); return 3 } } } }]`, func(_ *quickjs.Runtime, v given, drop func()) string { return fmt.Sprint(v[0].Len()) }},
		{"String", "of it", `[{ toString() { drop(); return { a: this.b }.a }, b: "of it" }]`, func(_ *quickjs.Runtime, v given, drop func()) string { return v[0].String() }},
		{"Float", "7", `[{ valueOf() { drop(); return {} }, toString() { drop(); return this.b }, b: "7" }]`, func(_ *quickjs.Runtime, v given, drop func()) string { return fmt.Sprint(v[0].Float()) }},
		{"Call", "onetwo", `[function (a, b) { drop(); return a.c + b.c }, { c: "one" }, { c: "two" }]`, func(_ *quickjs.Runtime, v given, drop func()) string { return text(v[0].Call(v[1], v[2])) }},
		{"CallWithThis", "thisone", `[function (a) { drop(); const f = arguments; return () => this.c + f[0].c }, { c: "this" }, { c: "one" }]`, func(_ *quickjs.Runtime, v given, drop func()) string {
			f, err := v[0].CallWithThis(v[1], v[2])
			if err != nil {
				return err.Error()
			}
			return text(f.Call())
		}},
		{"Call of a bound function", "thisboundone", `[function (a, b) { drop(); return this.c + a.c + b.c }.bind({ c: "this" }, { c: "bound" }), { c: "one" }]`, func(_ *quickjs.Runtime, v given, drop func()) string { return text(v[0].Call(v[1])) }},
		{"CallContext", "one", `[function (a) { drop(); return a.c }, { c: "one" }]`, func(_ *quickjs.Runtime, v given, drop func()) string { return text(v[0].CallContext(ctx, v[1])) }},
		{"New", "map[c:oneof it]", `[class { constructor(a) { drop(); this.c = a.c + new.target.d } static d = "of it" }, { c: "one" }]`, func(_ *quickjs.Runtime, v given, drop func()) string { return text(v[0].New(v[1])) }},
		{"Equal", "true <nil>", `[{ [Symbol.toPrimitive]() { drop(); return "x" + this.b }, b: "y" }, "x".concat("y")]`, func(_ *quickjs.Runtime, v given, drop func()) string { return fmt.Sprint(v[0].Equal(v[1])) }},
		{"Equal to an object", "true <nil>", `[{ [Symbol.toPrimitive]() { drop(); return "x" + this.b }, b: "y" }, "x".concat("y")]`, func(_ *quickjs.Runtime, v given, drop func()) string { return fmt.Sprint(v[1].Equal(v[0])) }},
		{"Decode into a struct", "{a {[c d]} [{e}]} <nil>", `[{ get A() { drop(); return "a" }, get B() { drop(); return { C: ["c", "d"] } }, D: [{ E: "e" }] }]`, func(_ *quickjs.Runtime, v given, drop func()) string {
			var d struct {
				A string
				B struct{ C []string }
				D []struct{ E string }
			}
			err := v[0].Decode(&d)
			return fmt.Sprint(d, err)
		}},
		{"Decode into a map", "map[a:map[b:b] c:map[d:d] e:map[f:f]] <nil>", `[{ get a() { drop(); return { b: "b" } }, c: { d: "d" }, get e() { drop(); return { f: "f" } } }]`, func(_ *quickjs.Runtime, v given, drop func()) string {
			var d map[string]map[string]string
			err := v[0].Decode(&d)
			return fmt.Sprint(d, err)
		}},
		{"Decode of a list", "[1 2 3] <nil>", `[[{ valueOf() { drop(); return 1 } }, { valueOf() { drop(); return 2 } }, { valueOf() { return 3 } }]]`, func(_ *quickjs.Runtime, v given, drop func()) string {
			var d []int
			err := v[0].Decode(&d)
			return fmt.Sprint(d, err)
		}},
		{"Decode into any", "map[a:[map[b:[c]] map[d:d]]] <nil>", `[{ a: [{ get b() { drop(); return ["c"] } }, { d: "d" }] }]`, func(_ *quickjs.Runtime, v given, drop func()) string {
			var d any
			err := v[0].Decode(&d)
			return fmt.Sprint(d, err)
		}},
		{"Serialize", "map[a:map[b:b] c:map[d:d]]", `[{ get a() { drop(); return { b: "b" } }, c: { d: "d" } }, new Uint8Array([1, 2, 3]).buffer, new Uint8Array([4, 5]).buffer]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			s, err := rt.Serialize(v[0], &quickjs.CloneOptions{Transfer: []quickjs.Value{v[1], v[2]}})
			if err != nil {
				return err.Error()
			}
			return text(rt.Deserialize(s, nil))
		}},
		{"Serialize of what its codec has", "map[a:map[token:1] b:map[token:2] c:c]", `[{ a: new (class A { n = 1 }), b: new (class B { n = 2 }), c: "c" }]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			codec := &quickjs.CloneCodec{
				Serialize: func(h quickjs.Value) (any, bool, error) {
					n, _ := h.Get("n")
					_, err := rt.Eval("drop()")
					h.Release()
					return n.Int(), true, err
				},
				Revive: func(token any) (quickjs.Value, error) {
					h, err := rt.Encode(map[string]any{"token": token})
					return h, err
				},
			}
			s, err := rt.Serialize(v[0], &quickjs.CloneOptions{Codec: codec})
			if err != nil {
				return err.Error()
			}
			return text(rt.Deserialize(s, codec))
		}},
		{"Resolve", "of it", `[{ get then() { drop(); const a = this.a; return f => f(a) }, a: "of it" }]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			p := rt.NewPromise()
			if err := p.Resolve(v[0]); err != nil {
				return err.Error()
			}
			return text(p.Value().Await(ctx))
		}},
		{"Await of a promise", "map[a:of it]", `[new Promise(f => settle = () => f({ a: "of it" }))]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			rt.EnqueueJob(func() {
				drop()
				mustEval(t, rt, `settle(); 0`)
			})
			return text(v[0].Await(ctx))
		}},
		{"Await of a promise that is never settled", "true", `[new Promise(f => 0)]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			rt.EnqueueJob(func() { drop() })
			_, err := v[0].Await(ctx)
			return fmt.Sprint(errors.Is(err, quickjs.ErrNeverSettles))
		}},
		{"Await of a thenable", "map[a:of it]", `[{ then(f) { drop(); f({ a: this.a }) }, a: "of it" }]`, func(_ *quickjs.Runtime, v given, drop func()) string { return text(v[0].Await(ctx)) }},
		{"a result", "of it", `[{ a: "of it" }]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			rt.Set("f", func() quickjs.Value { return v[0] })
			return text(rt.Eval(`const r = f(); drop(); r.a`))
		}},
		{"an argument", "of it", `[{ a: "of it" }]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			rt.Set("f", func(a quickjs.Value) { a.Release() })
			rt.Set("o", v[0])
			return text(rt.Eval(`{ const r = o; o = null; f(r); drop(); r.a }`))
		}},
		{"what a loop goes over", "3", `["of it"]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			rt.Set("seq", iter.Seq[quickjs.Value](func(yield func(quickjs.Value) bool) {
				for range 3 {
					x := mustEval(t, rt, `({ a: 1 })`)
					more := yield(x)
					x.Release()
					if !more {
						return
					}
				}
			}))
			return text(rt.Eval(`{ let n = 0; for (const x of seq) { drop(); n += x.a } n }`))
		}},
		{"a module", "of it", `[{ a: "of it" }]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			if err := rt.SetModuleValues("m", map[string]quickjs.Value{"x": v[0]}); err != nil {
				return err.Error()
			}
			ns, err := rt.EvalModule("/main", `import { x } from "m"; drop(); export const y = x.a`)
			if err != nil {
				return err.Error()
			}
			return text(ns.Get("y"))
		}},
		{"Throw", "of it", `[{ a: "of it" }]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			rt.Set("f", func() error { err := rt.Throw(v[0]); return err })
			return text(rt.Eval(`{ let a; try { f() } catch (e) { drop(); a = e.a } a }`))
		}},
		{"a context", "map[a:of it]", `[{ a: "of it" }]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			prev := rt.SetAsyncContext(v[0])
			mustEval(t, rt, `drop(); 0`)
			got := rt.SetAsyncContext(prev)
			return text(got, nil)
		}},
		{"a realm", "of it", `[{ a: "of it" }]`, func(rt *quickjs.Runtime, v given, drop func()) string {
			re, err := rt.NewRealm(quickjs.WithSandbox(v[0]))
			if err != nil {
				return err.Error()
			}
			mustEval(t, rt, `drop(); 0`)
			return text(re.Eval(`a`))
		}},
	} {
		for _, scoped := range []bool{false, true} {
			rt := quickjs.New()
			var vals given
			s := rt.NewScope()
			dropped := false
			drop := func() {
				if dropped {
					return
				}
				dropped = true
				if scoped {
					s.Close()
				}
				for _, v := range vals {
					v.Release()
				}
				rt.GC()
				mustEval(t, rt, fmt.Sprintf(`
					for (let i = 0; i < %d; i++) others.push(Promise.resolve(i));
					for (let i = 0; i < %d; i++) others.push({ a: i, b: i, c: i }, "s" + i);
					0`, apitest.Fewer(20000, 500), apitest.Fewer(4000, 200)))
			}
			if err := rt.Set("drop", drop); err != nil {
				t.Fatal(err)
			}
			list := mustEval(t, rt, fmt.Sprintf(`var out, settle, made, others = [], n = %d;
				for (let i = 0; i < n; i++) {
					({ a: i }), new Promise(f => i);
					if (i === n / 2) made = %s;
				}
				made`, apitest.Fewer(4000, 400), c.src))
			mustEval(t, rt, `made = null; 0`)
			for i := range list.Len() {
				v, err := list.Index(i)
				if err != nil {
					t.Fatal(err)
				}
				if scoped {
					in := s.Value(v)
					v.Release()
					v = in
				}
				vals = append(vals, v)
			}
			list.Release()
			want := c.want
			if scoped && givesOfScope[c.name] {
				want = "quickjs: the scope of the value has ended"
			}
			if got := c.call(rt, vals, drop); got != want {
				t.Errorf("%s, scoped %v: %s, want %s", c.name, scoped, got, want)
			}
			if !dropped {
				t.Errorf("%s: nothing was released", c.name)
			}
			rt.Close()
		}
	}
}
