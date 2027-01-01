//go:build quickjs_wasm

package wasmjs

import (
	"context"
	"slices"
	"strconv"
	"time"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/vm"
	"github.com/go-quickjs/go-quickjs/wasm/internal/engine"
	"github.com/go-quickjs/go-quickjs/wasm/internal/module"
	"github.com/go-quickjs/go-quickjs/wasm/internal/names"
)

// Functions crossing between wasm and JavaScript: exported functions, which
// script calls into wasm through, and host functions, which wasm calls
// script through.

// funcSlot is what an exported function object carries.
type funcSlot struct {
	fn *engine.Function
	// promising marks a function WebAssembly.promising made, which runs fn
	// on a stack of its own and returns a promise.
	promising bool
	// a is the namespace the function belongs to: its budget is the
	// runtime's, whose running calls' frames the function's footprint
	// counts -- while script calls into wasm, the function it called is on
	// its stack.
	a *api
	// calls are the function's calls running now, innermost last, whose
	// wasm frames a stack trace shows in place of the function's own.
	calls []*activation
}

// activation is a running call of an exported function: the frames the
// engine gives while it runs, and those a trap left, which the error the
// trap is thrown as shows.
type activation struct {
	trace   engine.Trace
	trapped []engine.Frame
}

// HostFrames gives the wasm frames of the nth innermost of the function's
// running calls.
func (s *funcSlot) HostFrames(nth int) ([]vm.HostFrame, bool) {
	i := len(s.calls) - 1 - nth
	if i < 0 {
		return nil, false
	}
	act := s.calls[i]
	frames := act.trapped
	if frames == nil {
		frames = act.trace.Frames()
	}
	return s.a.hostFrames(frames), true
}

// hostFrames converts wasm frames to a stack trace's.
func (a *api) hostFrames(frames []engine.Frame) []vm.HostFrame {
	out := make([]vm.HostFrame, 0, len(frames))
	for _, f := range frames {
		inst := f.Module
		if inst == nil {
			continue
		}
		n := names.Of(inst.Module)
		h := vm.HostFrame{Name: n.FrameName(f.Func), FuncName: n.Funcs[f.Func], URL: n.URL, Func: f.Func, Offset: f.Offset, This: vm.Undefined}
		if int(f.Func) < len(inst.Module.Functions) {
			h.FuncStart = inst.Module.Functions[f.Func].Code.Offset
		}
		if o := a.wrappers.get(unsafe.Pointer(inst)); o != 0 {
			h.This = vm.Obj(o)
		}
		out = append(out, h)
	}
	return out
}

// exportedFunction returns the wasm function v is the exported function of,
// or nil.
func (a *api) exportedFunction(v vm.Value) *engine.Function {
	if s, ok := vm.HostSlot(a.rt, v).(*funcSlot); ok && !s.promising {
		return s.fn
	}
	return nil
}

// functionObject returns the exported function of f, made the first time it
// is asked for: a function named by f's index, of length its parameter
// count, which is not a constructor.
func (a *api) functionObject(f *engine.Function) vm.Object {
	if o := a.wrappers.get(unsafe.Pointer(f)); o != 0 {
		return o
	}
	s := &funcSlot{fn: f, a: a}
	fn := a.rt.NewFunc(strconv.FormatUint(uint64(f.Index), 10), len(f.Sig.Params),
		func(rt *vm.Runtime, this vm.Value, args []vm.Value) (vm.Value, error) {
			return a.callExport(s, args)
		})
	vm.HostSetSlot(a.rt, fn, s)
	a.wrappers.put(unsafe.Pointer(f), fn)
	return fn
}

// callExport calls wasm function f with JavaScript arguments, returning its
// result: undefined for none, the value of one, an array of several.
func (a *api) callExport(s *funcSlot, args []vm.Value) (vm.Value, error) {
	f := s.fn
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
	s.calls = append(s.calls, act)
	defer func() {
		s.calls[len(s.calls)-1] = nil
		s.calls = s.calls[:len(s.calls)-1]
	}()
	res, err := a.invoke(f, vals, act)
	if err != nil {
		return vm.Undefined, err
	}
	return a.results(res, sig.Results)
}

// results converts a call's results to JavaScript.
func (a *api) results(res []engine.Val, types []module.ValueType) (vm.Value, error) {
	switch len(types) {
	case 0:
		return vm.Undefined, nil
	case 1:
		return a.toJS(res[0], types[0])
	}
	defer a.unhold(len(a.held))
	for _, v := range res {
		a.hold(v.R)
	}
	out, err := a.listToJS(res, types)
	if err != nil {
		return vm.Undefined, err
	}
	return vm.Obj(a.rt.NewArrayOf(out)), nil
}

