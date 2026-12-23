package vm

// Promises, and the async functions built on them.
//
// A promise is a value plus a state that changes at most once. Reactions are
// never run synchronously: settling a promise queues its reactions as jobs, and
// the queue drains between turns. That ordering guarantee is the whole point of
// the design -- a `then` callback must not run before the code that registered
// it has finished -- so it is enforced here rather than left to the caller.
//
// An async function is a generator whose suspensions are awaits. Each await
// hands its operand to the promise machinery, which resumes the generator when
// the operand settles. That is why generators had to come first.

type promiseState uint8

const (
	promisePending promiseState = iota
	promiseFulfilled
	promiseRejected
)

// promiseData is a promise's internal state.
type promiseData struct {
	state promiseState
	value Value

	// reactions are the callbacks waiting for the promise to settle. They are
	// cleared once it does, since a promise settles only once.
	reactions []reaction

	// handled records whether a rejection has been observed, which an unhandled
	// rejection reporter consults.
	handled bool
}

// reaction is one registered pair of callbacks plus the promise they resolve.
type reaction struct {
	onFulfilled Value
	onRejected  Value
	result      *Object
	// cap, where it is set, is the result capability in place of result:
	// a subclass's promise, which the job settles through its resolve and
	// reject, as PerformPromiseThen does with any capability.
	cap *promiseCapability
	// ctx is the async context where the reaction was registered, which
	// its job runs in, however the promise came to settle.
	ctx Value
	// gen, where it is set, is the generator an await resumes, in place of
	// the callbacks and the promise: see awaitPromise. resume says how.
	gen    *generator
	resume awaitKind
}

// awaitKind is how a settled await resumes the generator that waits on it.
type awaitKind uint8

const (
	// awaitAsync resumes an async function at its await.
	awaitAsync awaitKind = iota
	// awaitGenerator resumes an async generator at its await.
	awaitGenerator
	// awaitReturn resumes an async generator with the return its caller
	// asked for, once the value returned has settled.
	awaitReturn
	// awaitYield settles an async generator's request with the value it
	// yielded, once that has settled; a rejection is thrown at the yield.
	awaitYield
)

// awaitPromise is PerformPromiseThen(p, onFulfilled, onRejected) for an
// await, whose two functions only resume g and whose result capability is
// none: the job resumes g itself, with no function called and no promise
// made for nothing to read.
func (r *Runtime) awaitPromise(p *Object, g *generator, k awaitKind) {
	pd, ok := p.dataOf().(*promiseData)
	if !ok {
		return
	}
	rc := reaction{ctx: r.asyncCtx, gen: g, resume: k}
	if pd.state == promisePending {
		pd.reactions = append(pd.reactions, rc)
		return
	}
	r.enqueueReaction(pd, rc)
}

// awaitValue is awaitPromise(toPromise(v), g, k), without the promise where
// v is not an object: PromiseResolve makes one fulfilled with v, which
// nothing else can see, and PerformPromiseThen on a fulfilled promise
// queues its reaction at once. That job is queued instead.
func (r *Runtime) awaitValue(v Value, g *generator, k awaitKind) {
	if v.IsObject() {
		r.awaitPromise(r.toPromise(v), g, k)
		return
	}
	r.enqueueAwait(r.asyncCtx, g, k, v, false)
}

// enqueueAwait queues the job of an await's reaction: resuming g, as k
// says, with what the awaited promise settled to. It is a job of its own
// kind, which holds what it needs rather than a function that would.
func (r *Runtime) enqueueAwait(ctx Value, g *generator, k awaitKind, v Value, rejected bool) {
	r.microtasks = append(r.microtasks, job{
		realm: r.Realm, ctx: ctx, gen: g, value: v, await: k, rejected: rejected,
	})
}

// resumeAwait resumes g, which an await's reaction names, with the value
// the awaited promise settled to; k says how.
func (r *Runtime) resumeAwait(g *generator, k awaitKind, v Value, rejected bool) {
	switch {
	case k == awaitAsync && rejected:
		// A rejected await throws at the await expression, so a try inside
		// the body can catch it.
		g.awaitJob = true
		r.stepAsync(g, v, resumeThrow)
		g.awaitJob = false
	case k == awaitAsync:
		g.awaitJob = true
		r.stepAsync(g, v, resumeNext)
		g.awaitJob = false
	case rejected:
		// In an async generator a rejection is a throw where it waited: at
		// the await, at the yield -- a try round it can catch it, and an
		// uncaught one finishes the generator instead of leaving it
		// suspended -- or where a return was injected.
		r.stepAsyncGenerator(g, v, resumeThrow)
	case k == awaitGenerator:
		r.stepAsyncGenerator(g, v, resumeNext)
	case k == awaitReturn:
		r.stepAsyncGenerator(g, v, resumeReturn)
	default:
		r.finishAsyncRequest(g, false, Obj(r.iterResult(v, false)))
	}
}

func (r *Runtime) promiseOf(this Value, name string) (*promiseData, error) {
	if !this.IsObject() || this.Object().class != ClassPromise {
		return nil, r.throwTypeError("%s called on an incompatible receiver", name)
	}
	p, ok := this.Object().dataOf().(*promiseData)
	if !ok {
		return nil, r.throwTypeError("%s called on an uninitialized promise", name)
	}
	return p, nil
}

