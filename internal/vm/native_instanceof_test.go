//go:build amd64 || arm64

package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// instanceOfKept are constructors, each the global G, whose prototype the
// handlers read at the place an instanceof's site keeps for G's layout
// (propCache.instanceProto).
var instanceOfKept = []struct{ name, setup string }{
	{"a function", "function G() {}"},
	{"a function with keys", "function G() {} G.x = 1; G.y = 2"},
	{"an arrow given a prototype", "var G = () => 1; G.prototype = {}"},
	{"an arrow given one after a key", "var G = () => 1; G.x = 1; G.prototype = {}"},
	{"an arrow given one after keys", "var G = () => 1; G.x = 1; G.y = 2; G.z = 3; G.prototype = {}"},
	{"an arrow given one after many", "var G = () => 1; for (var i = 0; i < 15; i++) G['k' + i] = i; G.prototype = {}"},
	{"a class", "var G = class {}"},
	{"a class with statics", "var G = class { static s = 1; static t() {} }"},
	{"Object", "var G = Object"},
	{"Array", "var G = Array"},
	{"Map", "var G = Map"},
	{"Error", "var G = Error"},
	{"a class one away from a plain one", "class A {} var G = class extends A {}"},
	{"two away", "class A {} class B extends A {} var G = class extends B {}"},
	{"three away, with statics", "class A {} class B extends A { static s = 1 } class C extends B {} var G = class extends C { static s = 1; static t = 2 }"},
	{"a class of a built-in", "var G = class extends Map {}"},
	{"an arrow with keys, then below a class", "var G = () => 1; G.x = 1; G.y = 2; G.prototype = {}; Object.setPrototypeOf(G, class {})"},
}

// instanceOfForms are the bodies of a site, by the operation that does its
// instanceof.
var instanceOfForms = map[bytecode.ROp]string{
	bytecode.RInstanceOf:          "return v instanceof c",
	bytecode.RInstanceOfNext:      "if (v instanceof c) return true; return false",
	bytecode.RGetGlobalInstanceOf: "if (v instanceof G) return true; return false",
}

// TestRegNativeInstanceOfStays holds that a site which keeps its constructor's
// prototype's place answers by it alone, for each constructor of
// instanceOfKept and in each operation's handler: Go is never called, nor is
// Symbol.hasInstance looked up by the site's cache. That way answers natively
// too, so counting calls of Go does not tell the two apart: the cache is
// marked a getter's once it is filled, which only that way looks at, and
// which it leaves to Go.
func TestRegNativeInstanceOfStays(t *testing.T) {
	// Serial: counts the handlers' exits, which are the process's.
	nativeCounting(t)
	for _, c := range instanceOfKept {
		for op, body := range instanceOfForms {
			for mode := range 4 {
				marking, cfg := mode&1 != 0, Config{JIT: mode&2 != 0}
				if cfg.JIT && !jitBuilt {
					continue
				}
				nativeMarking(t, marking)
				r := newTestRuntime(t, cfg.withNative(true))
				r.SetJITWarmUp(0xffff, 0xffff)
				at := fmt.Sprintf("%s, %s, JIT %v, marking %v", c.name, op, cfg.JIT, marking)
				var from, exits [256]int64
				sites := 0
				for name, f := range map[string]func(v Value){
					"kept": func(v Value) {
						cl := r.objFn(v.Object()).closure
						has := false
						for _, w := range cl.reg.rc.Code {
							has = has || w.Op() == op
						}
						if !has {
							t.Errorf("%s: no %s in its site", at, op)
						}
						for i := range cl.closureCode.ic {
							if ic := &cl.closureCode.ic[i]; ic.instanceProto != 0 && ic.instanceProto != siteOwnNames {
								ic.getter = true
								sites++
							}
						}
						from = nativeExitOps(t)
					},
					"done": func(Value) {
						exits = nativeExitOps(t)
					},
				} {
					r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 1, func(_ *Runtime, _ Value, args []Value) (Value, error) {
						f(args[0])
						return Undefined, nil
					})), propWritable|propConfigurable)
				}
				got := stressRun(t, r, c.setup+`
					function site(v, c) { `+body+` }
					var P = G.prototype, late = Object.setPrototypeOf({ a: 1 }, P)
					var vals = [Object.create(P), Object.create(Object.create(P)), late, Object.create(null), 1, "s", undefined, P]
					function all() { var s = ""; for (var i = 0; i < vals.length; i++) s += site(vals[i], G) ? 1 : 0; return s }
					var want = vals.map(v => { for (var o = v; o !== null && typeof o === "object";) if ((o = Object.getPrototypeOf(o)) === P) return 1; return 0 }).join("")
					var wrong = ""
					function run(n) { for (var i = 0; i < n; i++) { var s = all(); if (s !== want) wrong = s + ", want " + want } }
					run(20); kept(site); run(50); done(site); wrong`)
				if got != "" {
					t.Errorf("%s: %s", at, got)
				}
				if sites != 1 {
					countErrorf(t, "%s: %d sites keep the prototype's place, want 1", at, sites)
				}
				for op := range instanceOfForms {
					if n := exits[op] - from[op]; n != 0 {
						countErrorf(t, "%s: Go made %d of 400 (%s)", at, n, op)
					}
				}
				r.Close()
			}
		}
	}
	nativeMarking(t, false)
}
