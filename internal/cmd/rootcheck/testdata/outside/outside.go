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
	r.Collect() // off
	sample.Use(vs...)
}

func heldOffForAWhile(r *sample.Runtime) {
	r.EnterNoGC()
	vs := r.All() // want
	r.Collect()   // off
	r.LeaveNoGC()
	r.Collect()
	sample.Use(vs...)
}

func heldOffToTheEnd(r *sample.Runtime) {
	r.EnterNoGC()
	defer r.LeaveNoGC()
	vs := r.All()
	r.Collect() // off
	sample.Use(vs...)
	within(r)
	withinOften(r) // off
}

func callsWithinOften(r *sample.Runtime) { withinOften(r) }

// It is called where collections are held off, and by itself, alone.
func within(r *sample.Runtime) {
	vs := r.All()
	r.Collect() // off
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

type host struct{ r *sample.Runtime }

// enterHost is the packages' entry: false holds collections off until it exits.
func (h host) enterHost(audited bool) entry {
	if !audited {
		h.r.EnterNoGC()
	}
	return entry{h.r}
}

type entry struct{ r *sample.Runtime }

func (e entry) Exit() { e.r.LeaveNoGC() }

func entryThatHoldsOff(r *sample.Runtime, h Host) {
	g := host{r}.enterHost(false)
	defer g.Exit()
	r.Collect()  // off
	_ = h.Name() // off
	_ = h.Name() // noscript: a sample's
}

func entryThatHoldsOffAText(r *sample.Runtime, x any) {
	g := host{r}.enterHost(false)
	defer g.Exit()
	_ = fmt.Sprintf("%v", x) // off
	_ = fmt.Sprintf("%T", x) // noscript: %T calls no method of it
}

func entryThatLetsThem(r *sample.Runtime, h Host) {
	g := host{r}.enterHost(true)
	defer g.Exit()
	r.Collect() // noscript: no interface's
	_ = h.Name()
}