// newPromise returns a pending promise.
func (r *Runtime) newPromise() *Object {
	// The promise and its state are one allocation: neither outlives the
	// other, and a program that awaits makes a great many of them.
	po := &promiseObject{
		Object: Object{shape: rootFor(ClassPromise, r.proto.promise), class: ClassPromise, flags: objExtensible},
	}
	po.embedExt(&po.side)
	po.side.data = &po.state
	return &po.Object
}

// promiseObject is a promise together with the state it settles into.
type promiseObject struct {
	Object
	side  objectExt
	state promiseData
}

// resolvingFunctions makes the pair of functions that settle one promise.
//
// The two share a single flag rather than reading the promise's state, because
// the two can differ: resolving with a thenable starts an adoption that leaves
// the promise pending, and yet the promise is spoken for. A reject that follows
// -- from the rest of an executor, or from a throw after it -- does nothing.
//
// Each pair is its own: the job that adopts a thenable is given a fresh pair,
// so a throw after it resolves is ignored on its own account.
func (r *Runtime) resolvingFunctions(o *Object) (*Object, *Object) {
	// The two are made together and live together, so they share one
	// allocation, as do the flag and the promise they both close over.
	pair := &resolvingPair{promise: o}
	resolve, reject := r.newNativeFuncPair(1, 1,
		func(rt *Runtime, _ Value, args []Value) (Value, error) {
			if pair.settled {
				return Undefined, nil
			}
			pair.settled = true
			rt.resolvePromise(pair.promise, arg(args, 0))
			return Undefined, nil
		},
		func(rt *Runtime, _ Value, args []Value) (Value, error) {
			if pair.settled {
				return Undefined, nil
			}
			pair.settled = true
			rt.rejectPromise(pair.promise, arg(args, 0))
			return Undefined, nil
		})
	return resolve, reject
}

// resolvingPair is what a pair of resolving functions share: the promise they
// settle and the flag that says it is spoken for.
type resolvingPair struct {
	promise *Object
	settled bool
}

// resolvePromise settles a promise with a value.
//
// A thenable value is adopted rather than stored: resolving with a promise
// makes this promise follow it, which is what lets `return somePromise` inside
// a then callback flatten.
func (r *Runtime) resolvePromise(o *Object, v Value) {
	p, ok := o.dataOf().(*promiseData)
	if !ok || p.state != promisePending {
		return
	}

	// Resolving a promise with itself is a TypeError rather than a hang.
	if v.IsObject() && v.Object() == o {
		r.rejectPromise(o, Obj(r.newError(errType, "a promise cannot resolve to itself")))
		return
	}

	if v.IsObject() {
		then, err := r.getProp(v.Object(), atomThen, v)
		if err != nil {
			r.rejectPromise(o, thrownValue(err))
			return
		}
		if isCallable(then) {
			// Adopting a thenable happens in a job, not synchronously, so that
			// the ordering guarantee holds for it too.
			r.enqueueJob(func() {
				resolveFn, rejectFn := r.resolvingFunctions(o)
				if _, err := r.call(then, v, []Value{Obj(resolveFn), Obj(rejectFn)}); err != nil {
					// The throw is only heard if the thenable had not already
					// settled the promise, which is the pair's business.
					if _, err := r.call(Obj(rejectFn), Undefined,
						[]Value{thrownValue(err)}); err != nil {
						return
					}
				}
			})
			return
		}
	}

	p.state = promiseFulfilled
	p.value = v
	r.scheduleReactions(p)
}

// rejectPromise settles a promise with a reason.
func (r *Runtime) rejectPromise(o *Object, reason Value) {
	p, ok := o.dataOf().(*promiseData)
	if !ok || p.state != promisePending {
		return
	}
	p.state = promiseRejected
	p.value = reason
	if len(p.reactions) == 0 {
		// Nothing is waiting for it yet, which may mean nothing ever will.
		// Whether that is so is not known until the turn ends: a handler
		// attached later in the same turn is still in time.
		r.maybeUnhandled = append(r.maybeUnhandled, o)
	}
	r.scheduleReactions(p)
}

// OnUnhandledRejection installs what to call for a promise that was rejected
// and that nothing was waiting for.
//
// It is called at the end of the turn in which the rejection happened, because
// a handler attached later in that turn is still in time -- which is what makes
// `const p = fetch(...); p.catch(...)` on the next line not a report. A handler
// attached after that is too late, exactly as it is in a browser.
func (r *Runtime) OnUnhandledRejection(fn func(reason Value, promise Value)) {
	r.onUnhandledRejection = fn
}

// OnUncaughtException installs what to call with an exception nothing in
// the script can catch: one a queueMicrotask callback, a finalization
// callback, or a Promise subclass's resolve or reject called by a
// reaction's job throws. Without one, such an exception is dropped.
func (r *Runtime) OnUncaughtException(fn func(err error)) {
	r.onUncaughtException = fn
}

