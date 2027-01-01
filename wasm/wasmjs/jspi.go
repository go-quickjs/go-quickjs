//go:build quickjs_wasm

package wasmjs

import (
	"context"
	"errors"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
	"github.com/go-quickjs/go-quickjs/wasm/internal/engine"
	"github.com/go-quickjs/go-quickjs/wasm/internal/module"
)

// The JS Promise Integration: WebAssembly.promising runs an export on a
// stack of its own, which an import WebAssembly.Suspending wraps can
// suspend until a promise settles, the promising call returning a promise
// of the export's result meanwhile.
//
// A promising call's wasm runs on a goroutine of its own. Script runs only
// on the runtime's goroutine, which services the wasm goroutine's calls out
// -- every import it calls, every suspension -- over channels, and is
// blocked while wasm runs: exactly one of the two runs at a time. A
// suspension leaves the wasm goroutine waiting for its reply, and the
// runtime's goroutine free to return the promise and run other script; a
// reaction to the promise the suspension waits for replies, and services
// the stack again until it next suspends or ends.
//
// A suspended stack whose promise never settles would keep its goroutine,
// and what the goroutine reaches -- the runtime among it -- for good. It is
// cancelled once it can never resume: when nothing holds the reactions that
// would resume it, which the collector finds, and when the runtime closes,
// which waits for every stack's goroutine to end. A cancelled stack's calls
// out fail, its wasm stops at its next poll, and its goroutine returns
// without touching the runtime.

// jspiState is the namespace's state of the promising calls.
type jspiState struct {
	// current is the stack whose calls out the runtime's goroutine is
	// servicing now, nil if none.
	current *jspiStack

	// mu guards live, the lives of the stacks whose goroutines have not
	// ended, which the runtime's closing ends: the goroutines' ends come
	// from those goroutines.
	mu   sync.Mutex
	live map[*stackLife]struct{}
	// hooked records that the runtime's closing has been asked to end the
	// stacks.
	hooked bool
}

// stackLife is a stack's goroutine, as what cancels it sees it.
type stackLife struct {
	once     sync.Once
	canceled chan struct{}
	// ended is closed as the goroutine's last act, its call of wasm
	// returned: nothing but its own return follows.
	ended chan struct{}
}

// cancel tells the stack it can never resume. It is safe to call more than
// once, from any goroutine.
func (l *stackLife) cancel() { l.once.Do(func() { close(l.canceled) }) }

