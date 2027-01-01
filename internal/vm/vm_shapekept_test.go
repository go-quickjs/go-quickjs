package vm

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// sharedFields are the fields that keep a layout for the objects made after, by the
// names askShared has for them, each with a place where the runtime of a test has one.
// Those of the JIT are appended where it is built.
var sharedFields = []sharedField{
	{name: "propCache.next", in: inCaches(func(c *propCache) **shape { return &c.next })},
	{name: "propCache.shape", in: inCaches(func(c *propCache) **shape { return &c.shape })},
	{name: "ctorFast.root", native: true, in: inTemplates(func(cc *closureCode) **shape {
		for i := range cc.regCalls {
			if cf := cc.regCalls[i].ctor; cf != nil && cf.root != nil {
				return &cf.root
			}
		}
		return nil
	})},
	{name: "initCache.to", native: true, in: inTemplates(func(cc *closureCode) **shape {
		if ci := cc.ctorInit; ci != nil && ci.to != nil && ci.to != ci.from {
			return &ci.to
		}
		return nil
	})},
	{name: "funcData.ctorRoot", in: func(r *Runtime) **shape {
		v, _ := r.GetProp(Obj(r.Global()), r.Intern("K"))
		if fd := r.objFn(v.Object()); fd != nil && fd.ctorRoot != nil {
			return &fd.ctorRoot
		}
		return nil
	}},
	{name: "groupsLayout.shape", in: func(r *Runtime) **shape {
		for _, re := range r.regexpCache {
			if a, ok := re.Annex().(*regexpAnnex); ok && a != nil && a.groups != nil && a.groups.shape != nil {
				return &a.groups.shape
			}
		}
		return nil
	}},
	{name: "spreadLayouts.to", in: inSides(func(d *shapeSide) **shape {
		if d.spread != nil {
			return aLayout(d.spread.to[:])
		}
		return nil
	})},
	{name: "restLayout.to", in: inSides(func(d *shapeSide) **shape {
		if d.rest != nil {
			return &d.rest.to
		}
		return nil
	})},
	{name: "programSites.roots", in: inSides(func(d *shapeSide) **shape {
		if d.programs != nil {
			for _, p := range d.programs.byCode {
				if s := aLayout(p.roots); s != nil {
					return s
				}
			}
		}
		return nil
	})},
	{name: "deepAdd.next", in: func(r *Runtime) **shape {
		if r.Realm.deep != nil {
			for i := range r.Realm.deep {
				if e := &r.Realm.deep[i]; e.next != nil {
					return &e.next
				}
			}
		}
		return nil
	}},
	{name: "jsonParser.hints", in: func(r *Runtime) **shape {
		if r.Realm.jsonHints != nil {
			return aLayout(r.Realm.jsonHints[:])
		}
		return nil
	}},
	{name: "shapeTree.roots", in: func(r *Runtime) **shape {
		for i := range r.shapes.roots {
			if r.shapes.roots[i] != nil {
				return &r.shapes.roots[i]
			}
		}
		return nil
	}},
	{name: "shapeTree.poly", in: func(r *Runtime) **shape { return &r.shapes.poly }},
	{name: "arrayRoom.shapeID", plant: func(r *Runtime, own *shape) func() {
		for _, cl := range sharedFieldsFuncs(r) {
			for _, ar := range cl.arraySites() {
				if ar != nil && ar.shapeID != 0 {
					was := ar.shapeID
					ar.shapeID = own.recordID
					return func() { ar.shapeID = was }
				}
			}
		}
		return nil
	}},
}

// sharedField is a field, and the first place of it in r that has a layout, if any; or
// plant has such a place keep own, and what it is gives the place back what it had.
// native says that the native handlers have to be there for one.
type sharedField struct {
	name   string
	in     func(r *Runtime) **shape
	plant  func(r *Runtime, own *shape) func()
	native bool
}

func aLayout(of []*shape) **shape {
	for i := range of {
		if of[i] != nil {
			return &of[i]
		}
	}
	return nil
}

func inTemplates(f func(cc *closureCode) **shape) func(r *Runtime) **shape {
	return func(r *Runtime) **shape {
		for _, cl := range sharedFieldsFuncs(r) {
			if s := f(cl.closureCode); s != nil {
				return s
			}
		}
		return nil
	}
}

// sharedFieldsFuncs are the closures of the functions sharedFieldsSrc leaves in globals,
// whose templates a look comes by. One of those the script made before may be alive
// yet, by a word on the goroutine's stack, where no look comes by it.
func sharedFieldsFuncs(r *Runtime) (of []*closure) {
	for _, name := range []string{"A", "B", "C", "D", "K", "add", "lit", "copy", "into", "rest", "named", "put", "run"} {
		if v, _ := r.GetProp(Obj(r.Global()), r.Intern(name)); v.IsObject() {
			if fd := r.objFn(v.Object()); fd != nil && fd.closure != nil {
				of = append(of, fd.closure)
			}
		}
	}
	return of
}