// reportUnhandledRejections tells the host about the rejections nothing took.
func (r *Runtime) reportUnhandledRejections() {
	if len(r.maybeUnhandled) == 0 {
		return
	}
	pending := r.maybeUnhandled
	r.maybeUnhandled = nil
	for _, o := range pending {
		// The preceding callback may have cleared or replaced the handler.
		handler := r.onUnhandledRejection
		if handler == nil {
			return
		}
		p, ok := o.dataOf().(*promiseData)
		if !ok || p.state != promiseRejected || p.handled {
			continue
		}
		// Reporting counts as handling: a promise is reported once, however
		// many turns it survives.
		p.handled = true
		handler(p.value, Obj(o))
	}
}

// scheduleReactions queues the callbacks of a promise that has just settled.
func (r *Runtime) scheduleReactions(p *promiseData) {
	reactions := p.reactions
	p.reactions = nil
	for _, rc := range reactions {
		r.enqueueReaction(p, rc)
	}
}

// enqueueReaction queues one reaction against a settled promise.
//
// The job's function holds only what it reads -- the handler the outcome
// picks, the promise or capability it settles and the outcome -- rather
// than the reaction, and settles an intrinsic promise in place: only a
// subclass's capability is settled through functions, out of line.
func (r *Runtime) enqueueReaction(p *promiseData, rc reaction) {
	state, value := p.state, p.value
	if state == promiseRejected {
		p.handled = true
	}
	if rc.gen != nil {
		r.enqueueAwait(rc.ctx, rc.gen, rc.resume, value, state == promiseRejected)
		return
	}
	rejected, handler, result, cap := state == promiseRejected, rc.onFulfilled, rc.result, rc.cap
	if rejected {
		handler = rc.onRejected
	}
	r.enqueueJobIn(rc.ctx, func() {
		if !isCallable(handler) {
			// Without a handler the outcome passes straight through, which is
			// what makes a then chain propagate a rejection.
			switch {
			case cap != nil:
				r.settleCapability(cap, value, rejected, false)
			case rejected:
				r.rejectPromise(result, value)
			default:
				r.resolvePromise(result, value)
			}
			return
		}
		res, err := r.call(handler, Undefined, []Value{value})
		if err != nil {
			// A handler that throws rejects the promise it resolves, rather
			// than propagating out of the job queue.
			if cap != nil {
				r.settleCapability(cap, thrownValue(err), true, false)
			} else {
				r.rejectPromise(result, thrownValue(err))
			}
			return
		}
		if cap != nil {
			r.settleCapability(cap, res, false, true)
		} else {
			r.resolvePromise(result, res)
		}
	})
}

// settleCapability settles a reaction's capability, a subclass's promise,
// through the capability's own functions: resolve with v, or reject with
// it. One of those that throws is the job's exception, which nothing in
// the script can catch (OnUncaughtException).
//
// Under WithNodeQuirks a resolve that throws is followed by the reject,
// given the exception, and where the job's handler ran and returned
// (ran), a reject that throws by the reject again, given that exception:
// what reaches the host is the last one.
func (r *Runtime) settleCapability(cap *promiseCapability, v Value, rejected, ran bool) {
	var err error
	if rejected {
		_, err = r.call(cap.reject, Undefined, []Value{v})
	} else if _, err = r.call(cap.resolve, Undefined, []Value{v}); r.nodeQuirks && isThrown(err) {
		_, err = r.call(cap.reject, Undefined, []Value{thrownValue(err)})
		if ran && isThrown(err) {
			_, err = r.call(cap.reject, Undefined, []Value{thrownValue(err)})
		}
	}
	if err != nil {
		r.reportUncaught(err)
	}
}

// isThrown reports whether err is an exception the script threw, rather
// than what stops it: an interrupt, a limit.
func isThrown(err error) bool {
	_, ok := err.(*Thrown)
	return ok
}

// thrownValue extracts the JavaScript value from an engine error, so that a Go
// error crossing into promise machinery still carries something catchable.
func thrownValue(err error) Value {
	if t, ok := err.(*Thrown); ok {
		return t.Value
	}
	return Str(NewString(err.Error()))
}

// enqueueJob adds a microtask, which runs in the async context it was queued
// in.
func (r *Runtime) enqueueJob(fn func()) {
	r.enqueueJobIn(r.asyncCtx, fn)
}

// enqueueJobIn adds a microtask that runs in the async context ctx.
func (r *Runtime) enqueueJobIn(ctx Value, fn func()) {
	r.microtasks = append(r.microtasks, job{run: fn, realm: r.Realm, ctx: ctx})
}

// job is a queued microtask, the realm that queued it, which it runs in --
// what it makes without calling a function, a module it loads, a promise it
// settles, is that realm's -- and the async context it runs in.
//
// An await's reaction, which every await of an async function or an async
// generator queues, is a job without a function: gen is resumed with
// value, as await and rejected say (see resumeAwait). A function holding
// them would be two allocations a resumption.
type job struct {
	run      func()
	realm    *Realm
	ctx      Value
	gen      *generator
	value    Value
	await    awaitKind
	rejected bool
}

// call runs what the job does.
func (j *job) call(r *Runtime) {
	if j.gen != nil {
		r.resumeAwait(j.gen, j.await, j.value, j.rejected)
		return
	}
	j.run()
}

// runJob runs a job in its realm and its async context, and puts back the
// context there was before.
func (r *Runtime) runJob(j job) {
	prevCtx := r.asyncCtx
	r.asyncCtx = j.ctx
	if j.realm == nil || j.realm == r.Realm {
		j.call(r)
		r.asyncCtx = prevCtx
		return
	}
	prev := r.Realm
	r.Realm = j.realm
	defer func() { r.Realm, r.asyncCtx = prev, prevCtx }()
	j.call(r)
	settleSites[struct{}](r)
}