// started records a stack's goroutine about to start, and has the runtime's
// closing end it. It runs on the runtime's goroutine.
func (j *jspiState) started(qrt any, l *stackLife) {
	if !j.hooked {
		if q, ok := qrt.(*quickjs.Runtime); ok {
			q.OnClose(j.closeAll) // gcroot: the api has it, which is traced
		}
		j.hooked = true
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.live == nil {
		j.live = map[*stackLife]struct{}{}
	}
	j.live[l] = struct{}{}
}

// ended records a stack's goroutine about to return: its last act.
func (j *jspiState) ended(l *stackLife) {
	j.mu.Lock()
	delete(j.live, l)
	j.mu.Unlock()
	close(l.ended)
}

// closeAll cancels every stack left, when the runtime closes, and waits
// for the last act of each one's goroutine (stackLife's ended), after which
// it touches nothing of the runtime's. The goroutine itself may be a moment
// longer in returning.
func (j *jspiState) closeAll() {
	j.mu.Lock()
	live := j.live
	j.live = nil
	j.mu.Unlock()
	for l := range live {
		l.cancel()
	}
	for l := range live {
		<-l.ended
	}
}

// jspiStack is a promising call's stack, as the runtime's goroutine sees
// it.
type jspiStack struct {
	a      *api
	sig    *module.FuncType
	result *vm.HostPromise
	// toJS carries the wasm goroutine's calls out and its end; toWasm the
	// replies to them.
	toJS   chan stackMsg
	toWasm chan error
	// jsFrames counts the calls into wasm script running on this stack's
	// behalf has made and that are running, which a suspension cannot
	// suspend through.
	jsFrames int
	// act is the call's activation: the frames its trace gives while it
	// runs, and those a trap left.
	act *activation
	// handle is what the reactions waiting on a suspension hold: once
	// nothing does, the stack can never resume, and its goroutine is ended.
	handle *stackHandle
}

// stackHandle is held by what may resume a stack; its collection cancels
// the stack.
type stackHandle struct{ s *jspiStack }

// stackMsg is a message from a stack's wasm goroutine.
type stackMsg struct {
	// run is an import to call on the runtime's goroutine.
	run func() error
	// suspend is a call of a suspending import.
	suspend *suspension
	// done is the end of the call, with its results or what stopped it.
	done    bool
	results []engine.Val
	err     error
	// panicked is a panic of the stack's goroutine, which the runtime's
	// goroutine panics with where it handles the stack's calls.
	panicked *vm.Unwound
}

// suspension is a call of a suspending import: the function, wasm's
// arguments and where its results go.
type suspension struct {
	callable vm.Value
	sig      *module.FuncType
	args     []engine.Val
	results  []engine.Val
}

// stackContext is the context wasm runs under on a stack's goroutine. Its
// stack's runtime is the runtime of the goroutine blocked servicing it.
type stackContext struct {
	r        *vm.Runtime
	toJS     chan stackMsg
	toWasm   chan error
	canceled chan struct{}
	// leave takes the call from those the collector walks: it will not go
	// on, and ends beside the runtime's goroutine.
	leave func()
}

func (*stackContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *stackContext) Done() <-chan struct{}     { return c.canceled }

// Value answers stackKey with the context itself: the context a host
// function is given is made from the call's, so the host finds the stack
// it runs on through Value (stackOf).
func (c *stackContext) Value(key any) any {
	if key == (stackKey{}) {
		return c
	}
	return nil
}

type stackKey struct{}

// stackOf returns the stack the context of a host function's call runs on,
// or nil.
func stackOf(ctx context.Context) *stackContext {
	sc, _ := ctx.Value(stackKey{}).(*stackContext)
	return sc
}

// Err reports why the runtime has been stopped, while its goroutine is
// blocked servicing this one.
func (c *stackContext) Err() error {
	select {
	case <-c.canceled:
		return errStackCanceled
	default:
	}
	if vm.HostDebugWaits(c.r) {
		// A debugger's work runs script, on the runtime's goroutine alone.
		r := c.r
		return c.callOut(stackMsg{run: func() error { return vm.HostCheckInterrupt(r) }})
	}
	return vm.HostCheckInterruptInside(c.r)
}

var errStackCanceled = errors.New("wasmjs: the suspended call can never resume")

// callOut has the runtime's goroutine handle m, and returns its reply.
func (c *stackContext) callOut(m stackMsg) error {
	select {
	case c.toJS <- m:
	case <-c.canceled:
		c.leave()
		return errStackCanceled
	}
	select {
	case err := <-c.toWasm:
		return err
	case <-c.canceled:
		c.leave()
		return errStackCanceled
	}
}

// suspendingData is what a WebAssembly.Suspending carries.
type suspendingData struct {
	fn vm.Value
}

func (a *api) suspendingOf(v vm.Value) *suspendingData {
	d, _ := vm.HostData(a.rt, v).(*suspendingData)
	return d
}

// newSuspending is new WebAssembly.Suspending(function).
func (a *api) newSuspending(rt *vm.Runtime, this vm.Value, args []vm.Value) (vm.Value, error) {
	t := a.thrower("WebAssembly.Suspending()")
	if !rt.Constructing() {
		return vm.Undefined, t.typeError("WebAssembly.Suspending must be invoked with 'new'")
	}
	// The prototype is new.target's to read, but the object is a
	// Suspending's whatever it is.
	if _, err := a.newTargetProto(rt); err != nil {
		return vm.Undefined, err
	}
	fn := arg(args, 0)
	if !rt.IsCallable(fn) || !fn.IsObject() {
		return vm.Undefined, t.typeError("Argument 0 must be a function")
	}
	if s, ok := vm.HostSlot(rt, fn).(*funcSlot); ok && s != nil {
		return vm.Undefined, t.typeError("Argument 0 must not be a WebAssembly function")
	}
	return vm.Obj(vm.HostObject(rt, a.suspendingProto, &suspendingData{fn: fn})), nil
}

// promising is WebAssembly.promising(function).
func (a *api) promising(rt *vm.Runtime, this vm.Value, args []vm.Value) (vm.Value, error) {
	t := a.thrower("WebAssembly.promising()")
	fn := arg(args, 0)
	if !rt.IsCallable(fn) || !fn.IsObject() {
		return vm.Undefined, t.typeError("Argument 0 must be a function")
	}
	s, ok := vm.HostSlot(rt, fn).(*funcSlot)
	if !ok {
		return vm.Undefined, t.typeError("Argument 0 must be a WebAssembly exported function")
	}
	f := s.fn
	ps := &funcSlot{fn: f, promising: true, a: a}
	o := rt.NewFunc(strconv.FormatUint(uint64(f.Index), 10), len(f.Sig.Params),
		func(rt *vm.Runtime, this vm.Value, args []vm.Value) (vm.Value, error) {
			return a.callPromising(ps, args)
		})
	vm.HostSetSlot(rt, o, ps)
	return vm.Obj(o), nil
}

// callPromising calls fs's function on a stack of its own and returns the
// promise of its result. Until the call suspends or ends, it is one of
// fs's running calls, whose wasm frames a stack trace shows.
func (a *api) callPromising(fs *funcSlot, args []vm.Value) (vm.Value, error) {
	f := fs.fn
	sig := f.Sig
	if !jsCompatible(sig) {
		return vm.Undefined, a.rt.ThrowTypeError("%s", msgJSType)
	}
	defer a.unhold(len(a.held))
	vals := make([]engine.Val, len(sig.Params))
	for i, t := range sig.Params {
		v, err := a.toWasm(arg(args, i), t)
		if err != nil {
			return vm.Undefined, err
		}
		vals[i] = v
		a.hold(v.R)
	}
	act := &activation{}
	fs.calls = append(fs.calls, act)
	defer func() {
		fs.calls[len(fs.calls)-1] = nil
		fs.calls = fs.calls[:len(fs.calls)-1]
	}()
	s := &jspiStack{a: a, sig: sig, result: a.rt.NewHostPromise(), // gcroot: a channel of its has a message only while both goroutines are at it
		toJS: make(chan stackMsg), toWasm: make(chan error), act: act}
	life := &stackLife{canceled: make(chan struct{}), ended: make(chan struct{})}
	ctx := &stackContext{r: a.rt, toJS: s.toJS, toWasm: s.toWasm, canceled: life.canceled, // gcroot: it has the stack's channels, as s
		leave: func() { a.calls.Leave(&act.trace) }}
	s.handle = &stackHandle{s: s}
	// Once nothing can resume the stack, its goroutine is told so and ends.
	runtime.AddCleanup(s.handle, (*stackLife).cancel, life)
	a.jspi.started(a.qrt, life)
	go func() { // gcroot: it has the stack's channels, as s
		defer a.jspi.ended(life)
		defer func() {
			// A panic of the stack's own -- the engine's -- is the
			// runtime's, which would have run the call: handed to its
			// goroutine, which records it with this goroutine's stack and
			// panics with its value (service), rather than end the
			// process. The script's frames below the promising call are
			// unwound then (vm.Unwound).
			// Of a stack nothing can resume any more, none is left to tell
			// but a test (hostaccess.Lost).
			if p := recover(); p != nil {
				stack := debug.Stack()
				select {
				case ctx.toJS <- stackMsg{done: true, panicked: &vm.Unwound{Value: p, Stack: stack}}:
				case <-ctx.canceled:
					if h := hostaccess.Lost; h != nil {
						h(p, stack)
					}
				}
			}
		}()
		if h := a.stackPanic; h != nil {
			h(false)
			defer h(true)
		}
		res, err := engine.InvokeTraced(ctx, f, vals, &act.trace)
		select {
		case ctx.toJS <- stackMsg{done: true, results: res, err: err}:
		case <-ctx.canceled:
		}
	}()
	promise := s.result.Value()
	if err := a.service(s); err != nil {
		return vm.Undefined, err
	}
	return promise, nil
}

// service handles stack s's calls out until it suspends or ends. It
// returns a failure that is not an exception: the host stopping the script.
func (a *api) service(s *jspiStack) error {
	prev := a.jspi.current
	a.jspi.current = s
	defer func() { a.jspi.current = prev }()
	for {
		m := <-s.toJS // gcroot: its callable is not read after the call, whose frame has it
		switch {
		case m.run != nil:
			s.toWasm <- m.run()
		case m.suspend != nil:
			ret, err := a.rt.Call(m.suspend.callable, vm.Undefined, a.suspendArgs(m.suspend))
			if err != nil {
				s.toWasm <- a.wasmError(err)
				continue
			}
			if err := a.await(s, m.suspend, ret); err != nil {
				// Awaiting failed: the stack is resumed with the error.
				s.toWasm <- a.wasmError(err)
				continue
			}
			return nil
		default:
			if m.panicked != nil {
				vm.HostUnwound(a.rt, m.panicked)
				panic(m.panicked.Value)
			}
			if m.err != nil {
				if t, ok := m.err.(*engine.Trap); ok {
					// The error is made while the call may still be
					// its function's: its trace shows the frames the
					// trap left.
					s.act.trapped = t.Frames
					if s.act.trapped == nil {
						s.act.trapped = []engine.Frame{}
					}
				}
				err := a.runError(m.err)
				if v, ok := thrownValue(err); ok {
					s.result.Reject(v)
					return nil
				}
				if err == errStackCanceled { // which nothing wraps
					return nil
				}
				return err
			}
			v, err := a.results(m.results, s.sig.Results)
			if err != nil {
				if tv, ok := thrownValue(err); ok {
					s.result.Reject(tv)
					return nil
				}
				return err
			}
			s.result.Resolve(v)
			return nil
		}
	}
}

// suspendArgs converts a suspending import's arguments to JavaScript; its
// signature is compatible, so they convert.
func (a *api) suspendArgs(su *suspension) []vm.Value {
	out, _ := a.listToJS(su.args, su.sig.Params)
	return out
}

// await waits for the promise of ret, resuming s with its value or its
// rejection.
func (a *api) await(s *jspiStack, su *suspension, ret vm.Value) error {
	r := a.rt
	h := s.handle // gcroot: a channel of the stack's has a message only while both goroutines are at it
	p := r.NewHostPromise()
	p.Resolve(ret)
	resume := func(err error) (vm.Value, error) {
		st := h.s // gcroot: a message is taken from it before a script runs, as from h
		st.toWasm <- err
		return vm.Undefined, a.service(st)
	}
	onFulfilled := r.NewFunc("", 1, func(rt *vm.Runtime, this vm.Value, args []vm.Value) (vm.Value, error) { // gcroot: of su it reads what wasm waits for, no reference of the engine's
		return resume(a.wasmError(a.returned(arg(args, 0), su.sig.Results, su.results)))
	})
	onRejected := r.NewFunc("", 1, func(rt *vm.Runtime, this vm.Value, args []vm.Value) (vm.Value, error) {
		return resume(a.wasmError(rt.ThrowValue(arg(args, 0))))
	})
	then, err := r.GetProp(p.Value(), r.Intern("then"))
	if err != nil {
		return err
	}
	_, err = r.Call(then, p.Value(), []vm.Value{vm.Obj(onFulfilled), vm.Obj(onRejected)})
	return err
}

// suspendingFunction returns the host function wasm calls a suspending
// import through, of canonical type c.
func (a *api) suspendingFunction(d *suspendingData, c module.CanonicalIndex, index uint32) *engine.Function {
	sig := module.Canonical(c).Func
	held := a.trace(d.fn)
	fn := engine.NewHostFunction(c, "", func(ctx context.Context, caller *engine.Instance, args, results []engine.Val) error {
		sc := stackOf(ctx)
		if sc == nil {
			msg := "trying to suspend without WebAssembly.promising"
			if cur := a.jspi.current; cur != nil && cur.jsFrames > 0 {
				msg = "trying to suspend JS frames"
			}
			return a.wasmError(a.throwError(a.suspendErrorProto, msg))
		}
		if !jsCompatible(sig) {
			return sc.callOut(stackMsg{run: func() error {
				return a.wasmError(a.rt.ThrowTypeError("%s", msgJSType))
			}})
		}
		return sc.callOut(stackMsg{suspend: &suspension{callable: a.hostValue(held), sig: sig, args: args, results: results}})
	})
	fn.Held, fn.Index = held, index
	return fn
}
