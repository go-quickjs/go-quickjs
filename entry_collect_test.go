package quickjs_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
)

// scriptEntries are the public entries that may run a script though they are not asked
// to: each is called with the value of src, whose getter, trap or conversion calls
// body(o), given what the call goes on with, and gives want.
//
// The most the process came to in megabytes, with four million arrays dropped by the
// first body, three processes each on linux/amd64: v0.50.1, whose objects are Go's, and
// where the engine's own heap was held off for the time of the call, and was not.
//
//	                         v0.50.1   held off   let run
//	Value.Get                  15-27    228-230     12-14
//	Value.Set                  15-26    228-230     12-13
//	Value.Index                16-27    229-232     12-14
//	Value.Len                  17-41    228-234        13
//	Value.Keys                 15-16    228-230     12-13
//	Value.String               17-23    228-229        13
//	Value.Float                16-23    227-230     13-14
//	Value.Equal                15-25    229-232     12-13
//	Value.Decode               16-25    228-234     12-13
//	Runtime.Get                15-22    228-233     12-13
//	Promise.Resolve            16-26    229-233     12-13
//	Value.Await                15-26    228-234     12-14
//	Error.Stack                14-19    228-229        13
//	Runtime.Serialize          15-27    229-230     13-15
//	Runtime.Deserialize        15-16    229-230     12-14
//	Runtime.Encode             15-30    229-230     13-15
//	Runtime.Set                15-16        230     13-15
//	Realm.Set                  22-27    228-231     13-15
//	Runtime.NewArray           16-26    229-230     13-15
//	Runtime.SetModule          16-29    228-229     13-15
//	DefineSyntheticModule      16-24    228-234     13-15
//	a function's results       16-32    230-232     14-16
//	Value.Call                 15-22    229-234     13-15
//	Value.New                  17-23    229-234     13-14
//	Promise.Reject             17-20    229-233     14-15
//	Promise.RejectError        16-21    228-232        13
//	Runtime.RunJobs            16-26      13-14        13
var scriptEntries = []struct {
	name, src string
	call      func(rt *quickjs.Runtime, v quickjs.Value) (any, error)
	want      string
}{
	{"Value.Get", `({ x: { t: "x" + 1 }, get a() { const x = this.x; body(this); return { t: x.t } } })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
			got, err := v.Get("a")
			if err != nil {
				return nil, err
			}
			return got.Get("t")
		}, "x1"},
	{"Value.Set", `({ set a(v) { body(this); globalThis.got = v.map(e => e.t ?? e).join("-") } })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
			if err := v.Set("a", []any{"s", 2.5, map[string]any{"t": "deep"}}); err != nil {
				return nil, err
			}
			return rt.Get("got")
		}, "s-2.5-deep"},
	{"Value.Index", `new Proxy([], { get(o, k) { body(o); return { t: "at " + String(k) } } })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
			got, err := v.Index(3)
			if err != nil {
				return nil, err
			}
			return got.Get("t")
		}, "at 3"},
	{"Value.Len", `({ get length() { body(this); return { valueOf: () => (body(this), 3) } } })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) { return v.Len(), nil }, "3"},
	{"Value.Keys", `body`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
			nth, err := rt.Eval(`globalThis.nth = (globalThis.nth ?? 0) + 1`)
			if err != nil {
				return nil, err
			}
			rt.SetModuleLoader(func(string, string) (string, string, error) {
				return `body(0); export const a = "a" + 1, b = 2`, "late" + nth.String(), nil
			})
			if _, err := rt.EvalModule("main"+nth.String(), `import defer * as ns from "late"; globalThis.ns = ns`); err != nil {
				return nil, err
			}
			ns, err := rt.Get("ns")
			if err != nil {
				return nil, err
			}
			return ns.Keys(), nil
		}, "[a b]"},
	{"Value.String", `({ toString() { body(0); return {} }, valueOf() { body(this); return "text " + 1 } })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) { return v.String(), nil }, "text 1"},
	{"Value.AppendString", `({ toString() { body(0); return {} }, valueOf() { body(this); return "text " + 1 } })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
			b, err := v.AppendString(nil)
			return string(b), err
		}, "text 1"},
	{"Value.Float", `({ [Symbol.toPrimitive](hint) { body(this); return hint + 1 === "number1" ? "0x" + 10 : 0 } })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) { return v.Float(), nil }, "16"},
	{"Value.Equal", `({ valueOf() { body(this); return "one " + 1 } })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
			one, err := rt.Eval(`"one" + " 1"`)
			if err != nil {
				return nil, err
			}
			return v.Equal(one)
		}, "true"},
	{"Value.Decode", `({ get a() { body(0); return [{ n: "n" + 1 }, { get n() { body(0); return "n" + 2 } }] },
		get b() { body(0); return { "k": "v" + 3 } }, c: { get x() { body(0); return ["x" + 4] } } })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
			var d struct {
				A []struct {
					N quickjs.Value `json:"n"`
				} `json:"a"`
				B map[string]quickjs.Value `json:"b"`
				C any                      `json:"c"`
			}
			if err := v.Decode(&d); err != nil {
				return nil, err
			}
			return []any{d.A[0].N, d.A[1].N, d.B["k"], d.C}, nil
		}, "[n1 n2 v3 map[x:[x4]]]"},
	{"Runtime.Get", `Object.defineProperty(globalThis, "slow", { get() { body(0); return "slow " + 1 }, configurable: true })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) { return rt.Get("slow") }, "slow 1"},
	{"Promise.Resolve", `({ t: "then " + 1, get then() { const t = this.t; body(this); return f => f({ t }) } })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
			p := rt.NewPromise()
			if err := p.Resolve(v); err != nil {
				return nil, err
			}
			got, err := p.Value().Await(context.Background())
			if err != nil {
				return nil, err
			}
			return got.Get("t")
		}, "then 1"},
	{"Value.Await", `({ t: "then " + 1, get then() { const t = this.t; body(this); return f => { body({}); f({ t }) } } })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
			got, err := v.Await(context.Background())
			if err != nil {
				return nil, err
			}
			return got.Get("t")
		}, "then 1"},
	{"Error.Stack", `({ get stack() { body(this); return { toString: () => (body(this), "stack " + 1) } } })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
			p := rt.NewPromise()
			if err := p.Reject(v); err != nil {
				return nil, err
			}
			_, err := p.Value().Await(context.Background())
			var e *quickjs.Error
			if !errors.As(err, &e) {
				return nil, fmt.Errorf("a promise rejected gave %v", err)
			}
			return e.Stack(), nil
		}, "stack 1"},
	{"Runtime.Serialize", `({ x: { t: "x" + 1 }, get a() { delete this.x; body(0); return { t: "a" + 1 } }, get b() { body(0); return ["b" + 1] } })`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
			s, err := rt.Serialize(v, nil)
			if err != nil {
				return nil, err
			}
			got, err := rt.Deserialize(s, nil)
			if err != nil {
				return nil, err
			}
			show, err := rt.Eval(`(v => [v.x.t, v.a.t, v.b[0]].join())`)
			if err != nil {
				return nil, err
			}
			return show.Call(got)
		}, "x1,a1,b1"},
	{"Runtime.Deserialize", `body`,
		func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
			n := 0
			codec := &quickjs.CloneCodec{
				Transfer: func(quickjs.Value) (any, bool, error) { return "port", true, nil },
				Revive: func(any) (quickjs.Value, error) {
					n++
					if _, err := v.Call(0); err != nil {
						return quickjs.Value{}, err
					}
					return rt.Eval(fmt.Sprintf(`({ t: "port " + %d })`, n))
				},
			}
			ports, err := rt.Eval(`Array.from({ length: 8 }, () => ({}))`)
			if err != nil {
				return nil, err
			}
			opts := &quickjs.CloneOptions{Codec: codec}
			for i := range ports.Len() {
				p, err := ports.Index(i)
				if err != nil {
					return nil, err
				}
				opts.Transfer = append(opts.Transfer, p)
			}
			s, err := rt.Serialize(ports, opts)
			if err != nil {
				return nil, err
			}
			got, err := rt.Deserialize(s, codec)
			if err != nil {
				return nil, err
			}
			show, err := rt.Eval(`(v => v.map(p => p.t).join())`)
			if err != nil {
				return nil, err
			}
			return show.Call(got)
		}, "port 1,port 2,port 3,port 4,port 5,port 6,port 7,port 8"},
	{"Runtime.Encode", `body`, func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
		got, err := rt.Encode(sayingList(v))
		if err != nil {
			return nil, err
		}
		return showSaying(rt, got)
	}, wantSayingIn},
	{"Runtime.Set", `body`, func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
		if err := rt.Set("said", sayingList(v)); err != nil {
			return nil, err
		}
		return showSaying(rt, mustGet(rt, "said"))
	}, wantSayingIn},
	{"Realm.Set", `body`, func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
		re, err := rt.NewRealm()
		if err != nil {
			return nil, err
		}
		if err := re.Set("said", sayingList(v)); err != nil {
			return nil, err
		}
		got, err := re.Eval("said")
		if err != nil {
			return nil, err
		}
		return showSaying(rt, got)
	}, wantSayingIn},
	{"Runtime.NewArray", `body`, func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
		got, err := rt.NewArray(sayingList(v)...)
		if err != nil {
			return nil, err
		}
		return showSaying(rt, got)
	}, wantSaying},
	{"Runtime.SetModule", `body`, func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
		exports := map[string]any{}
		for i, x := range sayingList(v) {
			exports[fmt.Sprint("e", i)] = x
		}
		if err := rt.SetModule("said", exports); err != nil {
			return nil, err
		}
		return showModule(rt, "said")
	}, wantSaying},
	{"Runtime.DefineSyntheticModule", `body`, func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
		nth, err := rt.Eval(`globalThis.nth = (globalThis.nth ?? 0) + 1`)
		if err != nil {
			return nil, err
		}
		name, names, exports := "made"+nth.String(), []string{}, map[string]any{}
		for i, x := range sayingList(v) {
			names = append(names, fmt.Sprint("e", i))
			exports[names[i]] = x
		}
		if err := rt.DefineSyntheticModule(name, names, func() (map[string]any, error) { return exports, nil }); err != nil {
			return nil, err
		}
		rt.SetModuleLoader(func(string, string) (string, string, error) { return "", name, nil })
		return showModule(rt, name)
	}, wantSaying},
	{"a Go function's results", `body`, func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
		if err := rt.Set("several", func() (a, b, c, d, e, f, g, h, i any) {
			l := sayingList(v)
			return l[0], l[1], l[2], l[3], l[4], l[5], l[6], l[7], l[8]
		}); err != nil {
			return nil, err
		}
		got, err := rt.Eval("several()")
		if err != nil {
			return nil, err
		}
		return showSaying(rt, got)
	}, wantSayingIn},
	{"Value.Call", `body`, func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
		list, err := rt.Eval("(...a) => a")
		if err != nil {
			return nil, err
		}
		got, err := list.Call(sayingList(v)...)
		if err != nil {
			return nil, err
		}
		return showSaying(rt, got)
	}, wantSaying},
	{"Value.New", `body`, func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
		class, err := rt.Eval("(class { constructor(...a) { this.a = a } })")
		if err != nil {
			return nil, err
		}
		o, err := class.New(sayingList(v)...)
		if err != nil {
			return nil, err
		}
		got, err := o.Get("a")
		if err != nil {
			return nil, err
		}
		return showSaying(rt, got)
	}, wantSaying},
	{"Promise.Reject", `body`, func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
		p := rt.NewPromise()
		if err := p.Reject(sayingList(v)); err != nil {
			return nil, err
		}
		return showReason(rt, p)
	}, wantSayingIn},
	{"Promise.RejectError", `body`, func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
		p := rt.NewPromise()
		p.RejectError(saying{&v})
		return showReason(rt, p)
	}, `"said"`},
	{"Runtime.RunJobs", `body`, func(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
		ran := ""
		rt.EnqueueJob(func() { ran = saying{&v}.String() })
		err := rt.RunJobs()
		return ran, err
	}, "said"},
}

// A saying is a map's key, and an error, whose text a script gives.
type saying struct{ body *quickjs.Value }

func (s saying) String() string {
	if _, err := s.body.Call(0); err != nil {
		return err.Error()
	}
	return "said"
}

func (s saying) Error() string { return s.String() }

// sayingList is a list of what a conversion makes objects of, with keys and an error that
// run a script in between, one of them three lists down and one in a structure. What was
// made last may lie on the stack still, so that before each there are several.
func sayingList(body quickjs.Value) []any {
	k := saying{&body}
	some := func(n int) any { return map[string]int{"n": n} }
	return []any{some(1), some(2), some(3), some(4), error(k),
		[]any{some(5), some(6), some(7), some(8), map[string]any{"in": []any{some(9), some(10), some(11), some(12), map[saying]int{k: 13}}}},
		struct{ In any }{[]any{some(14), some(15), some(16), some(17), &struct{ In map[saying]int }{map[saying]int{k: 18}}}},
		map[struct{ S saying }]int{{k}: 19}, some(20)}
}

const wantSaying = `[{"n":1},{"n":2},{"n":3},{"n":4},"said",[{"n":5},{"n":6},{"n":7},{"n":8},{"in":[{"n":9},{"n":10},{"n":11},{"n":12},{"said":13}]}],` +
	`{"In":[{"n":14},{"n":15},{"n":16},{"n":17},{"In":{"said":18}}]},{"{said}":19},{"n":20}]`

// Within a list an error is what its fields are.
var wantSayingIn = strings.Replace(wantSaying, `"said",`, `{},`, 1)

func showSaying(rt *quickjs.Runtime, v quickjs.Value) (any, error) {
	show, err := rt.Eval(`(v => JSON.stringify(v, (k, v) => typeof v.message == "string" ? v.message : v))`)
	if err != nil {
		return nil, err
	}
	return show.Call(v)
}

func showReason(rt *quickjs.Runtime, p *quickjs.Promise) (any, error) {
	_, err := p.Value().Await(context.Background())
	var e *quickjs.Error
	if !errors.As(err, &e) {
		return nil, fmt.Errorf("a promise rejected gave %v", err)
	}
	show, err := rt.Eval(`(v => JSON.stringify(v instanceof Error ? v.message : v))`)
	if err != nil {
		return nil, err
	}
	return show.Call(e.Value())
}

func showModule(rt *quickjs.Runtime, name string) (any, error) {
	nth, err := rt.Eval(`globalThis.shown = (globalThis.shown ?? 0) + 1`)
	if err != nil {
		return nil, err
	}
	if _, err := rt.EvalModule("shows"+nth.String(), `import * as ns from "`+name+`"; globalThis.said = Object.values(ns)`); err != nil {
		return nil, err
	}
	return showSaying(rt, mustGet(rt, "said"))
}

func mustGet(rt *quickjs.Runtime, name string) quickjs.Value {
	v, err := rt.Get(name)
	if err != nil {
		panic(err)
	}
	return v
}

// TestEntriesKeepWhatTheyHave calls each entry that may run a script with one that
// drops what the entry was given and has both collectors run: Go's twice, by which
// the host's own Values are gone where the call was their last use. What dies is
// overwritten, and every safepoint collects.
func TestEntriesKeepWhatTheyHave(t *testing.T) {
	// Serial: collects Go's memory.
	for _, c := range scriptEntries {
		t.Run(c.name, func(t *testing.T) {
			// Serial: collects Go's memory.
			rt := newStressed(t)
			mustEval(t, rt, `function body(o) { if (o) for (const k of Object.keys(o)) delete o[k]; churn(); gogc(); churn() }`)
			for range 3 {
				made := make(chan quickjs.Value, 1)
				go func() { // whose stack no collection reads
					v, err := rt.Eval(c.src)
					if err != nil {
						t.Error(err)
					}
					made <- v
				}()
				got, err := c.call(rt, <-made)
				if err != nil {
					t.Fatal(err)
				}
				if s := fmt.Sprint(got); s != c.want {
					t.Fatalf("gives %s, want %s", s, c.want)
				}
			}
		})
	}
}

// TestEntriesLeaveNoGarbage: a script that an entry runs may be a program, whose
// garbage goes as it does anywhere, and does not stay until the call is done.
func TestEntriesLeaveNoGarbage(t *testing.T) {
	t.Parallel()
	for _, c := range scriptEntries {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New()
			defer rt.Close()
			h := apitest.Heap(rt)
			if !h.ScansStack() {
				t.Skip("no collection is made under an engine's function where no stack is read")
			}
			most, bodies := uint64(0), 0
			if err := rt.Set("look", func() { most = max(most, h.MemoryStats().CommittedHeapBytes) }); err != nil {
				t.Fatal(err)
			}
			if err := rt.Set("begin", func() { bodies++ }); err != nil {
				t.Fatal(err)
			}
			many := 1_000_000
			if h.Forced() {
				many /= 100 // whose garbage goes, however it would else: what is asked is the answer
			}
			mustEval(t, rt, fmt.Sprintf("var many = %d", many)+`
				function body() { begin(); let g; for (let i = 0; i < many; i++) { g = [i]; if (i % 1e5 == 0) look() } look(); many = 1 }`)
			v, err := rt.Eval(c.src)
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.call(rt, v)
			if err != nil {
				t.Fatal(err)
			}
			if s := fmt.Sprint(got); s != c.want {
				t.Errorf("gives %s, want %s", s, c.want)
			}
			if bodies == 0 {
				t.Error("no script ran")
			}
			t.Logf("%d MB at most", most>>20)
			if most > 24<<20 { // a million arrays are 56 MB
				t.Errorf("the engine's heap came to %d bytes, want less than %d", most, 24<<20)
			}
		})
	}
}