// DrainJobs runs queued microtasks until none remain.
//
// A job may queue more jobs, which is how a chain of thens progresses. A chain
// that queues itself forever is a loop like any other, which the host's
// deadline stops -- the queue checks for one between its jobs -- and a count
// of jobs would stop a program that is only long, as V8 does not.
func (r *Runtime) DrainJobs() error {
	if r.stopped != nil {
		return r.stopped
	}
	if r.frameDepth == 0 && r.HasPendingJobs() {
		r.turnStarts()
	}
	for {
		if err := r.runMicrotasks(); err != nil {
			return err
		}
		// Between jobs is where a finalization callback belongs: it is a job
		// of its own, and one queued by the collector between turns has no
		// other moment to run. It may queue more.
		r.runCleanups()
		if r.HasPendingJobs() {
			continue
		}
		// What another goroutine finished for the runtime is a task: it runs
		// once the microtasks are done, one at a time, and the microtasks
		// each queues run before the next, as they do after a message event
		// or an I/O callback in a browser or node.
		ran, err := r.runHostJob()
		if err != nil {
			return err
		}
		if !ran && !r.HasPendingJobs() {
			break
		}
	}
	// The turn is over, so a rejection nothing has taken by now is one nothing
	// is going to take. Reporting may itself queue jobs -- a handler that
	// prints is script -- so the queue is drained again.
	for len(r.maybeUnhandled) != 0 {
		r.reportUnhandledRejections()
		if err := r.runMicrotasks(); err != nil {
			return err
		}
		// A host callback may reject another promise without queuing a job.
		if len(r.maybeUnhandled) != 0 {
			if err := r.checkInterrupt(); err != nil {
				return err
			}
		}
	}
	r.endTurn()
	return nil
}

// runMicrotasks runs queued microtasks until none remain, or an interrupt
// stops them.
func (r *Runtime) runMicrotasks() error {
	for r.jobHead < len(r.microtasks) {
		j := r.microtasks[r.jobHead]
		r.microtasks[r.jobHead] = job{}
		r.jobHead++
		if r.jobHead == len(r.microtasks) {
			// The queue is empty, and is filled again from its start.
			r.microtasks, r.jobHead = r.microtasks[:0], 0
		} else if r.jobHead >= 64 && 2*r.jobHead >= len(r.microtasks) {
			// A queue that never empties is moved down, rather than grow
			// with the jobs that have run.
			n := copy(r.microtasks, r.microtasks[r.jobHead:])
			clear(r.microtasks[n:])
			r.microtasks, r.jobHead = r.microtasks[:n], 0
		}
		r.runJob(j)
		// A job that met an interrupt has turned it into a rejection, or
		// dropped it; the queue stops here all the same.
		if err := r.checkInterrupt(); err != nil {
			return err
		}
	}
	return nil
}

// HasPendingJobs reports whether any microtask is queued.
func (r *Runtime) HasPendingJobs() bool { return r.jobHead < len(r.microtasks) }

// promiseThen registers a reaction and returns the promise it resolves.
func (r *Runtime) promiseThen(o *Object, onFulfilled, onRejected Value) *Object {
	result := r.newPromise()
	r.promiseThenInto(o, onFulfilled, onRejected, result)
	return result
}

// promiseThenInto registers a reaction that settles a promise the caller
// already has, which is PerformPromiseThen with a result capability.
func (r *Runtime) promiseThenInto(o *Object, onFulfilled, onRejected Value, result *Object) {
	p, ok := o.dataOf().(*promiseData)
	if !ok {
		return
	}
	r.addReaction(p, reaction{onFulfilled: onFulfilled, onRejected: onRejected, result: result, ctx: r.asyncCtx})
}

// addReaction registers rc on p: it waits while p is pending, and its job
// is queued at once if p has settled.
func (r *Runtime) addReaction(p *promiseData, rc reaction) {
	if p.state == promisePending {
		p.reactions = append(p.reactions, rc)
		return
	}
	r.enqueueReaction(p, rc)
}

// promiseCapability is a promise together with the two functions that settle
// it, which is how the specification hands one around.
//
// It exists so that a subclass can take part: Promise.resolve called on a
// subclass has to produce an instance of that subclass, which means going
// through its constructor rather than building an intrinsic promise.
type promiseCapability struct {
	promise *Object
	resolve Value
	reject  Value
}

