package vm

import (
	"errors"
	"fmt"
	"sort"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Modules.
//
// A module's top-level bindings live in an environment object whose prototype
// is the global object, so an unqualified name finds a module binding first and
// falls through to a global otherwise -- the prototype chain does the scope
// lookup for free.
//
// Imports are accessor properties on the importing module's environment that
// forward to the exporting module's. That is what makes a binding live: the
// importer reads through to the exporter's current value rather than a copy
// taken at link time, so `export let n = 0; n++` is visible to whoever imported
// n.

// ModuleState is where a module is in its lifecycle.
type ModuleState uint8

const (
	// ModuleUnlinked is a module that has been compiled but whose imports have
	// not been resolved.
	ModuleUnlinked ModuleState = iota
	ModuleLinking
	ModuleLinked
	ModuleEvaluating
	// ModuleEvaluatingAsync is a module whose body has started and is waiting:
	// it awaited at the top level, or one of its dependencies did.
	ModuleEvaluatingAsync
	ModuleEvaluated
	ModuleFailed
)

// Module is one compiled module.
type Module struct {
	// Specifier is the resolved name the module was loaded under, and is what
	// an import inside it resolves against.
	Specifier string
	fn        *bytecode.Function
	// initFn creates the module's bindings and defines its top-level
	// functions. It runs when the module is linked, so that a module of a
	// cycle can call a function of one whose body has not run yet.
	initFn *bytecode.Function

	// env holds the module's top-level bindings. Its prototype is the global
	// object, so that an unqualified name finds a module binding first and a
	// global otherwise -- which is the opposite of what a namespace needs, and
	// why the two are different objects.
	env Object
	// ns is the module namespace object, built on first use, and deferredNS
	// the one `import defer` binds.
	ns         Object
	deferredNS Object

	// imports records what the module needs, resolved during linking.
	imports []moduleImport
	// exports maps an exported name to the local name that backs it.
	exports map[string]string
	// starExports lists the modules re-exported wholesale.
	starExports []string
	// requests lists every module this one names, in the order it named them.
	// Loading and evaluation follow it, so a dependency runs before the module
	// that asked for it and dependencies run in the order they were written --
	// whether the line that named one imports a binding, re-exports one, or
	// neither.
	requests []string

	state ModuleState
	// The evaluation walk's bookkeeping: where the module was reached, the
	// lowest index reachable from it -- which is what finds a cycle -- and the
	// root of the cycle it belongs to.
	dfsIndex    int
	dfsAncestor int
	cycleRoot   *Module
	// asyncEval marks a module that has started but not finished, asyncOrder
	// is when it started, and pendingAsync counts the dependencies it is still
	// waiting for. asyncParents are the modules waiting for this one.
	asyncEval    bool
	asyncOrder   int
	pendingAsync int
	asyncParents []*Module
	// topLevel is the promise for the whole graph, held by its root.
	topLevel *promiseCapability
	// err holds the failure of a module that threw while evaluating, which is
	// re-raised for every later importer rather than re-running the body.
	err error
	// evalFailed marks a failure of evaluation rather than of linking: the
	// module linked, and a later importer links against it again without
	// error -- only evaluating it, or using a deferred namespace of it,
	// raises err.
	evalFailed bool
	// native marks a module the host supplied: it has no body to run, and it
	// answers to its own name rather than to whatever a loader would resolve
	// that name to.
	native bool
	// synthetic is, for a module a host defined with DefineSyntheticModule,
	// what gives its exports their values: what it runs instead of a body.
	synthetic  func() ([]NativeExport, error)
	hostLocals []Atom
	hostEval   func([]Object) ([]Value, error)
	// Engine heap RecordModule metadata.
	recordID   uint32
	recordRT   *Runtime
	recordDead bool
}

// moduleImport is one resolved import binding.
type moduleImport struct {
	specifier string
	// local is the name bound in the importing module.
	local string
	// imported is the name read from the source module, empty for a namespace
	// import.
	imported string
	// namespace marks `import * as ns`.
	namespace bool
	// isDefault marks `import d from`.
	isDefault bool
}

// ModuleLoader resolves and fetches a module's source.
//
// The engine never touches the filesystem itself: a host that wants imports
// supplies a loader, and one that does not gets a runtime error for any import.
// That is what keeps a sandboxed runtime sealed.
type ModuleLoader func(specifier, referrer string) (source string, resolved string, err error)

// SetModuleLoader installs the loader used to resolve imports.
func (r *Runtime) SetModuleLoader(fn ModuleLoader) {
	r.moduleLoader = fn
	if r.modfetch != nil {
		r.modfetch.loader = nil
	}
	// What the old loader resolved requests to is the old loader's.
	r.requested = nil
}

// ModuleNamespace returns a module's namespace object, for a host that wants to
// read its exports.
func (r *Runtime) ModuleNamespace(m *Module) (Object, error) {
	defer r.hostLeave(r.hostEnter())
	return r.namespaceObject(m)
}

// newModule prepares a compiled module for linking.
func (r *Runtime) newModule(specifier string, fn *bytecode.Function) *Module {
	m := &Module{
		Specifier: specifier,
		fn:        fn,
		// The environment inherits from the global object, so an unqualified
		// name finds a module binding first and a global otherwise.
		env:     r.newObj(r.global, ClassObject),
		exports: make(map[string]string),
	}
	r.defToStringTag(m.env, "Module")
	r.registerModuleRecord(m)
	return m
}

// ModuleShape is what the compiler learned about a module, which the linker
// needs: what it brings in, what it exposes, what it depends on, and the
// function that creates its bindings.
type ModuleShape struct {
	Body        *bytecode.Function
	Init        *bytecode.Function
	Imports     []ModuleImportRequest
	Exports     map[string]string
	StarExports []string
	Requests    []string
}

// LoadModule registers a compiled module, returning it without linking or
// evaluating.
func (r *Runtime) LoadModule(specifier string, shape ModuleShape) (*Module, error) {
	fn, imports, exports := shape.Body, shape.Imports, shape.Exports
	starExports, requests := shape.StarExports, shape.Requests
	if m, ok := r.modules[specifier]; ok {
		return m, nil
	}
	m := r.newModule(specifier, fn)
	for _, req := range imports {
		m.imports = append(m.imports, moduleImport{
			specifier: req.Specifier,
			local:     req.Local,
			imported:  req.Imported,
			namespace: req.Namespace,
			isDefault: req.IsDefault,
		})
	}
	for k, v := range exports {
		m.exports[k] = v
	}
	m.starExports = starExports
	m.requests = requests
	m.initFn = shape.Init

	r.addModule(specifier, m)
	return m, nil
}

// addModule has the current realm keep m, under the name its loader resolves to it.
// All that makes a module gives it to its realm here: a minor collection passes over
// a realm's modules, as it frees none, and so an open mark that has been through the
// realm learns of m by the barrier alone.
func (r *Runtime) addModule(name string, m *Module) {
	if r.modules == nil {
		r.modules = make(map[string]*Module)
	}
	r.modules[name] = m
	r.touchRealm(r.Realm)
}

// ModuleImportRequest is one import a compiled module declares.
type ModuleImportRequest struct {
	Specifier string
	Local     string
	Imported  string
	Namespace bool
	IsDefault bool
}

// Link resolves a module's imports, loading whatever they name.
//
// A cycle is not an error: a module already being linked is left alone, and its
// bindings resolve once it finishes. That is why imports are accessors rather
// than copies -- a cyclic import reads a binding that does not have a value
// yet, and must see it appear rather than capture undefined.
func (r *Runtime) Link(m *Module) error {
	defer r.hostLeave(r.hostEnter())
	switch m.state {
	case ModuleLinked, ModuleEvaluating, ModuleEvaluated:
		return nil
	case ModuleLinking:
		// Part of a cycle; the module that started the cycle finishes the job.
		return nil
	case ModuleFailed:
		if m.evalFailed {
			return nil
		}
		return m.err
	}
	// Everything the graph names is loaded before any of it is linked, so
	// that a module that cannot be found is what is reported rather than a
	// link error elsewhere in the graph that happened to be reached first.
	// It is loaded once: the modules it names are linked without loading
	// their graphs again, which for a chain of them would load it over and
	// over.
	if r.asyncLoader() != nil {
		// An asynchronous loader's modules are fetched all at once first.
		if err := r.fetchNow(func(g *graphFetch) { g.visit(m) }); err != nil {
			r.failModule(m, err)
			return err
		}
	}
	if err := r.loadGraph(m, map[*Module]bool{}); err != nil {
		r.failModule(m, err)
		return err
	}
	return r.linkLoaded(m)
}

// failModule has m failed with err, which every later import of it throws.
func (r *Runtime) failModule(m *Module, err error) {
	m.state, m.err = ModuleFailed, err
	r.touchModule(m)
}

// linkLoaded links a module whose graph is loaded.
func (r *Runtime) linkLoaded(m *Module) error {
	switch m.state {
	case ModuleLinked, ModuleEvaluating, ModuleEvaluated, ModuleLinking:
		return nil
	case ModuleFailed:
		if m.evalFailed {
			return nil
		}
		return m.err
	}
	m.state = ModuleLinking

	// The dependencies are linked in the order they were named, before any
	// binding is resolved: what a name resolves to may live in a module named
	// on a later line. A module whose source alone is asked for is not
	// linked at all.
	for _, spec := range m.requests {
		src, err := r.loadDependency(spec, m.Specifier)
		if err != nil {
			r.failModule(m, err)
			return err
		}
		if _, source := bytecode.SplitSourceRequest(spec); source {
			continue
		}
		if err := r.linkLoaded(src); err != nil {
			r.failModule(m, err)
			return err
		}
	}

	for _, imp := range m.imports {
		src, err := r.loadDependency(imp.specifier, m.Specifier)
		if err != nil {
			r.failModule(m, err)
			return err
		}
		if err := r.bindImport(m, imp, src); err != nil {
			r.failModule(m, err)
			return err
		}
	}

	// An export that names another module's binding has to name one that is
	// there, and unambiguously. Only the whole graph knows, which is why this
	// is a link-time error rather than one the compiler could have given.
	for _, local := range m.exports {
		spec, imported, indirect := indirectSource(local)
		if !indirect {
			continue
		}
		if _, err := r.requireExportFrom(m, spec, imported); err != nil {
			r.failModule(m, err)
			return err
		}
	}

	// The bindings are created now, with the imports resolved and before any
	// of the graph is evaluated: a module of a cycle may be asked for a
	// function it declares before its body has run.
	if m.initFn != nil {
		cl := r.prepareIn(m.initFn, m.env)
		if _, err := r.run(cl, Undefined, nil, Undefined, 0); err != nil {
			r.failModule(m, err)
			return err
		}
	}

	// An exported name is not a binding: `export { A as B } from "m"` gives
	// this module no B to read, only an entry in its namespace, which is built
	// from the export map rather than from the environment.
	m.state = ModuleLinked
	return nil
}

// loadGraph loads every module m's graph names, depth first, without linking
// any of them.
func (r *Runtime) loadGraph(m *Module, seen map[*Module]bool) error {
	if seen[m] || m.state != ModuleUnlinked {
		return nil
	}
	seen[m] = true
	for _, spec := range m.requests {
		dep, err := r.loadDependency(spec, m.Specifier)
		if err != nil {
			return err
		}
		if _, source := bytecode.SplitSourceRequest(spec); source {
			continue
		}
		if err := r.loadGraph(dep, seen); err != nil {
			return err
		}
	}
	return nil
}

// loadDependency resolves and compiles a module a request names: a specifier,
// and the type its import attributes ask for, if any.
func (r *Runtime) loadDependency(request, referrer string) (*Module, error) {
	// A deferred module is the same module, loaded the same way, and so is
	// one whose source is asked for.
	request, _ = bytecode.SplitDeferRequest(request)
	request, _ = bytecode.SplitSourceRequest(request)
	specifier, typ := bytecode.SplitModuleRequest(request)
	if r.asyncLoader() != nil {
		return r.fetchedDependency(request, specifier, typ, referrer)
	}
	if typ != "" {
		return r.loadTypedModule(specifier, typ, referrer)
	}
	// A module the host registered answers to its own name, whatever a loader
	// would make of it: `import "fs"` reaches the host's fs rather than a file
	// of that name, and needs no loader at all.
	if m := r.nativeModule(specifier); m != nil {
		return m, nil
	}
	if r.moduleLoader == nil {
		return nil, r.throwError(errType,
			"cannot import %q: this runtime has no module loader", specifier)
	}
	key := [2]string{referrer, specifier}
	if m, ok := r.requested[key]; ok {
		return m, nil
	}
	var source, resolved string
	var err error
	r.hostCall(func() { source, resolved, err = r.moduleLoader(specifier, referrer) })
	if r.stopped != nil {
		return nil, r.stopped
	}
	if err != nil {
		return nil, r.loaderError(specifier, err)
	}
	m, ok := r.modules[resolved]
	if !ok {
		if m, err = hostCompileModule(r, resolved, source); err != nil {
			return nil, err
		}
	}
	if r.requested == nil {
		r.requested = map[[2]string]*Module{}
	}
	r.requested[key] = m
	return m, nil
}

// loaderError is what a module loader's failure throws: what the loader
// threw, if it threw something -- an error of the host's own, with a code of
// node's, say -- or else a TypeError saying the module cannot be resolved,
// whose cause is the loader's error, for a host asking errors.Is of it.
func (r *Runtime) loaderError(specifier string, err error) error {
	if r.modfetch != nil && r.modfetch.errHook != nil {
		err = r.modfetch.errHook(err)
	}
	var t *Thrown
	var text string
	// The error's own methods are the host's code, as the loader is.
	r.hostCall(func() {
		if !errors.As(err, &t) {
			text = err.Error()
		}
	})
	if r.stopped != nil {
		return r.stopped
	}
	if t != nil {
		return t
	}
	o := r.newError(errType, fmt.Sprintf("cannot resolve %q: %s", specifier, text))
	r.objData(o).(*Thrown).cause = err
	return r.throw(Obj(o))
}

// SetModuleCompiler installs the function that turns module source into a
// linked Module. The public package supplies it, which keeps the parser and
// compiler out of this package's imports.
func (r *Runtime) SetModuleCompiler(fn func(specifier, source string) (*Module, error)) {
	r.compileModule = fn
}

// bindImport installs one import as a live binding.
func (r *Runtime) bindImport(m *Module, imp moduleImport, src *Module) error {
	if imp.local == "" {
		// A side-effect import names nothing: loading the module is the whole
		// point of it.
		return nil
	}
	if _, source := bytecode.SplitSourceRequest(imp.specifier); source {
		s, err := hostModuleSource(r, src)
		if err != nil {
			return err
		}
		r.objSetOwnRaw(m.env, r.atoms.intern(imp.local), s, moduleBindingFlags(imp.local))
		return nil
	}
	if imp.namespace {
		namespace := r.namespaceObject
		if _, deferred := bytecode.SplitDeferRequest(imp.specifier); deferred {
			namespace = r.deferredNamespaceObject
		}
		ns, err := namespace(src)
		if err != nil {
			return err
		}
		r.objSetOwnRaw(m.env, r.atoms.intern(imp.local), Obj(ns), moduleBindingFlags(imp.local))
		return nil
	}
	name := imp.imported
	if imp.isDefault {
		name = "default"
	}
	b, err := r.requireExport(src, name, src.Specifier)
	if err != nil {
		return err
	}
	return r.bindResolved(m.env, imp.local, b)
}

// bindResolved installs the binding an export resolved to.
func (r *Runtime) bindResolved(env Object, as string, b *exportBinding) error {
	if b.local == nsBindingName || b.local == deferredNSBindingName {
		// The export is another module's namespace rather than one of its
		// bindings.
		namespace := r.namespaceObject
		if b.local == deferredNSBindingName {
			namespace = r.deferredNamespaceObject
		}
		ns, err := namespace(b.module)
		if err != nil {
			return err
		}
		r.objSetOwnRaw(env, r.atoms.intern(as), Obj(ns), moduleBindingFlags(as))
		return nil
	}
	r.forwardBinding(env, as, b.module, b.local)
	return nil
}

// requireExportFrom resolves a name in the module a specifier names.
func (r *Runtime) requireExportFrom(m *Module, specifier, name string) (*exportBinding, error) {
	src, err := r.loadDependency(specifier, m.Specifier)
	if err != nil {
		return nil, err
	}
	return r.requireExport(src, name, specifier)
}

// forwardBinding installs an accessor that reads through to another module's
// binding, which is what makes an import live.
func (r *Runtime) forwardBinding(env Object, as string, src *Module, local string) {
	key := r.atoms.intern(local)
	bindObj := r.newObjExt(0, ClassObject, 0)
	r.objSetData(bindObj, &nsBindingGetterData{src: src, key: key, exported: as})
	getter := r.newNativeFuncWith("get "+as, 0, nsBindingGetterFn, Obj(bindObj))
	// An imported binding is read-only; assigning to one is a TypeError, which
	// falls out of defining no setter in strict mode, and module code is
	// always strict.
	r.defineAccessor(env, r.atoms.intern(as), getter, 0, moduleBindingFlags(as))
}

// readModuleBinding reads another module's binding, which is what both an
// import and a namespace's export resolve to.
//
// A cycle makes it possible to reach one before the module that owns it has run
// the declaration, and reading it then is the same ReferenceError that module's
// own code would get.
func (r *Runtime) readModuleBinding(src *Module, key Atom, as string) (Value, error) {
	v, err := r.getProp(src.env, key, Obj(src.env))
	if err != nil {
		return Undefined, err
	}
	if v.IsUninitialized() {
		return Undefined, r.throwReferenceError(
			"cannot access %q before it is initialized", as)
	}
	return v, nil
}

// moduleBindingFlags decides whether a module binding is part of the namespace.
//
// A module's environment doubles as its namespace object, so anything the
// compiler puts there for its own use -- the slot behind `export default`, or
// the private name a re-export imports under -- would otherwise show up as an
// export. Those names begin with a character no identifier may contain, which
// is what makes them safe to recognize.
func moduleBindingFlags(name string) propFlags {
	if isInternalModuleName(name) {
		return 0
	}
	return propEnumerable
}

// isInternalModuleName reports whether a binding is one the compiler
// synthesized rather than one the source named.
func isInternalModuleName(name string) bool {
	return len(name) > 0 && name[0] == '*'
}

// EvaluateModule evaluates a module and everything it depends on, returning a
// promise for the graph's completion.
//
// The walk is the specification's: depth-first over the dependencies in the
// order they were named, running each module's body once its own dependencies
// have run. A module that awaits at the top level does not hold up the walk --
// its body suspends and the walk carries on, so a sibling of it still runs --
// and the modules that depend on it are run later, when it finishes, in the
// order they were reached.
func (r *Runtime) EvaluateModule(m *Module) (Value, error) {
	defer r.hostLeave(r.hostEnter())
	b := r.levelBegin()
	defer r.levelEnd(b)
	return r.evaluateGraph(m)
}

// evaluateGraph is EvaluateModule at its level.
func (r *Runtime) evaluateGraph(m *Module) (Value, error) {
	if m.state == ModuleEvaluatingAsync || m.state == ModuleEvaluated {
		if m.cycleRoot != nil {
			// A module of a cycle is evaluated as part of its root, which is
			// what holds the promise for the whole group.
			m = m.cycleRoot
		}
	}
	if m.topLevel != nil {
		return Obj(m.topLevel.promise), nil
	}
	switch m.state {
	case ModuleUnlinked, ModuleLinking:
		if err := r.Link(m); err != nil {
			return Undefined, err
		}
	}
	sc := r.openHeld()
	defer r.closeHeld(sc)
	cap, err := r.newPromiseCapability(Obj(r.promiseCtor))
	if err != nil {
		return Undefined, err
	}
	m.topLevel = cap
	r.touchModule(m)

	var stack []*Module
	if _, evalErr := r.innerModuleEvaluation(m, &stack, 0); evalErr != nil {
		// Everything still on the stack failed with it: a module that cannot
		// finish leaves nothing behind that could be used.
		for _, mod := range stack {
			mod.evalFailed = true
			r.failModule(mod, evalErr)
			mod.asyncEval = false
		}
		if _, err := r.call(cap.reject, Undefined, []Value{r.thrownValue(evalErr)}); err != nil {
			return Undefined, err
		}
		return Obj(cap.promise), nil
	}
	if !m.asyncEval {
		if _, err := r.call(cap.resolve, Undefined, []Value{Undefined}); err != nil {
			return Undefined, err
		}
	}
	return Obj(cap.promise), nil
}

// innerModuleEvaluation is the depth-first walk, returning the index the next
// module in the walk should have.
//
// The indices are what find the cycles: a module whose lowest reachable index
// is its own is the root of one, and everything above it on the stack belongs
// to its group. A group finishes together, which is why the states are settled
// only when its root is reached.
func (r *Runtime) innerModuleEvaluation(m *Module, stack *[]*Module, index int) (int, error) {
	switch m.state {
	case ModuleEvaluatingAsync, ModuleEvaluated:
		return index, nil
	case ModuleFailed:
		return index, m.err
	case ModuleEvaluating:
		// Part of a cycle being walked, which the walk that started it
		// finishes.
		return index, nil
	}

	m.state = ModuleEvaluating
	m.dfsIndex, m.dfsAncestor = index, index
	m.pendingAsync = 0
	index++
	*stack = append(*stack, m)

	// A deferred dependency is not run here, only the parts of its graph
	// that await at the top level.
	for _, dep := range r.evaluationList(m) {
		var err error
		index, err = r.innerModuleEvaluation(dep, stack, index)
		if err != nil {
			return index, err
		}
		if dep.state == ModuleEvaluating {
			if dep.dfsAncestor < m.dfsAncestor {
				m.dfsAncestor = dep.dfsAncestor
			}
		} else {
			if dep.cycleRoot != nil {
				dep = dep.cycleRoot
			}
			if dep.state == ModuleFailed {
				return index, dep.err
			}
		}
		if dep.asyncEval {
			// The dependency has not finished, so this module waits for it
			// rather than running now.
			m.pendingAsync++
			dep.asyncParents = append(dep.asyncParents, m)
			r.touchModule(dep)
		}
	}

	switch {
	case m.pendingAsync > 0 || hasTLA(m):
		m.asyncEval = true
		r.asyncModuleOrder++
		m.asyncOrder = r.asyncModuleOrder
		if m.pendingAsync == 0 {
			if err := r.executeAsyncModule(m); err != nil {
				return index, err
			}
		}
	default:
		if err := r.executeModuleBody(m); err != nil {
			return index, err
		}
	}

	if m.dfsAncestor == m.dfsIndex {
		for {
			last := (*stack)[len(*stack)-1]
			*stack = (*stack)[:len(*stack)-1]
			if last.asyncEval {
				last.state = ModuleEvaluatingAsync
			} else {
				last.state = ModuleEvaluated
			}
			last.cycleRoot = m
			r.touchModule(last)
			if last == m {
				break
			}
		}
	}
	return index, nil
}

// executeModuleBody runs a module's body, which has no top-level await and so
// finishes before it returns -- or, for a synthetic module, gives its exports
// their values.
func (r *Runtime) executeModuleBody(m *Module) error {
	if m.hostEval != nil {
		return r.executeHostModule(m)
	}
	if m.synthetic != nil {
		var err error
		r.hostCall(func() {
			// The values are the list's alone until they are the module's.
			var exports []NativeExport
			exports, err = m.synthetic()
			if err != nil || r.stopped != nil {
				return
			}
			for _, e := range exports {
				if _, ok := m.exports[e.Name]; !ok {
					err = r.throwReferenceError("the module %q does not export %q", m.Specifier, e.Name)
					return
				}
				r.objSetOwnRaw(m.env, r.atoms.intern(e.Name), e.Value, propEnumerable)
			}
		})
		if r.stopped != nil {
			return r.stopped
		}
		return err
	}
	cl := r.prepareIn(m.fn, m.env)
	// Module code has undefined as its top-level `this`.
	_, err := r.runProgram(cl, Undefined)
	return err
}

func (r *Runtime) executeHostModule(m *Module) error {
	var err error
	r.hostCall(func() {
		for _, k := range m.hostLocals {
			r.objSetOwnRaw(m.env, k, Undefined, 0)
		}
		defer r.closeHeld(r.openHeld())
		namespaces := make([]Object, len(m.requests))
		for i, request := range m.requests {
			var dep *Module
			dep, err = r.loadDependency(request, m.Specifier)
			if err != nil {
				return
			}
			namespaces[i], err = r.namespaceObject(dep)
			if err != nil {
				return
			}
			r.heap.PinRef(heap.Ref(namespaces[i]))
		}
		var values []Value
		values, err = m.hostEval(namespaces)
		if err != nil {
			return
		}
		for i, v := range values {
			if i < len(m.hostLocals) {
				r.objSetOwnRaw(m.env, m.hostLocals[i], v, 0)
			}
		}
	})
	if r.stopped != nil {
		return r.stopped
	}
	return err
}

// executeAsyncModule starts a module whose body awaits at the top level.
//
// The body suspends at its first await, and what happens when it finishes is
// arranged here: the modules waiting on it are run then, and the promise for
// the graph settles.
func asyncModuleFulfilledFn(rt *Runtime, _ Value, _ []Value) (Value, error) {
	m := rt.objData(rt.capture(0).Object()).(*Module)
	b := rt.below
	rt.below = belowHolds // the bodies it runs are for a level that holds nothing
	rt.asyncModuleFulfilled(m)
	rt.below = b
	return Undefined, nil
}

func asyncModuleRejectedFn(rt *Runtime, _ Value, a []Value) (Value, error) {
	m := rt.objData(rt.capture(0).Object()).(*Module)
	rt.asyncModuleRejected(m, arg(a, 0))
	return Undefined, nil
}

func (r *Runtime) executeAsyncModule(m *Module) error {
	cl := r.prepareIn(m.fn, m.env)
	gen, err := r.newGenerator(cl, Undefined, nil, 0, true, Undefined)
	if err != nil {
		return err
	}
	g := r.genOf(gen)
	g.level = true
	promise := r.runAsync(g)
	modObj := r.newObjExt(0, ClassObject, 0)
	r.objSetData(modObj, m)
	onFulfilled, onRejected := r.newNativeFuncPairWith(0, 1,
		asyncModuleFulfilledFn, asyncModuleRejectedFn, Obj(modObj))
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.heap.PinRef(heap.Ref(onFulfilled))
	r.heap.PinRef(heap.Ref(onRejected))
	r.promiseThen(r.toPromise(promise), Obj(onFulfilled), Obj(onRejected))
	return nil
}

// asyncModuleFulfilled runs what was waiting on a module that has finished.
//
// The ones whose last dependency this was are run in the order they were
// reached, which is the order they would have run in had nothing awaited.
func (r *Runtime) asyncModuleFulfilled(m *Module) {
	if m.state == ModuleFailed {
		return
	}
	m.asyncEval = false
	m.state = ModuleEvaluated
	if m.topLevel != nil {
		r.call(m.topLevel.resolve, Undefined, []Value{Undefined})
	}

	var ready []*Module
	r.gatherAvailableAncestors(m, &ready)
	sort.SliceStable(ready, func(i, j int) bool {
		return ready[i].asyncOrder < ready[j].asyncOrder
	})
	for _, mod := range ready {
		switch {
		case mod.state == ModuleEvaluated || mod.state == ModuleFailed:
			continue
		case hasTLA(mod):
			if err := r.executeAsyncModule(mod); err != nil {
				r.asyncModuleRejected(mod, r.thrownValue(err))
			}
		default:
			if err := r.executeModuleBody(mod); err != nil {
				r.asyncModuleRejected(mod, r.thrownValue(err))
				continue
			}
			mod.state = ModuleEvaluated
			mod.asyncEval = false
			if mod.topLevel != nil {
				r.call(mod.topLevel.resolve, Undefined, []Value{Undefined})
			}
		}
	}
}

// asyncModuleRejected fails a module and everything waiting on it.
func (r *Runtime) asyncModuleRejected(m *Module, reason Value) {
	if m.state == ModuleFailed {
		return
	}
	m.asyncEval = false
	m.evalFailed = true
	r.failModule(m, r.throw(reason))
	// The failure reaches this module's own waiter before the modules waiting
	// on it, so a graph settles from the leaf that failed outwards.
	if m.topLevel != nil {
		r.call(m.topLevel.reject, Undefined, []Value{reason})
	}
	for _, parent := range m.asyncParents {
		r.asyncModuleRejected(parent, reason)
	}
}

// gatherAvailableAncestors collects the modules whose last outstanding
// dependency has just finished, and so are ready to run.
func (r *Runtime) gatherAvailableAncestors(m *Module, ready *[]*Module) {
	for _, parent := range m.asyncParents {
		if containsModule(*ready, parent) {
			continue
		}
		if root := parent.cycleRoot; root != nil && root.state == ModuleFailed {
			continue
		}
		if parent.pendingAsync > 0 {
			parent.pendingAsync--
		}
		if parent.pendingAsync != 0 {
			continue
		}
		*ready = append(*ready, parent)
		if !hasTLA(parent) {
			// A module with nothing of its own to await finishes as soon as it
			// runs, so whatever waits on it is ready too.
			r.gatherAvailableAncestors(parent, ready)
		}
	}
}

func containsModule(list []*Module, m *Module) bool {
	for _, x := range list {
		if x == m {
			return true
		}
	}
	return false
}

// HasModule reports whether the runtime has a module under specifier: one
// loaded, compiled, or defined by the host.
func (r *Runtime) HasModule(specifier string) bool {
	_, ok := r.modules[specifier]
	return ok
}

// ModuleResultHold keeps a module evaluation promise marked as handled by the
// host until Release is called, without allocating an escaping Go closure.
type ModuleResultHold struct {
	p   *promiseData
	was bool
}

// Release restores the promise's unhandled state if it is still pending.
func (h ModuleResultHold) Release() {
	if h.p != nil && h.p.state == promisePending {
		h.p.handled = h.was
	}
}

// HoldModuleResult marks a promise from EvaluateModule as one the host is
// waiting on, until the returned hold is released: a rejection meanwhile is
// the host's, which ModuleResult gives it as the evaluation's error, not one
// for OnUnhandledRejection. Once released, a promise still pending is as any
// other, reported if it rejects with nothing to take it.
func (r *Runtime) HoldModuleResult(promise Value) ModuleResultHold {
	if !promise.IsObject() {
		return ModuleResultHold{}
	}
	p, _ := r.objData(promise.Object()).(*promiseData)
	if p == nil {
		return ModuleResultHold{}
	}
	was := p.handled
	p.handled = true
	return ModuleResultHold{p: p, was: was}
}

// ModuleResult reports what a promise from EvaluateModule has settled to: the
// failure of a graph that failed, and nothing for one that finished or is still
// waiting on the host.
func (r *Runtime) ModuleResult(promise Value) error {
	if !promise.IsObject() {
		return nil
	}
	p, _ := r.objData(promise.Object()).(*promiseData)
	if p == nil || p.state != promiseRejected {
		return nil
	}
	p.handled = true
	return r.throw(p.value)
}

// resolvedNameOf asks the loader what a request resolves to, so that the
// dependency can be found in the module table.
func (r *Runtime) resolvedNameOf(request, referrer string) string {
	request, _ = bytecode.SplitDeferRequest(request)
	request, _ = bytecode.SplitSourceRequest(request)
	specifier, typ := bytecode.SplitModuleRequest(request)
	if typ != "" {
		return bytecode.ModuleRequest(r.resolvedNameOf(specifier, referrer), typ)
	}
	if m := r.nativeModule(specifier); m != nil {
		return specifier
	}
	if m, ok := r.requested[[2]string{referrer, specifier}]; ok {
		return m.Specifier
	}
	if r.moduleLoader == nil {
		return specifier
	}
	var resolved string
	var err error
	r.hostCall(func() { _, resolved, err = r.moduleLoader(specifier, referrer) })
	if err != nil || r.stopped != nil {
		return specifier
	}
	return resolved
}

// scope returns the object a closure's unqualified names resolve against.
//
// Module code resolves against its own environment, which inherits from the
// global object; everything else resolves directly against the global object.
func (c *closure) scope() Object {
	if c.env != 0 {
		return c.env
	}
	return c.realm.globalScope()
}

// importCall is `import(...)`, `import.defer(...)` or `import.source(...)`,
// which phase says, and returns the promise it evaluates to.
//
// Each is an instruction of its own rather than a call of a function: a script
// has no function it could read, replace or call some other way, and no frame
// of one shows in a stack trace. A failure to resolve the specifier rejects
// the promise rather than throws.
func (r *Runtime) importCall(phase uint32, specifier, options Value) Value {
	result := r.newPromise()
	spec, err := r.toString(specifier)
	if err != nil {
		r.rejectPromise(result, r.thrownValue(err))
		return Obj(result)
	}
	typ, err := r.importAttributes(options)
	if err != nil {
		r.rejectPromise(result, r.thrownValue(err))
		return Obj(result)
	}
	request := bytecode.ModuleRequest(r.strGo(spec), typ)
	// The module is resolved against the code that asked for it, as a static
	// import is against its module -- found now, as the jobs that load it
	// run with nothing on the stack.
	referrer := r.activeReferrer()
	switch phase {
	case bytecode.ImportDefer:
		r.importDeferred(request, referrer, result)
	case bytecode.ImportSource:
		r.importSource(request, referrer, result)
	default:
		r.importEvaluated(request, referrer, result)
	}
	return Obj(result)
}

// importEvaluated settles import()'s promise with the module's namespace once
// the module has been evaluated.
func (r *Runtime) importEvaluated(request, referrer string, result Object) {
	// The module is fetched and evaluated in a job rather than here. A host's
	// loading is asynchronous even when this one's is not, and the difference
	// is observable: the code that asked for the module runs to the end of its
	// turn before the module is evaluated, so a dynamic import cannot preempt
	// the evaluation it was written inside.
	r.enqueueImport((*Runtime).runImportEvaluated, request, referrer, result)
}

type importEvalState struct {
	mod    *Module
	result Object
}

func importEvalFulfilledFn(rt *Runtime, _ Value, _ []Value) (Value, error) {
	st := rt.objData(rt.capture(0).Object()).(*importEvalState)
	ns, err := rt.namespaceObject(st.mod)
	if err != nil {
		rt.rejectPromise(st.result, rt.thrownValue(rt.wrapEvalError(err)))
		return Undefined, nil
	}
	rt.resolvePromise(st.result, Obj(ns))
	return Undefined, nil
}

func importEvalRejectedFn(rt *Runtime, _ Value, a []Value) (Value, error) {
	st := rt.objData(rt.capture(0).Object()).(*importEvalState)
	rt.rejectPromise(st.result, arg(a, 0))
	return Undefined, nil
}

func (r *Runtime) runImportEvaluated(request, referrer string, result Object) {
	r.whenFetched(request, referrer, fetchContinuation{
		kind:     fetchContEvaluated,
		request:  request,
		referrer: referrer,
		result:   result,
	})
}

func (r *Runtime) runImportEvaluatedFetched(request, referrer string, result Object, err error) {
	if err != nil {
		r.rejectPromise(result, r.thrownValue(r.wrapEvalError(err)))
		return
	}
	// A module that will not load, parse or link fails the way a static
	// import of it would, as an error the script can catch and inspect --
	// not as a Go error the host would have to interpret.
	mod, err := r.loadDependency(request, referrer)
	if err != nil {
		r.rejectPromise(result, r.thrownValue(r.wrapEvalError(err)))
		return
	}
	if err := r.Link(mod); err != nil {
		r.rejectPromise(result, r.thrownValue(r.wrapEvalError(err)))
		return
	}
	// Evaluation hands back a promise for the whole graph: a module that
	// awaits at the top level has not finished when this returns, and the
	// namespace is only handed over once it has.
	done, err := r.EvaluateModule(mod)
	if err != nil {
		r.rejectPromise(result, r.thrownValue(err))
		return
	}
	stObj := r.newObjExt(0, ClassObject, 0)
	r.objSetData(stObj, &importEvalState{mod: mod, result: result})
	onFulfilled, onRejected := r.newNativeFuncPairWith(0, 1,
		importEvalFulfilledFn, importEvalRejectedFn, Obj(stObj))
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.heap.PinRef(heap.Ref(onFulfilled))
	r.heap.PinRef(heap.Ref(onRejected))
	r.promiseThen(r.toPromise(done), Obj(onFulfilled), Obj(onRejected))
}

// importMeta returns the running module's import.meta object, creating it on
// first use.
//
// It is an ordinary object with no prototype, and the host is free to put
// whatever it likes on it -- the specification defines no properties at all.
// Each module gets its own, and the same one every time, so a module can use it
// as a place to keep something of its own.
//
// It lives in the module's environment under a name beginning with the
// character the synthesized bindings use, which no source name may contain, so
// it is neither exported nor visible to the module's own code.
func (r *Runtime) importMeta(env Object) Value {
	if env == 0 {
		return Undefined
	}
	key := r.atoms.intern("*meta*")
	if p := r.objGetOwn(env, key); p.ok() {
		return p.value()
	}
	o := r.newObj(0, ClassObject)
	meta := Obj(o)
	r.objSetOwnRaw(env, key, meta, 0)
	// What a module is told about itself is the host's to decide: the
	// specification leaves the object empty and names nothing to put in it.
	if r.onImportMeta != nil {
		r.onImportMeta(r.moduleOfEnv(env), o)
	}
	return meta
}

// moduleOfEnv is the specifier of the module whose environment this is.
func (r *Runtime) moduleOfEnv(env Object) string {
	for _, m := range r.modules {
		if m.env == env {
			return m.Specifier
		}
	}
	return ""
}

// OnImportMeta installs what fills in a module's import.meta.
//
// It is called once per module, the first time the module mentions import.meta,
// with the module's resolved specifier and the object to fill in. The
// specification says nothing about what belongs there -- a host that serves
// modules over HTTP and one that reads them from disk have different answers.
func (r *Runtime) OnImportMeta(fn func(specifier string, meta Object)) {
	r.onImportMeta = fn
}

// importAttributes reads the options of a dynamic import: an object, if there
// are any, whose with property is an object whose own enumerable properties
// are string-valued attributes. type is the only one there is, and what it
// asks for is returned.
func (r *Runtime) importAttributes(options Value) (string, error) {
	if options.IsUndefined() {
		return "", nil
	}
	if !options.IsObject() {
		return "", r.throwTypeError("the options of import() must be an object")
	}
	with, err := r.getProp(options.Object(), r.atoms.intern("with"), options)
	if err != nil {
		return "", err
	}
	if with.IsUndefined() {
		return "", nil
	}
	if !with.IsObject() {
		return "", r.throwTypeError("the with option of import() must be an object")
	}
	o := with.Object()
	keys, err := r.ownKeysOf(o, false)
	if err != nil {
		return "", err
	}
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	r.pinKeys(keys)
	typ := ""
	var unsupported string
	for _, key := range keys {
		enumerable, err := r.isEnumerable(o, key)
		if err != nil {
			return "", err
		}
		if !enumerable {
			continue
		}
		v, err := r.getProp(o, key, with)
		if err != nil {
			return "", err
		}
		if !v.IsString() {
			return "", r.throwTypeError("the import attribute %q must be a string", r.atoms.name(key))
		}
		switch name := r.atoms.name(key); name {
		case "type":
			typ = r.strGo(v.String())
		default:
			if unsupported == "" {
				unsupported = name
			}
		}
	}
	// Every attribute is read, and each checked to be a string, before one
	// is refused for not being supported.
	if unsupported != "" {
		return "", r.throwError(errSyntax, "unsupported import attribute %q", unsupported)
	}
	return typ, nil
}

// loadTypedModule loads a module its import attributes give a type: JSON,
// whose default export is the value the source parses to; text, whose
// default export is the source itself; or bytes, whose default export is a
// Uint8Array of the source over an immutable buffer. A module of a type is a
// different module from one of the same source without it.
func (r *Runtime) loadTypedModule(specifier, typ, referrer string) (*Module, error) {
	switch typ {
	case "json", "text", "bytes":
	default:
		return nil, r.throwTypeError("cannot import %q: unsupported module type %q", specifier, typ)
	}
	if r.moduleLoader == nil {
		return nil, r.throwError(errType,
			"cannot import %q: this runtime has no module loader", specifier)
	}
	var source, resolved string
	var err error
	r.hostCall(func() { source, resolved, err = r.moduleLoader(specifier, referrer) })
	if r.stopped != nil {
		return nil, r.stopped
	}
	if err != nil {
		return nil, r.loaderError(specifier, err)
	}
	return r.makeTypedModule(specifier, typ, source, resolved)
}

// makeTypedModule is the module of a type a loader's source makes, or the
// one made already from the module it resolved to.
func (r *Runtime) makeTypedModule(specifier, typ, source, resolved string) (*Module, error) {
	var err error
	key := bytecode.ModuleRequest(resolved, typ)
	if m, ok := r.modules[key]; ok {
		return m, nil
	}
	var v Value
	switch typ {
	case "json":
		var doc String
		if r.meter != nil {
			doc = r.newString(source)
		}
		if v, _, err = r.parseJSON(source, false, doc, 0); err != nil {
			return nil, err
		}
	case "text":
		v = Str(r.newString(source))
	case "bytes":
		buf := r.newObj(r.arrayBufferProto, ClassArrayBuffer)
		r.objSetData(buf, &arrayBufferData{bytes: []byte(source), immutable: true})
		v = Obj(r.newViewOf(r.typedArrayProtoFor(elemUint8), &typedArrayData{buffer: buf, kind: elemUint8, fixedLength: len(source)}))
	}
	m := r.newModule(key, nil)
	m.state = ModuleEvaluated
	r.objSetOwnRaw(m.env, r.atoms.intern("default"), v, propEnumerable)
	m.exports["default"] = "default"
	r.addModule(key, m)
	return m, nil
}

// moduleSourceError is what asking for a module's source gives where it has
// none. A module source is what a module of a kind that has one --
// WebAssembly, which a host gives (HostDefineModule) -- is before it is
// instantiated; a JavaScript module, and a JSON, text or bytes one, has
// none, and a source import of one fails to link.
func (r *Runtime) moduleSourceError(m *Module) error {
	return r.throwError(errSyntax, "the module %q has no source to import", m.Specifier)
}