// listToJS converts vals, of types, to JavaScript. The list is the caller's to
// hand on at once: it is held only while it is made, and only where one is a
// reference, whose conversion alone may call.
func (a *api) listToJS(vals []engine.Val, types []module.ValueType) ([]vm.Value, error) {
	out := make([]vm.Value, len(types))
	if len(types) > 1 && slices.ContainsFunc(types, module.ValueType.IsRef) {
		held := a.rt.OpenHeld()
		defer a.rt.CloseHeld(held)
		a.rt.HoldValues(out)
	}
	for i, t := range types {
		v, err := a.toJS(vals[i], t)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// invoke runs f, turning what stopped it into what script sees.
func (a *api) invoke(f *engine.Function, args []engine.Val, act *activation) ([]engine.Val, error) {
	if a.jspi != nil && a.jspi.current != nil {
		c := a.jspi.current
		// A call from JavaScript a suspendable stack's import made: it
		// runs here, on the JavaScript side, with nothing of the
		// suspendable stack under it.
		c.jsFrames++
		defer func() { c.jsFrames-- }()
	}
	depth := vm.HostFrameDepth(a.rt)
	res, err := a.invokeEngine(f, args, act)
	a.unwoundCheck(depth, err)
	if err != nil {
		if t, ok := err.(*engine.Trap); ok {
			// The error is made while the call is still the function's:
			// its trace shows the frames the trap left.
			act.trapped = t.Frames
			if act.trapped == nil {
				act.trapped = []engine.Frame{}
			}
		}
		return nil, a.runError(err)
	}
	return res, nil
}

// invokeEngine is the engine's call of f, out of which a panic that
// unwound script of the runtime's under it goes on with its own value
// (unwrapUnwound).
func (a *api) invokeEngine(f *engine.Function, args []engine.Val, act *activation) (res []engine.Val, err error) {
	defer unwrapUnwound()
	return engine.InvokeTraced(runtimeContext{a.rt}, f, args, &act.trace)
}

// unwrapUnwound is the end of a call of wasm the script made for a panic
// leaving it: an Unwound, which an import's call of script panicked with
// across the engine's frames (unwoundEdge), goes on as the value it holds,
// back on the script's side.
func unwrapUnwound() {
	if p := recover(); p != nil {
		if u, ok := p.(*vm.Unwound); ok {
			p = u.Value
		}
		panic(p)
	}
}

// runtimeContext is the context wasm runs under: done when the host has
// stopped the runtime, which the interpreter asks every few thousand
// instructions.
type runtimeContext struct{ r *vm.Runtime }

func (runtimeContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (runtimeContext) Done() <-chan struct{}       { return nil }
func (c runtimeContext) Err() error                { return vm.HostCheckInterrupt(c.r) }
func (runtimeContext) Value(any) any               { return nil }

var _ context.Context = runtimeContext{}

// uncatchable marks an error a trap or a stack overflow made, which a wasm
// handler does not catch, even when it reaches wasm through JavaScript.
type uncatchable struct{}

// runError is what an error wasm stopped with throws: a trap a
// RuntimeError, exhausting the stack a RangeError, a wasm exception the
// value it stands for, and anything else -- an exception of a JavaScript
// function wasm called, the host stopping the script -- itself.
func (a *api) runError(err error) error {
	switch e := err.(type) {
	case *engine.Trap:
		return a.trapError("", e)
	case *engine.Exception:
		return a.throwException(e)
	}
	return err
}

// trapError throws the error of a trap: a RuntimeError of its message, or
// the RangeError of the stack's exhaustion, prefixed as t names if a trap
// of the API's own.
func (a *api) trapError(prefix string, e *engine.Trap) error {
	var o vm.Object
	if e.Code == engine.TrapStackOverflow {
		o = a.rt.NewError("RangeError", "Maximum call stack size exceeded").Object()
	} else {
		o = vm.HostNewError(a.rt, a.runtimeErrorProto, prefix+e.Error())
	}
	vm.HostSetSlot(a.rt, o, uncatchable{})
	return a.rt.ThrowValue(vm.Obj(o))
}

// throwException throws the JavaScript value of a wasm exception: what
// JavaScript threw, for one that came from it; the payload of one thrown
// with JSTag; otherwise its WebAssembly.Exception.
func (a *api) throwException(e *engine.Exception) error {
	if err, ok := e.Host.(error); ok {
		return err
	}
	if e.Tag == a.jsTag {
		return a.rt.ThrowValue(a.refToJS(e.Vals[0].R))
	}
	return a.rt.ThrowValue(vm.Obj(a.exceptionObject(e)))
}

// catchable reports whether a wasm handler may catch v, a value JavaScript
// threw: anything but the error of a trap or of the stack's exhaustion,
// wasm's or the runtime's, each told by the mark it was made with. No
// script runs to tell: the value's properties are not read.
func (a *api) catchable(v vm.Value) bool {
	switch vm.HostSlot(a.rt, v).(type) {
	case uncatchable, vm.HostStackOverflow:
		return false
	}
	return true
}

// wasmError is what a JavaScript function wasm called throws into wasm: a
// WebAssembly.Exception its exception, an error wasm cannot catch itself,
// and any other value an exception of JSTag carrying it.
func (a *api) wasmError(err error) error {
	v, ok := thrownValue(err)
	if !ok {
		return err
	}
	if e := a.exceptionOf(v); e != nil {
		return e
	}
	if !a.catchable(v) {
		return err
	}
	return engine.NewException(a.jsTag, []engine.Val{{R: a.hostRef(v)}}, err)
}

// hostFunction returns the host function wasm calls callable through, of
// canonical type c; index is its index in the importing module, which an
// exported function of it is named by.
func (a *api) hostFunction(callable vm.Value, c module.CanonicalIndex, index uint32) *engine.Function {
	sig := module.Canonical(c).Func
	held := a.trace(callable)
	fn := engine.NewHostFunction(c, "", func(ctx context.Context, caller *engine.Instance, args, results []engine.Val) error {
		if sc := stackOf(ctx); sc != nil {
			// Wasm running on a suspendable stack calls out through the
			// runtime's goroutine, which alone runs script.
			return sc.callOut(stackMsg{run: func() error { return a.callImport(a.hostValue(held), sig, args, results) }})
		}
		defer a.unwoundEdge()
		return a.callImport(a.hostValue(held), sig, args, results)
	})
	fn.Held, fn.Index = held, index
	return fn
}

// unwoundEdge is the end of an import's call of script for a panic
// leaving it, which unwound the runtime's frames: the runtime records it
// and runs no more script, and it goes on across the engine's frames as an
// Unwound holding its value, which the engine's call makes no error of,
// to the call of wasm the script made (unwrapUnwound).
func (a *api) unwoundEdge() {
	if p := recover(); p != nil {
		vm.HostUnwound(a.rt, p)
		if _, ok := p.(*vm.Unwound); !ok {
			p = &vm.Unwound{Value: p}
		}
		panic(p)
	}
}

// unwoundCheck is the end of a call into wasm the script made, of the
// engine's answer err: where a host function under it -- a builder's,
// which makes an error of any panic -- called into the runtime and that
// call ended abnormally, the script would go on in the frames it left. It
// panics in their place (vm.HostUnwoundCheck) with the recorded panic's
// value, else the error the host function's call failed with.
func (a *api) unwoundCheck(depth int, err error) {
	if err != nil && vm.HostFrameDepth(a.rt) != depth {
		vm.HostUnwound(a.rt, err)
	}
	vm.HostUnwoundCheck(a.rt, depth)
}

// callImport calls callable with wasm's arguments and converts what it
// returns to results.
func (a *api) callImport(callable vm.Value, sig *module.FuncType, args, results []engine.Val) error {
	if !jsCompatible(sig) {
		return a.wasmError(a.rt.ThrowTypeError("%s", msgJSType))
	}
	jsArgs, err := a.listToJS(args, sig.Params)
	if err != nil {
		return a.wasmError(err)
	}
	ret, err := a.rt.Call(callable, vm.Undefined, jsArgs)
	if err != nil {
		return a.wasmError(err)
	}
	return a.wasmError(a.returned(ret, sig.Results, results))
}

// returned converts what a JavaScript function returned to wasm's results:
// the value itself for one result, an iterable of them for several.
func (a *api) returned(ret vm.Value, types []module.ValueType, results []engine.Val) error {
	switch len(types) {
	case 0:
		return nil
	case 1:
		v, err := a.toWasm(ret, types[0])
		if err != nil {
			return err
		}
		results[0] = v
		return nil
	}
	held := a.rt.OpenHeld()
	defer a.rt.CloseHeld(held)
	defer a.unhold(len(a.held))
	vals, err := a.rt.IterateValues(ret)
	if err != nil {
		return err
	}
	if len(vals) != len(types) {
		return a.rt.ThrowTypeError("multi-return length mismatch")
	}
	for i, t := range types {
		v, err := a.toWasm(vals[i], t)
		if err != nil {
			return err
		}
		results[i] = v
		a.hold(v.R)
	}
	return nil
}