// newPromiseCapability builds a promise using the given constructor.
func (r *Runtime) newPromiseCapability(ctor Value) (*promiseCapability, error) {
	if !ctor.IsObject() {
		return nil, r.throwTypeError("a promise constructor is required")
	}
	if ctor.Object() == r.promiseCtor {
		// The intrinsic constructor is known not to do anything observable, so
		// the whole executor dance is skipped.
		o := r.newPromise()
		resolve, reject := r.resolvingFunctions(o)
		return &promiseCapability{
			promise: o,
			resolve: Obj(resolve),
			reject:  Obj(reject),
		}, nil
	}

	// The two slots start as undefined rather than as the zero Value, so that
	// the guard below can tell "not yet supplied" from "supplied".
	cap := &promiseCapability{resolve: Undefined, reject: Undefined}
	executor := r.newNativeFunc("", 2, func(rt *Runtime, _ Value, a []Value) (Value, error) {
		if !cap.resolve.IsUndefined() || !cap.reject.IsUndefined() {
			return Undefined, rt.throwTypeError("the promise resolvers were supplied twice")
		}
		cap.resolve, cap.reject = arg(a, 0), arg(a, 1)
		return Undefined, nil
	})
	res, err := r.construct(ctor, []Value{Obj(executor)})
	if err != nil {
		return nil, err
	}
	if !isCallable(cap.resolve) || !isCallable(cap.reject) {
		return nil, r.throwTypeError("the promise constructor did not supply resolve and reject")
	}
	if !res.IsObject() {
		return nil, r.throwTypeError("the promise constructor did not return an object")
	}
	cap.promise = res.Object()
	return cap, nil
}

// speciesConstructor finds the constructor a derived object should be built
// with, which is what lets a subclass decide what its methods return.
func (r *Runtime) speciesConstructor(o *Object, fallback *Object) (Value, error) {
	c, err := r.getProp(o, atomConstructor, Obj(o))
	if err != nil {
		return Undefined, err
	}
	if c.IsUndefined() {
		return Obj(fallback), nil
	}
	if !c.IsObject() {
		return Undefined, r.throwTypeError("the constructor property must be an object")
	}
	sp, err := r.getProp(c.Object(), r.atoms.internSymbol(r.wellKnown.species), c)
	if err != nil {
		return Undefined, err
	}
	if sp.IsNullish() {
		return Obj(fallback), nil
	}
	if !sp.IsObject() || sp.Object().fn() == nil || sp.Object().fn().ctorKind == ctorNone {
		return Undefined, r.throwTypeError("the species is not a constructor")
	}
	return sp, nil
}

// defSpecies gives a constructor the Symbol.species accessor, which by default
// simply hands back the constructor a method was reached through, and
// returns its getter.
func (r *Runtime) defSpecies(ctor *Object) *Object {
	get := r.newNativeFunc("get [Symbol.species]", 0,
		func(rt *Runtime, this Value, args []Value) (Value, error) { return this, nil })
	r.defineAccessor(ctor, r.atoms.internSymbol(r.wellKnown.species), get, nil, propConfigurable)
	return get
}

// promiseThenSpecies is then with the result built by the species constructor,
// so that a subclass's then returns an instance of the subclass. That
// promise is the reaction's capability, which its one job settles, so that
// it settles in the same turn as an intrinsic promise would.
func (r *Runtime) promiseThenSpecies(o *Object, onFulfilled, onRejected Value) (Value, error) {
	ctor, err := r.speciesConstructor(o, r.promiseCtor)
	if err != nil {
		return Undefined, err
	}
	if ctor.IsObject() && ctor.Object() == r.promiseCtor {
		return Obj(r.promiseThen(o, onFulfilled, onRejected)), nil
	}
	cap, err := r.newPromiseCapability(ctor)
	if err != nil {
		return Undefined, err
	}
	p, ok := o.dataOf().(*promiseData)
	if !ok {
		return Undefined, r.throwTypeError("Promise.prototype.then called on an uninitialized promise")
	}
	r.addReaction(p, reaction{onFulfilled: onFulfilled, onRejected: onRejected, cap: cap, ctx: r.asyncCtx})
	return Obj(cap.promise), nil
}

