package vm

import (
	"errors"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// Deferred module evaluation: `import defer * as ns from "m"` and
// `import.defer("m")`.
//
// A deferred import loads and links its module with the rest of the graph but
// does not run it. What it binds is a deferred namespace, a second namespace
// object of the module's, and using that object -- asking it about an export,
// or for its keys -- is what runs the module, synchronously, then and there.
//
// Asking it about a symbol, or about "then", does not: a symbol is never an
// export, and a promise machinery that looks for a then method on everything
// it is handed must not start a module by doing so. Neither does anything that
// is not about an export at all, such as its prototype or its extensibility.
//
// A module can only be run then and there if nothing it needs is waiting for
// something: one that awaits at the top level, or depends on one that does, or
// is already part-way through running, cannot be, and using its deferred
// namespace is a TypeError. So the modules of a deferred import that await at
// the top level are run with the graph that imports it, as ordinary imports
// would be; only what is left can wait until it is used.

// deferredModule marks a deferred namespace object, and is the module it
// stands for.
type deferredModule struct{ m *Module }

// deferredNamespaceObject returns the module's deferred namespace, building it
// on first use.
func (r *Runtime) deferredNamespaceObject(m *Module) (Object, error) {
	if m.deferredNS != 0 {
		return m.deferredNS, nil
	}
	ns, err := r.buildNamespace(m, true)
	if err != nil {
		return 0, err
	}
	m.deferredNS = ns
	r.touchModule(m)
	return ns, nil
}

// touchDeferred runs the module a deferred namespace stands for, if the key
// being asked about is one that does: any string but "then". It does nothing
// for any other object.
func (r *Runtime) touchDeferred(o Object, key Atom) error {
	d, ok := r.objData(o).(*deferredModule)
	if !ok || r.atoms.IsSymbol(key) || r.atoms.name(key) == "then" {
		return nil
	}
	return r.ensureDeferredEvaluation(d.m)
}

// touchDeferredKeys runs the module a deferred namespace stands for, because
// its keys are being asked for -- which, unlike a single key, always does.
func (r *Runtime) touchDeferredKeys(o Object) error {
	d, ok := r.objData(o).(*deferredModule)
	if !ok {
		return nil
	}
	return r.ensureDeferredEvaluation(d.m)
}

// ensureDeferredEvaluation runs a module synchronously, for the deferred
// namespace that stands for it. A module that ran and threw throws the same
// error again. The evaluation's promise is then handled, as EvaluateModuleSync
// marks it: its failure is the read's exception, which the script may catch,
// not an unhandled rejection too.
func (r *Runtime) ensureDeferredEvaluation(m *Module) error {
	if !isModuleSCCEvaluated(m) && !r.readyForSyncExecution(m, map[*Module]bool{}) {
		return r.throwTypeError("the deferred module %q cannot be evaluated now", m.Specifier)
	}
	done, err := r.EvaluateModule(m)
	if err != nil {
		return err
	}
	if p, ok := r.objData(done.Object()).(*promiseData); ok && p.state == promiseRejected {
		p.handled = true
		return r.throw(p.value)
	}
	return nil
}

// ErrModuleAwaits and ErrModuleEvaluating are why RequireModule cannot
// evaluate a module synchronously.
var (
	ErrModuleAwaits     = errors.New("the module, or a module it imports, awaits at the top level")
	ErrModuleEvaluating = errors.New("the module is being evaluated: an import of it led here")
)

// RequireModule loads, links and evaluates the module specifier names from
// referrer, synchronously, as node's require of an ES module does: through the
// loader, as an import in referrer would, so that it is the module that import
// would have, evaluated once. Nothing but its graph runs -- no job waiting in
// the queue -- so a graph that awaits at the top level cannot be, nor one part
// of which is running already, being what led here.
func (r *Runtime) RequireModule(specifier, referrer string) (*Module, error) {
	defer r.hostLeave(r.frameDepth)
	m, err := r.loadDependency(specifier, referrer)
	if err != nil {
		return nil, err
	}
	if err := r.Link(m); err != nil {
		return nil, err
	}
	if !isModuleSCCEvaluated(m) {
		if err := r.syncBlocker(m, map[*Module]bool{}); err != nil {
			return nil, err
		}
	}
	done, err := r.EvaluateModule(m)
	if err != nil {
		return nil, err
	}
	if p, ok := r.objData(done.Object()).(*promiseData); ok && p.state == promiseRejected {
		p.handled = true
		return nil, r.throw(p.value)
	}
	return m, nil
}

// syncBlocker is what stops a module's graph from running to the end now, as
// readyForSyncExecution finds it: ErrModuleEvaluating for one part-way through
// running, ErrModuleAwaits for one that awaits at the top level, or is waiting
// for one that does.
func (r *Runtime) syncBlocker(m *Module, seen map[*Module]bool) error {
	if seen[m] || isModuleSCCEvaluated(m) {
		return nil
	}
	seen[m] = true
	switch {
	case m.state == ModuleEvaluating:
		return ErrModuleEvaluating
	case m.state == ModuleEvaluatingAsync, hasTLA(m):
		return ErrModuleAwaits
	}
	for _, request := range m.requests {
		if _, source := bytecode.SplitSourceRequest(request); source {
			continue
		}
		if dep, ok := r.modules[r.resolvedNameOf(request, m.Specifier)]; ok {
			if err := r.syncBlocker(dep, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

// isModuleSCCEvaluated reports whether a module has run, and so have the
// modules of its cycle: one that has run while its cycle's root is still
// waiting at a top-level await has not finished in the sense that matters,
// since what it depends on has not.
func isModuleSCCEvaluated(m *Module) bool {
	if m.state != ModuleEvaluated && m.state != ModuleFailed {
		return false
	}
	root := m.cycleRoot
	return root == nil || root == m || root.state == ModuleEvaluated || root.state == ModuleFailed
}

// hasTLA reports whether a module's body awaits at the top level.
func hasTLA(m *Module) bool { return m.fn != nil && m.fn.Async }

// readyForSyncExecution reports whether a module, and everything it depends
// on, can run to the end now: nothing of it is running already, and none of it
// awaits at the top level.
func (r *Runtime) readyForSyncExecution(m *Module, seen map[*Module]bool) bool {
	if seen[m] {
		return true
	}
	seen[m] = true
	if isModuleSCCEvaluated(m) {
		return true
	}
	if m.state == ModuleEvaluating || m.state == ModuleEvaluatingAsync {
		return false
	}
	if hasTLA(m) {
		return false
	}
	for _, request := range m.requests {
		if _, source := bytecode.SplitSourceRequest(request); source {
			continue
		}
		dep, ok := r.modules[r.resolvedNameOf(request, m.Specifier)]
		if ok && !r.readyForSyncExecution(dep, seen) {
			return false
		}
	}
	return true
}

// gatherAsyncDependencies lists the modules of m's graph that await at the top
// level and have not run, stopping at each: those are what a deferred import
// of m runs up front, since nothing could run them later without waiting.
func (r *Runtime) gatherAsyncDependencies(m *Module, seen map[*Module]bool, out []*Module) []*Module {
	if seen[m] {
		return out
	}
	seen[m] = true
	if m.state == ModuleEvaluating || isModuleSCCEvaluated(m) {
		return out
	}
	if hasTLA(m) {
		return appendModule(out, m)
	}
	for _, request := range m.requests {
		if _, source := bytecode.SplitSourceRequest(request); source {
			continue
		}
		if dep, ok := r.modules[r.resolvedNameOf(request, m.Specifier)]; ok {
			out = r.gatherAsyncDependencies(dep, seen, out)
		}
	}
	return out
}

func appendModule(list []*Module, m *Module) []*Module {
	if containsModule(list, m) {
		return list
	}
	return append(list, m)
}

// evaluationList is what evaluating a module walks first: each module it
// requests, in order, except that a deferred request contributes only the
// modules of its graph that await at the top level.
func (r *Runtime) evaluationList(m *Module) []*Module {
	var list []*Module
	for _, request := range m.requests {
		if _, source := bytecode.SplitSourceRequest(request); source {
			continue
		}
		dep, ok := r.modules[r.resolvedNameOf(request, m.Specifier)]
		if !ok {
			continue
		}
		if _, deferred := bytecode.SplitDeferRequest(request); deferred {
			for _, a := range r.gatherAsyncDependencies(dep, map[*Module]bool{}, nil) {
				list = appendModule(list, a)
			}
			continue
		}
		list = appendModule(list, dep)
	}
	return list
}

// importDeferred settles import.defer()'s promise: it loads and links the
// module, runs what of its graph awaits at the top level, and hands back its
// deferred namespace.
func (r *Runtime) importDeferred(request, referrer string, result Object) {
	r.microtasks = append(r.microtasks, job{
		kind:  jobImportDeferred,
		realm: r.Realm,
		ctx:   r.asyncCtx,
		obj:   result,
		str0:  request,
		str1:  referrer,
	})
}

type deferredAsyncDepsState struct {
	mod     *Module
	result  Object
	pending int
	failed  bool
}

func (st *deferredAsyncDepsState) settle(rt *Runtime) {
	ns, err := rt.deferredNamespaceObject(st.mod)
	if err != nil {
		rt.rejectPromise(st.result, rt.thrownValue(rt.wrapEvalError(err)))
		return
	}
	rt.resolvePromise(st.result, Obj(ns))
}

func (st *deferredAsyncDepsState) onFulfilled(rt *Runtime, _ Value) {
	if st.pending--; st.pending == 0 && !st.failed {
		st.settle(rt)
	}
}

func (st *deferredAsyncDepsState) onRejected(rt *Runtime, reason Value) {
	if !st.failed {
		st.failed = true
		rt.rejectPromise(st.result, reason)
	}
}

func (r *Runtime) runImportDeferred(request, referrer string, result Object) {
	r.whenFetched(request, referrer, fetchContinuation{
		kind:     fetchContDeferred,
		request:  request,
		referrer: referrer,
		result:   result,
	})
}

func (r *Runtime) runImportDeferredFetched(request, referrer string, result Object, err error) {
	var mod *Module
	if err == nil {
		mod, err = r.loadDependency(request, referrer)
	}
	if err == nil {
		err = r.Link(mod)
	}
	if err != nil {
		r.rejectPromise(result, r.thrownValue(r.wrapEvalError(err)))
		return
	}
	st := &deferredAsyncDepsState{mod: mod, result: result}
	async := r.gatherAsyncDependencies(mod, map[*Module]bool{}, nil)
	if len(async) == 0 {
		st.settle(r)
		return
	}
	// What awaits at the top level is run now, and the namespace handed
	// over once all of it has finished.
	st.pending = len(async)
	sc := r.openHeld()
	defer r.closeHeld(sc)
	r.holdPayload(st)
	for _, dep := range async {
		done, err := r.EvaluateModule(dep)
		if err != nil {
			r.rejectPromise(result, r.thrownValue(err))
			return
		}
		r.awaitThenState(done, st)
	}
}

// importSource settles import.source()'s promise with a module's source,
// once the module is found, or rejects as linking a static source import of
// it fails.
func (r *Runtime) importSource(request, referrer string, result Object) {
	r.microtasks = append(r.microtasks, job{
		kind:  jobImportSource,
		realm: r.Realm,
		ctx:   r.asyncCtx,
		obj:   result,
		str0:  request,
		str1:  referrer,
	})
}

func (r *Runtime) runImportSource(request, referrer string, result Object) {
	// What the module requests is not wanted.
	r.whenFetched(bytecode.SourceRequest(request), referrer, fetchContinuation{
		kind:     fetchContSource,
		request:  request,
		referrer: referrer,
		result:   result,
	})
}

func (r *Runtime) runImportSourceFetched(request, referrer string, result Object, err error) {
	var mod *Module
	if err == nil {
		mod, err = r.loadDependency(request, referrer)
	}
	if err == nil {
		var s Value
		if s, err = hostModuleSource(r, mod); err == nil {
			r.resolvePromise(result, s)
			return
		}
	}
	r.rejectPromise(result, r.thrownValue(r.wrapEvalError(err)))
}

// initModuleSource defines %AbstractModuleSource%, what the module source
// classes of a host extend. It is abstract, and not a global: a host reaches
// it through the Runtime.
func (r *Runtime) initModuleSource() {
	proto := r.newObj(r.proto.object, ClassObject)
	r.abstractModuleSource = r.newCtor("AbstractModuleSource", 0, proto,
		func(rt *Runtime, this Value, args []Value) (Value, error) {
			return Undefined, rt.throwTypeError("AbstractModuleSource is abstract and cannot be constructed")
		})
	r.objDeleteOwn(r.global, r.atoms.intern("AbstractModuleSource"))
	// Its tag names the class of a module source -- a host's, which says
	// (HostModuleSourceClass) -- and nothing that is not one has a class.
	get := r.newNativeFunc("get [Symbol.toStringTag]", 0, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return hostModuleSourceTag(rt, this), nil
	})
	r.defineAccessor(proto, r.atoms.internSymbol(r.wellKnown.toStringTag), get, 0, propConfigurable)
}

// AbstractModuleSource returns %AbstractModuleSource%, the constructor a host's
// module source classes extend. It is not a property of the global object.
func (r *Runtime) AbstractModuleSource() Object { return r.abstractModuleSource }
