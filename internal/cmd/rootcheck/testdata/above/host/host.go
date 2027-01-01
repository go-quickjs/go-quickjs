// Package host enters the engine as the public API does. A line's want says that
// the check reports the variable there: it is in none of the entry's frames, and
// a collection in the entry does not read it.
package host

import "github.com/go-quickjs/go-quickjs/internal/cmd/rootcheck/testdata/above/engine"

type Runtime struct{ rt *engine.Runtime }

func (r *Runtime) enterHost(audited bool, g *engine.Guard) { r.rt.EnterGuard(audited, g) }

// Call is a public method.
func (r *Runtime) Call() {
	var g engine.Guard
	r.enterHost(true, &g)
	defer g.Exit()
	engine.Use(r.rt.Make())
}

func (r *Runtime) OverAnEntry() {
	v := r.rt.Make() // want
	r.Call()
	engine.Use(v)
}

func (r *Runtime) OverAnEntryFurtherIn() {
	v := r.rt.Make() // want
	r.calls()
	engine.Use(v)
}

func (r *Runtime) calls() { r.Call() }

func (r *Runtime) AsAnArgument() { r.given(r.rt.Make()) }

func (r *Runtime) given(v engine.Value) { // want
	r.Call()
	engine.Use(v)
}

func (r *Runtime) OverTheHosts(f func()) {
	v := r.rt.Make() // want
	f()
	engine.Use(v)
}

func (r *Runtime) OnItsOwn() {
	go func() {
		v := r.rt.Make() // want
		r.Call()
		engine.Use(v)
	}()
}

func (r *Runtime) AfterTheEntry() {
	var g engine.Guard
	r.enterHost(true, &g)
	v := r.rt.Make() // want
	g.Exit()
	r.Call()
	engine.Use(v)
}

func (r *Runtime) BeforeItsOwn() {
	v := r.rt.Make() // want
	var g engine.Guard
	r.enterHost(true, &g)
	defer g.Exit()
	engine.Use(v)
}

// given is no name of the host's, and Given gives one all the same; shown has a method
// by which an error is read.
type (
	given struct{ r *Runtime }
	shown struct{ r *Runtime }
	told  struct{ r *Runtime }
	inner struct{ r *Runtime }
)

func (r *Runtime) Given() *given { return &given{r} }

func (g *given) Method() {
	v := g.r.rt.Make() // want
	g.r.Call()
	engine.Use(v)
}

func (r *Runtime) Fails() error { return &shown{r} }

func (s *shown) Error() string {
	v := s.r.rt.Make() // want
	s.r.Call()
	engine.Use(v)
	return ""
}

// Tells gives the host's function one, as an interface.
func (r *Runtime) Tells(f func(interface{ Ask() })) { f(&told{r}) }

func (d *told) Ask() {
	v := d.r.rt.Make() // want
	d.r.Call()
	engine.Use(v)
}

// The engine alone calls what no host is given.
func (i *inner) Method() {
	v := i.r.rt.Make()
	i.r.Call()
	engine.Use(v)
}

// Within its own entry every other is a nested one.
func (r *Runtime) WithinItsOwn(f func()) {
	var g engine.Guard
	r.enterHost(true, &g)
	defer g.Exit()
	v := r.rt.Make()
	r.Call()
	f()
	r.within()
	engine.Use(v)
}

func (r *Runtime) within() {
	v := r.rt.Make()
	r.Call()
	engine.Use(v)
}

func (r *Runtime) WithinAUse() {
	r.rt.BeginUse()
	defer r.rt.EndUse()
	v := r.rt.Make()
	r.Call()
	engine.Use(v)
}

func (r *Runtime) UsedBefore() {
	v := r.rt.Make()
	engine.Use(v)
	r.Call()
}

// What a script calls runs in the script's frame.
func (r *Runtime) UnderAScript() {
	v := r.rt.Make()
	r.rt.Script()
	engine.Use(v)
}