func (r *Runtime) initPromiseBuiltins() {
	r.proto.promise = newObject(r.proto.object, ClassObject)
	p := r.proto.promise

	ctor := r.newCtor("Promise", 1, p, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if err := rt.requireNew("Promise"); err != nil {
			return Undefined, err
		}
		executor := arg(args, 0)
		if !isCallable(executor) {
			return Undefined, rt.throwTypeError("the Promise executor must be a function")
		}
		// The prototype is read here, before the executor runs: a getter that
		// throws stops the construction rather than the executor.
		proto, err := rt.protoFromNewTargetErr(rt.proto.promise)
		if err != nil {
			return Undefined, err
		}
		o := newObject(proto, ClassPromise)
		o.setData(&promiseData{})
		// The pair the executor is handed are anonymous, which a script can
		// check.
		resolveFn, rejectFn := rt.resolvingFunctions(o)
		// The executor runs synchronously, unlike everything else here.
		if _, err := rt.call(executor, Undefined, []Value{Obj(resolveFn), Obj(rejectFn)}); err != nil {
			// A throw rejects the promise through the same pair, so an
			// executor that has already resolved is not overruled by its own
			// failure afterwards.
			if _, err := rt.call(Obj(rejectFn), Undefined, []Value{thrownValue(err)}); err != nil {
				return Undefined, err
			}
		}
		return Obj(o), nil
	})

	r.promiseCtor = ctor
	r.defSpecies(ctor)

	r.defMethod(ctor, "resolve", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		if !this.IsObject() {
			return Undefined, rt.throwTypeError("Promise.resolve requires a constructor receiver")
		}
		// A promise already built by this very constructor is handed back
		// unchanged rather than wrapped in another.
		if v.IsObject() && v.Object().class == ClassPromise {
			c, err := rt.getProp(v.Object(), atomConstructor, v)
			if err != nil {
				return Undefined, err
			}
			if c.SameValue(this) {
				return v, nil
			}
		}
		cap, err := rt.newPromiseCapability(this)
		if err != nil {
			return Undefined, err
		}
		if _, err := rt.call(cap.resolve, Undefined, []Value{v}); err != nil {
			return Undefined, err
		}
		return Obj(cap.promise), nil
	})
	r.defMethod(ctor, "reject", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if !this.IsObject() {
			return Undefined, rt.throwTypeError("Promise.reject requires a constructor receiver")
		}
		cap, err := rt.newPromiseCapability(this)
		if err != nil {
			return Undefined, err
		}
		if _, err := rt.call(cap.reject, Undefined, []Value{arg(args, 0)}); err != nil {
			return Undefined, err
		}
		return Obj(cap.promise), nil
	})

	r.defMethod(ctor, "all", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.promiseCombinator(this, arg(args, 0), combinatorAll)
	})
	r.defMethod(ctor, "allSettled", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.promiseCombinator(this, arg(args, 0), combinatorAllSettled)
	})
	// The keyed forms take an object rather than an iterable, and settle on
	// an object with the same keys.
	r.defMethod(ctor, "allKeyed", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.combinePromises(this, arg(args, 0), combinatorAll, true)
	})
	r.defMethod(ctor, "allSettledKeyed", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.combinePromises(this, arg(args, 0), combinatorAllSettled, true)
	})
	r.defMethod(ctor, "race", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.promiseCombinator(this, arg(args, 0), combinatorRace)
	})
	r.defMethod(ctor, "any", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		return rt.promiseCombinator(this, arg(args, 0), combinatorAny)
	})

	r.defMethod(p, "then", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if _, err := rt.promiseOf(this, "Promise.prototype.then"); err != nil {
			return Undefined, err
		}
		return rt.promiseThenSpecies(this.Object(), arg(args, 0), arg(args, 1))
	})
	r.defMethod(p, "catch", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		// Generic: it is `this.then(undefined, onRejected)` and nothing else,
		// so anything with a then will do.
		return rt.invokeThen(this, Undefined, arg(args, 0))
	})
	r.defMethod(p, "finally", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if !this.IsObject() {
			return Undefined, rt.throwTypeError(
				"Promise.prototype.finally requires an object")
		}
		cb := arg(args, 0)
		if !isCallable(cb) {
			// Not callable: the same value is handed to then for both halves,
			// which then will ignore.
			return rt.invokeThen(this, cb, cb)
		}
		// The callback's result is awaited before the outcome is passed on, so
		// `finally(() => sleep())` delays what follows it. Which constructor
		// that promise comes from is the receiver's species.
		ctor, err := rt.speciesConstructor(this.Object(), rt.promiseCtor)
		if err != nil {
			return Undefined, err
		}
		after := func(carry func(Value) (Value, error)) *Object {
			return rt.newNativeFunc("", 1, func(rt *Runtime, _ Value, a []Value) (Value, error) {
				arg0 := arg(a, 0)
				res, err := rt.call(cb, Undefined, nil)
				if err != nil {
					return Undefined, err
				}
				p, err := rt.promiseResolveWith(ctor, res)
				if err != nil {
					return Undefined, err
				}
				thunk := rt.newNativeFunc("", 0,
					func(rt *Runtime, _ Value, _ []Value) (Value, error) {
						return carry(arg0)
					})
				// One argument, which is what a then that counts them sees.
				return rt.invokeThen(p, Obj(thunk))
			})
		}
		onFulfilled := after(func(v Value) (Value, error) { return v, nil })
		onRejected := after(func(v Value) (Value, error) { return Undefined, rt.throw(v) })
		return rt.invokeThen(this, Obj(onFulfilled), Obj(onRejected))
	})

	r.defToStringTag(p, "Promise")
}

// combinatorKind selects which of the Promise combinators is being built.
type combinatorKind uint8

const (
	combinatorAll combinatorKind = iota
	combinatorAllSettled
	combinatorRace
	combinatorAny
)

// promiseCombinator implements Promise.all and its relatives.
func (r *Runtime) promiseCombinator(ctor Value, iterable Value, kind combinatorKind) (Value, error) {
	return r.combinePromises(ctor, iterable, kind, false)
}

