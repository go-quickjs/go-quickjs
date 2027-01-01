// Package public is taken for one that the host can import: what it may give, set or make of
// it is code of the host's, whatever functions of the module's come to the same places.
package public

type Value uint64

type Runtime struct{ stack []Value }

//go:noinline
func (r *Runtime) collect() {}

func (r *Runtime) make() Value { return Value(len(r.stack)) }

func use(vs ...Value) {}

func isQuiet() {}

func (r *Runtime) Given(f func()) {
	v := r.make() // want
	f()
	use(v)
}

func byAFunctionOfTheModules(r *Runtime) { r.Given(isQuiet) }

type Config struct {
	OnEnd func()
	onEnd func()
}

func theModules() Config { return Config{OnEnd: isQuiet, onEnd: isQuiet} }

func byAFieldOfTheHosts(r *Runtime, c *Config) {
	v := r.make() // want
	c.OnEnd()
	use(v)
	w := r.make()
	c.onEnd()
	use(w)
}

var Hook, hook func() = isQuiet, isQuiet

func byAVariableOfTheHosts(r *Runtime) {
	v := r.make() // want
	Hook()
	use(v)
	w := r.make()
	hook()
	use(w)
}

func (r *Runtime) Passes(f func()) { r.passedOn(f) }

func (r *Runtime) passedOn(f func()) {
	v := r.make() // want
	f()
	use(v)
}

// Loader is one that the host may have a type for, and sealed one that it cannot.
type (
	Loader interface{ Load() }
	Sealed interface{ load() }
	own    struct{}
)

func (own) Load() {}
func (own) load() {}

func byAnInterfaceOfTheHosts(r *Runtime, l Loader, s Sealed) {
	v := r.make() // want
	l.Load()
	use(v)
	w := r.make()
	s.load()
	use(w)
}

type inner struct{}

// The host has no inner to call it on.
func (inner) Given(r *Runtime, f func()) {
	v := r.make()
	f()
	use(v)
}

func byAnInner(r *Runtime) { inner{}.Given(r, isQuiet) }