// inCaches has f give a field of the first property site that adds a property.
func inCaches(f func(c *propCache) **shape) func(r *Runtime) **shape {
	return inTemplates(func(cc *closureCode) **shape {
		for i := range cc.ic {
			if c := &cc.ic[i]; c.next != nil && c.next != setterNext {
				return f(c)
			}
		}
		return nil
	})
}

func inSides(f func(d *shapeSide) **shape) func(r *Runtime) **shape {
	return func(r *Runtime) **shape {
		for _, s := range r.shapeTable {
			if s != nil && !s.recordDead && s.side != nil {
				if at := f(s.side); at != nil {
					return at
				}
			}
		}
		return nil
	}
}

// sharedFieldsSrc has the runtime keep a layout in each of sharedFields, and keeps the
// objects that have the layouts: the collection before the look lets go of others.
const sharedFieldsSrc = `{
class A { constructor(a) { this.a = a } }
class B extends A { constructor(a) { super(a); this.b = a } }
class C extends B { constructor(a) { super(a); this.c = a } }
class D extends C { constructor(a) { super(a); this.d = a } }
function K(a, b) { this.x = a; this.y = b; this.x = b }
function add(o, k) { o[k] = 1; return o }
function lit(i) { return {p: i, q: 2} }
function copy(o) { return {...o, z: 1} }
function into(t, o) { return {t, ...o} }
function rest(o) { let {p, ...left} = o; return left }
function named(s) { return /a(?<g>b)/.exec(s).groups }
function put(o) { o.one = 1; return o }
Object.assign(globalThis, {A, B, C, D})
globalThis.run = function () {
	var keep = globalThis.kept = []
	for (var i = 0; i < 300; i++) {
		keep.push(new K(i, i), new A(i), new D(i), lit(i), copy(lit(i)), into(i, lit(i)), rest(lit(i)), named("ab"), function () { return i }, [i, 2])
		keep.push(...JSON.parse('[{"m": 1, "n": 2}, {"m": 3, "n": 4}]'))
		keep.push(add({}, "k" + i % 40), put({["w" + i % 30]: 1}), put(Object.create(null)))
	}
	look()
}
run()
}`

// Each field that keeps a layout for objects made later is asked, by a heap that
// verifies itself, whether objects share it: a layout that is one object's own is found
// in any of them, in whichever tier has one there.
func TestSharedLayoutsAreVerified(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	native, met := false, map[string]bool{}
	t.Cleanup(func() {
		for _, f := range sharedFields {
			if !met[f.name] && (native || !f.native) {
				t.Errorf("no tier keeps a layout in %s", f.name)
			}
		}
	})
	for _, tier := range layoutTiers {
		t.Run(tier.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, tier.cfg)
			r.heap.SetChecks(heap.Checks{}) // a collection before the look empties the caches
			r.heap.SetSteps(heap.StepMode{})
			if tier.set != nil {
				tier.set(r)
			}
			r.SetEvaluator(captureEvaluator)
			// What the runtime keeps is looked at in the turn that fills it: past its end
			// some of the tables are put away.
			looks := 0
			look := r.NewFunction("look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
				if looks++; looks == 2 {
					had := lookAtSharedFields(t, r)
					mu.Lock()
					defer mu.Unlock()
					native = native || r.runNative
					for _, name := range had {
						met[name] = true
					}
				}
				return Undefined, nil
			})
			if err := r.SetProp(Obj(r.Global()), r.Intern("look"), look); err != nil {
				t.Fatal(err)
			}
			fn := compileForTest(t, sharedFieldsSrc)
			for range 2 {
				if _, err := RunProgram[struct{}](r, fn); err != nil {
					t.Fatal(err)
				}
			}
			if looks != 2 {
				t.Errorf("%d looks", looks)
			}
		})
	}
}

// lookAtSharedFields has each of sharedFields that has a layout keep one that is one
// object's own for a look of the heap's, which has to say so, and is their names.
func lookAtSharedFields(t *testing.T, r *Runtime) (had []string) {
	r.heap.CollectMajor()
	r.heap.VerifyHeap()
	own := newUniqueShape(r.shapes, 0, nil, nil)
	for _, f := range sharedFields {
		plant, said := f.plant, ""
		if plant == nil {
			plant = func(r *Runtime, own *shape) func() {
				at := f.in(r)
				if at == nil {
					return nil
				}
				was := *at
				*at = own
				return func() { *at = was }
			}
		}
		back := plant(r, own)
		if back == nil {
			continue
		}
		had = append(had, f.name)
		func() {
			defer func() { said = fmt.Sprint(recover()) }()
			r.heap.VerifyHeap()
		}()
		back()
		if !strings.Contains(said, f.name+" keeps the layout") {
			t.Errorf("a layout that is one object's own in %s: the heap says %q", f.name, said)
		}
	}
	r.heap.VerifyHeap()
	return had
}