// combinePromises is promiseCombinator, and with keyed Promise.allKeyed and
// Promise.allSettledKeyed: the elements are then the values of the argument's
// own enumerable properties, and the result an object with the same keys.
func (r *Runtime) combinePromises(ctor Value, iterable Value, kind combinatorKind, keyed bool) (Value, error) {
	// The receiver is the constructor, so a subclass's Promise.all yields an
	// instance of the subclass. Anything that is not a constructor is refused
	// before the iterable is touched.
	cap, err := r.newPromiseCapability(ctor)
	if err != nil {
		return Undefined, err
	}
	result := cap.promise
	// Settling can fail: the capability belongs to whatever constructor the
	// combinator was called on, and that constructor's resolve is a function
	// like any other. A throw from it rejects the result instead, which is
	// what IfAbruptRejectPromise does at every step of the specification.
	settle := func(v Value) error {
		_, err := r.call(cap.resolve, Undefined, []Value{v})
		return err
	}
	fail := func(v Value) { r.call(cap.reject, Undefined, []Value{v}) }

	// The constructor's own resolve is looked up once, before anything is
	// iterated, and used for every element. That is what lets a subclass see
	// each value go past -- and looking it up once means a resolve that
	// replaces itself mid-iteration does not take effect.
	resolveFn, err := r.getProp(ctor.Object(), r.atoms.intern("resolve"), ctor)
	if err != nil {
		fail(thrownValue(err))
		return Obj(result), nil
	}
	if !isCallable(resolveFn) {
		fail(thrownValue(r.throwTypeError("the promise constructor has no resolve method")))
		return Obj(result), nil
	}
	if keyed && !iterable.IsObject() {
		fail(thrownValue(r.throwTypeError("%s is not an object", r.describe(iterable))))
		return Obj(result), nil
	}

	// walk hands each element to visit: the values an iterable produces, or
	// the values of an object's own enumerable properties, whose keys are
	// kept for the result. An undefined value is an element like any other.
	var keys []Atom
	walk := func(visit func(Value) error) error { return r.iterate(iterable, visit) }
	if keyed {
		walk = func(visit func(Value) error) error {
			o := iterable.Object()
			all, err := r.ownKeysOf(o, true)
			if err != nil {
				return err
			}
			for _, key := range all {
				enumerable, err := r.isEnumerable(o, key)
				if err != nil {
					return err
				}
				if !enumerable {
					continue
				}
				v, err := r.getProp(o, key, iterable)
				if err != nil {
					return err
				}
				keys = append(keys, key)
				if err := visit(v); err != nil {
					return err
				}
			}
			return nil
		}
	}
	// collect makes the settled values into what the combinator settles on.
	collect := func(values []Value) Value {
		if !keyed {
			return Obj(r.newArrayFrom(values))
		}
		o := newObject(nil, ClassObject)
		for i, key := range keys {
			o.setOwnRaw(key, values[i], propDefault)
		}
		return Obj(o)
	}

	// The elements are resolved as they arrive rather than collected first,
	// because the resolve is allowed to throw and that has to stop the
	// iteration: an iterator that never finishes on its own would otherwise be
	// drained forever. The count starts at one for the iteration itself, so
	// that a run of already-settled promises cannot conclude the whole thing
	// before the last element has been seen.
	var values []Value
	remaining := 1
	finish := func() error {
		remaining--
		if remaining != 0 {
			return nil
		}
		if kind == combinatorAny {
			fail(Obj(r.aggregateRejections(values)))
			return nil
		}
		return settle(collect(values))
	}

	iterErr := walk(func(item Value) error {
		idx := len(values)
		values = append(values, Undefined)
		remaining++
		// Each element's own settle function may be called once. A thenable
		// that calls it twice -- or calls both halves -- must not make the
		// combinator count the element twice.
		called := false

		// Every element goes through the constructor's resolve, so a plain
		// value works too and a subclass gets to see it.
		pv, err := r.call(resolveFn, ctor, []Value{item})
		if err != nil {
			return err
		}
		thenFn, err := r.getValueProp(pv, r.atoms.intern("then"))
		if err != nil {
			return err
		}
		if !isCallable(thenFn) {
			return r.throwTypeError("the resolved value is not thenable")
		}

		onFulfilled := r.newNativeFunc("", 1, func(rt *Runtime, _ Value, a []Value) (Value, error) {
			if called {
				return Undefined, nil
			}
			called = true
			v := arg(a, 0)
			switch kind {
			case combinatorAllSettled:
				o := newObject(rt.proto.object, ClassObject)
				o.setOwnRaw(rt.atoms.intern("status"), Str(NewString("fulfilled")), propDefault)
				o.setOwnRaw(atomValue, v, propDefault)
				values[idx] = Obj(o)
			default:
				values[idx] = v
			}
			// A throw from the settling leaves through this function, as it
			// would through any other callback: the element's own promise
			// rejects, and a combinator still running hears it where it
			// called then.
			return Undefined, finish()
		})

		onRejected := r.newNativeFunc("", 1, func(rt *Runtime, _ Value, a []Value) (Value, error) {
			if called {
				return Undefined, nil
			}
			called = true
			reason := arg(a, 0)
			switch kind {
			case combinatorAllSettled:
				o := newObject(rt.proto.object, ClassObject)
				o.setOwnRaw(rt.atoms.intern("status"), Str(NewString("rejected")), propDefault)
				o.setOwnRaw(rt.atoms.intern("reason"), reason, propDefault)
				values[idx] = Obj(o)
			default: // any
				values[idx] = reason
			}
			return Undefined, finish()
		})

		// Where the whole thing settles on one element, the capability's own
		// function is what each element is given -- the same object every
		// time, which a script can check.
		fulfil, reject := Obj(onFulfilled), Obj(onRejected)
		switch kind {
		case combinatorRace:
			fulfil, reject = cap.resolve, cap.reject
		case combinatorAll:
			reject = cap.reject
		case combinatorAny:
			fulfil = cap.resolve
		}
		_, err = r.call(thenFn, pv, []Value{fulfil, reject})
		return err
	})
	if iterErr != nil {
		fail(thrownValue(iterErr))
		return Obj(result), nil
	}

	if len(values) == 0 && !keyed {
		switch kind {
		case combinatorAll, combinatorAllSettled:
			if err := settle(Obj(r.newArrayFrom(nil))); err != nil {
				fail(thrownValue(err))
			}
		case combinatorAny:
			fail(Obj(r.aggregateRejections(nil)))
		}
		// Promise.race over nothing stays pending forever, which is what the
		// specification says.
		return Obj(result), nil
	}
	if err := finish(); err != nil {
		fail(thrownValue(err))
	}
	return Obj(result), nil
}

