// Package outside uses package sample as the packages around the engine use the
// engine's: code of a host's may run where it is called, and may collect. A
// line's want says what the check reports there, as in package sample.
package outside

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/cmd/rootcheck/testdata/sample"
)

func overACollection(r *sample.Runtime) {
	vs := r.All() // want
	r.Collect()
	sample.Use(vs...)
}

// Host is what a host implements.
type Host interface{ Name() string }

func overAHostsMethod(r *sample.Runtime, h Host) {
	vs := r.All() // want
	_ = h.Name()
	sample.Use(vs...)
}

func overAHostsFunction(r *sample.Runtime, h struct{ F func() }) {
	vs := r.All() // want
	h.F()
	sample.Use(vs...)
}

// Printing a value calls its String.
func overAHostsText(r *sample.Runtime, x any) {
	vs := r.All() // want
	_ = fmt.Sprint(x)
	sample.Use(vs...)
}

func overAText(r *sample.Runtime, n int) {
	vs := r.All()
	_ = fmt.Sprintf("%d", 1)
	sample.Use(vs...)
}

func heldOff(r *sample.Runtime) {
	r.EnterNoGC()
	defer r.LeaveNoGC()
	vs := r.All()
	r.Collect()
	sample.Use(vs...)
}

func heldOffForAWhile(r *sample.Runtime) {
	r.EnterNoGC()
	vs := r.All() // want
	r.Collect()
	r.LeaveNoGC()
	r.Collect()
	sample.Use(vs...)
}

type making struct{ r *sample.Runtime }

func startMaking(r *sample.Runtime) making { r.EnterNoGC(); return making{r} }
func (m making) end()                      { m.r.LeaveNoGC() }

func heldOffToTheEnd(r *sample.Runtime) {
	defer startMaking(r).end()
	vs := r.All()
	r.Collect()
	sample.Use(vs...)
	within(r)
	withinOften(r)
}

func heldOffInABranch(r *sample.Runtime, x bool) {
	if x {
		defer startMaking(r).end()
	}
	vs := r.All() // want
	r.Collect()
	sample.Use(vs...)
	withinOften(r)
}

// It is called where collections are held off, and by itself, alone.
func within(r *sample.Runtime) {
	vs := r.All()
	r.Collect()
	sample.Use(vs...)
	within(r)
}

func withinOften(r *sample.Runtime) {
	vs := r.All() // want
	r.Collect()
	sample.Use(vs...)
}

func bare(x any) {
	sample.Bare = func(any) sample.Value { return 0 }
	sample.Use(sample.Bare(x)) // bare
	f := sample.Bare           // bare
	sample.Use(f(x))
}
