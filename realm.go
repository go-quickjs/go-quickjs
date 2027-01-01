package quickjs

import (
	"context"
	"errors"
	"runtime"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// Realm is a realm of a Runtime: a global object and a set of built-ins of its
// own, which code evaluated in it sees.
//
// A Runtime has the realm it was made with, which its own methods evaluate in,
// and may make more. They share everything else -- the call stack, the job
// queue, the module loader, the symbols -- so a value made in one realm can be
// handed to code in another, as an ordinary Value of the same Runtime. A
// function runs in the realm it was made in, whoever calls it: what it makes,
// what it throws and the global object it falls back to are its realm's. An
// array from another realm is not an instance of this realm's Array, as in a
// browser an array from another frame is not.
type Realm struct {
	// The engine's realm lives as long as root is reachable, so every method that
	// uses it keeps its Realm alive until it is done (TestRealmMethodsKeepRealm).
	rt    *Runtime
	realm *vm.Realm
	root  *heap.RootCell
}

// NewRealm makes a realm with its own global object and built-ins. The host's
// globals -- whatever Set added to the runtime's own realm -- are not in it
// until they are set on it too.
func (r *Runtime) NewRealm(opts ...RealmOption) (_ *Realm, err error) {
	var g vm.EntryGuard
	ok := r.enterHost(false, &g)
	if !ok {
		return nil, r.closedOrInitErr()
	}
	defer g.ExitTo(&err)
	var c realmConfig
	for _, o := range opts {
		o(&c) // noscript: an option of this package, which notes what it was given
	}
	if c.sandbox != nil {
		if c.sandbox.closed() {
			g.Complete()
			return nil, c.sandbox.closedErr()
		}
		if c.sandbox.rt != r.rt || !c.sandbox.v.IsObject() {
			g.Complete()
			return nil, errors.New("quickjs: a realm's sandbox must be an object of its runtime")
		}
	}
	vmRealm, root := r.rt.NewHostRealm()
	re := &Realm{rt: r, realm: vmRealm, root: root}
	if c.sandbox != nil {
		r.rt.Contextify(re.realm, c.sandbox.v.Object())
	}
	g.Complete()
	return re, nil
}

// RealmOption configures NewRealm.
type RealmOption func(*realmConfig)

type realmConfig struct {
	sandbox *Value
}

// WithSandbox makes the realm a context of sandbox, an object of the runtime,
// as node:vm's createContext does: the realm's global names are the
// sandbox's properties first, and then the realm's own built-ins, and what a
// script of the realm declares globally becomes a property of the sandbox.
func WithSandbox(sandbox Value) RealmOption {
	return func(c *realmConfig) { c.sandbox = &sandbox }
}

// RunProgram runs a compiled program as a script of the realm, as
// Runtime.RunProgram does in the runtime's own realm.
func (re *Realm) RunProgram(p *Program) (Value, error) {
	return re.RunProgramContext(context.Background(), p)
}

// RunProgramContext is RunProgram with cancellation. Called from inside a
// running script -- by a Go function the script called -- it leaves the job
// queue to that script, and a ctx of its own that ends stops this run alone:
// it returns an error wrapping ctx's, and the script runs on.
func (re *Realm) RunProgramContext(ctx context.Context, p *Program) (Value, error) {
	defer runtime.KeepAlive(re)
	r := re.rt
	if err := r.closedOrInitErr(); err != nil {
		return Value{}, err
	}
	if p == nil {
		return Value{}, errors.New("quickjs: RunProgram of a nil *Program")
	}
	return r.guarded(func() (Value, error) {
		fn, err := p.code(r)
		if err != nil {
			return Value{}, err
		}
		return r.runCode(ctx, re.realm, fn, !p.debugged(r))
	})
}

// Global returns the realm's global object.
func (re *Realm) Global() Value {
	defer runtime.KeepAlive(re)
	if re.rt.closed {
		return Value{}
	}
	re.rt.rt.BeginUse()
	defer re.rt.rt.EndUse()
	return wrapValue(re.rt.rt, vmObj(re.realm.Global()))
}

// Eval runs src as a script of the realm, returning its completion value, as
// Runtime.Eval does for the runtime's own realm.
func (re *Realm) Eval(src string) (Value, error) {
	return re.EvalFileContext(context.Background(), "<eval>", src)
}

// EvalFileContext runs src as a script of the realm called name in stack
// traces, stopping when ctx is done, as Runtime.EvalFileContext does for the
// runtime's own realm.
func (re *Realm) EvalFileContext(ctx context.Context, name, src string) (Value, error) {
	defer runtime.KeepAlive(re)
	return re.rt.evalIn(ctx, re.realm, name, src)
}

// Set defines a global of the realm, converting v as Runtime.Set does. A Go
// function becomes a function of this realm, so what it throws is this realm's
// errors.
func (re *Realm) Set(name string, v any) (err error) {
	defer runtime.KeepAlive(re)
	r := re.rt
	var g vm.EntryGuard
	ok := r.enterHost(true, &g)
	if !ok {
		return r.closedOrInitErr()
	}
	defer g.ExitTo(&err)
	r.rt.InRealm(re.realm, func() {
		var val vm.Value
		if val, err = r.encode(v); err == nil {
			err = r.wrapError(r.rt.DefineProp(re.realm.Global(), r.rt.Intern(name), val))
		}
	})
	g.Complete()
	return err
}