// aggregateRejections builds the error Promise.any rejects with, which carries
// every reason it collected in the order the promises were given.
func (r *Runtime) aggregateRejections(reasons []Value) *Object {
	e := r.newError(errAggregate, "all promises were rejected")
	e.setOwnRaw(r.atoms.intern("errors"), Obj(r.newArrayFrom(reasons)),
		propWritable|propConfigurable)
	return e
}

// promiseResolveWith is PromiseResolve: a promise already built by the given
// constructor is handed back unchanged, and anything else is wrapped in one the
// constructor makes.
func (r *Runtime) promiseResolveWith(ctor Value, v Value) (Value, error) {
	if !ctor.IsObject() {
		return Undefined, r.throwTypeError("a promise constructor is required")
	}
	if v.IsObject() && v.Object().class == ClassPromise {
		c, err := r.getProp(v.Object(), atomConstructor, v)
		if err != nil {
			return Undefined, err
		}
		if c.SameValue(ctor) {
			return v, nil
		}
	}
	cap, err := r.newPromiseCapability(ctor)
	if err != nil {
		return Undefined, err
	}
	if _, err := r.call(cap.resolve, Undefined, []Value{v}); err != nil {
		return Undefined, err
	}
	return Obj(cap.promise), nil
}

// invokeThen calls a value's own then method, which is how the generic halves of
// the prototype are defined: catch and finally add handlers to whatever they
// were called on rather than to a promise they know about.
func (r *Runtime) invokeThen(this Value, args ...Value) (Value, error) {
	// A primitive receiver is not refused here: the method is read through the
	// value, which works on anything that is not nullish.
	then, err := r.getValueProp(this, r.atoms.intern("then"))
	if err != nil {
		return Undefined, err
	}
	if !isCallable(then) {
		return Undefined, r.throwTypeError("then is not a function")
	}
	return r.call(then, this, args)
}

// toPromise coerces a value to a promise, wrapping a plain value and adopting a
// thenable.
func (r *Runtime) toPromise(v Value) *Object {
	p, err := r.toPromiseErr(v)
	if err != nil {
		// Reaching here means a promise's own constructor property threw,
		// which the caller had no way to report. Treating it as a rejection
		// keeps the value on the promise track rather than losing it.
		p = r.newPromise()
		r.rejectPromise(p, thrownValue(err))
	}
	return p
}

// toPromiseErr is toPromise with the error the lookup may produce.
//
// A promise is handed back as itself only when its constructor is the
// intrinsic, because a subclass's instance has to be adopted rather than
// reused -- and reading that property runs whatever getter is there.
func (r *Runtime) toPromiseErr(v Value) (*Object, error) {
	if v.IsObject() && v.Object().class == ClassPromise {
		// What every await of an async function's promise finds -- a
		// promise of this realm's with no constructor of its own, whose
		// prototype's is the intrinsic as a data property -- is read where
		// it is: nothing could see it read.
		if o := v.Object(); o.proto() == r.proto.promise && !o.getOwn(atomConstructor).ok() {
			if p := o.proto().getOwn(atomConstructor); p.ok() && p.flags()&(propAccessor|propPrivate) == 0 &&
				p.value().IsObject() && p.value().Object() == r.promiseCtor {
				return o, nil
			}
		}
		ctor, err := r.getProp(v.Object(), atomConstructor, v)
		if err != nil {
			return nil, err
		}
		if ctor.IsObject() && ctor.Object() == r.promiseCtor {
			return v.Object(), nil
		}
	}
	o := r.newPromise()
	r.resolvePromise(o, v)
	return o, nil
}

// ---------------------------------------------------------------------------
// Async functions
// ---------------------------------------------------------------------------

// runAsync starts an async function and returns the promise for its result.
//
// The body runs as a generator whose suspensions are awaits. Each await hands
// its operand to the promise machinery and registers a continuation that
// resumes the generator, so the whole function is driven by the job queue.
func (r *Runtime) runAsync(g *generator) Value {
	result := r.newPromise()
	*g.promiseOf() = result
	r.stepAsync(g, Undefined, resumeNext)
	return Obj(result)
}

// stepAsync advances an async function by one resumption.
func (r *Runtime) stepAsync(g *generator, sent Value, mode resumeMode) {
	v, done, err := r.resume(g, sent, mode)
	if err != nil {
		// An exception that escapes the body rejects the function's promise
		// rather than propagating to the caller, which has long since returned.
		r.rejectPromise(*g.promiseOf(), thrownValue(err))
		return
	}
	if done {
		r.resolvePromise(*g.promiseOf(), v)
		return
	}

	// The generator suspended on an await. Resume it when the awaited value
	// settles.
	r.awaitValue(v, g, awaitAsync)
}
