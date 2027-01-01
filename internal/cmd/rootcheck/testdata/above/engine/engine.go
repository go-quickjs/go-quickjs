// Package engine is what package host enters.
package engine

type Value uint64

type Runtime struct {
	depth int
	Calls func()
}

type Guard struct{ r *Runtime }

//go:noinline
func (r *Runtime) EnterGuard(audited bool, g *Guard) { r.depth++; g.r = r }

//go:noinline
func (g *Guard) Exit() { g.r.depth-- }

//go:noinline
func (r *Runtime) BeginUse() { r.depth++ }

//go:noinline
func (r *Runtime) EndUse() { r.depth-- }

//go:noinline
func (r *Runtime) Make() Value { return Value(r.depth) }

// Script makes a frame, in which it calls the host.
//
//go:noinline
func (r *Runtime) Script() { r.Calls() }

//go:noinline
func Use(v Value) {}
