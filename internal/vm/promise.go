package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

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
	owner Object
	state promiseState
	// handled records whether a rejection has been observed, which an unhandled
	// rejection reporter consults. It lies beside state, where it takes no room
	// (TestPromiseDataSize).
	handled bool
	value   Value

	// reactions are the callbacks waiting for the promise to settle. They are
	// cleared once it does, since a promise settles only once.
	reactions []reaction

	// seen is how many of reactions the last collection visited.
	seen seenCount
}

// reaction is one registered pair of callbacks plus the promise they resolve.
type reaction struct {
	_ [0]func() // nothing compares two: no equality function

	onFulfilled Value
	onRejected  Value
	result      Object
	resume      awaitKind // of gen
	// cap, where it is set, is the result capability in place of result:
	// a subclass's promise, which the job settles through its resolve and
	// reject, as PerformPromiseThen does with any capability.
	cap *promiseCapability
	// ctx is the async context where the reaction was registered, which
	// its job runs in, however the promise came to settle.
	ctx Value
	// gen, where it is set, is the generator an await resumes, in place of
	// the callbacks and the promise: see awaitPromise. resume says how.
	gen *generator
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
func (r *Runtime) awaitPromise(p Object, g *generator, k awaitKind) {
	pd, ok := r.objData(p).(*promiseData)
	if !ok {
		return
	}
	if pd.state == promisePending {
		// Written where it is (newJob). Most promises have the one, whose room is
		// made with no call to grow a list.
		if pd.reactions == nil {
			pd.reactions = new([1]reaction)[:]
		} else {
			pd.reactions = append(pd.reactions, reaction{})
		}
		rc := &pd.reactions[len(pd.reactions)-1]
		rc.ctx, rc.gen, rc.resume = r.asyncCtx, g, k
		r.heap.ObjectBarrier(heap.Ref(p))
		return
	}
	rejected := pd.state == promiseRejected
	if rejected {
		pd.handled = true
	}
	r.enqueueAwait(r.asyncCtx, g, k, pd.value, rejected)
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
	j := r.newJob()
	j.realm, j.ctx, j.gen, j.value, j.await, j.rejected = r.Realm, ctx, g, v, k, rejected
}

// newJob is a job at the end of the queue, zero, to be written where it is: one
// made on the stack and copied there is written in words and read at once in
// pairs of them, which waits for the writes. It stays where it is until it has
// run, and serves again then (jobOver).
func (r *Runtime) newJob() *job {
	var j *job
	if j = r.freeJobs; j != nil {
		r.freeJobs, j.next = j.next, nil
		r.nFreeJobs--
	} else {
		j = new(job)
	}
	r.microtasks = append(r.microtasks, j)
	return j
}

// maxFreeJobs is how many jobs that have run are kept for those queued next.
const maxFreeJobs = 1024

// resumeAwait resumes g, which an await's reaction names, with the value
// the awaited promise settled to; k says how.
func (r *Runtime) resumeAwait(g *generator, k awaitKind, v Value, rejected bool) {
	switch {
	case k == awaitAsync && rejected:
		// A rejected await throws at the await expression, so a try inside
		// the body can catch it.
		g.awaitJob, g.level = true, true
		r.stepAsync(g, v, resumeThrow)
		g.awaitJob, g.level = false, false
	case k == awaitAsync:
		g.awaitJob, g.level = true, true
		r.stepAsync(g, v, resumeNext)
		g.awaitJob, g.level = false, false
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
	if !this.IsObject() || r.objClass(this.Object()) != ClassPromise {
		return nil, r.throwTypeError("%s called on an incompatible receiver", name)
	}
	p, ok := r.objData(this.Object()).(*promiseData)
	if !ok {
		return nil, r.throwTypeError("%s called on an uninitialized promise", name)
	}
	return p, nil
}

// newPromise returns a pending promise.
func (r *Runtime) newPromise() Object {
	p := &promiseData{}
	p.owner = r.newObjWith(r.proto.promise, ClassPromise, objExtensible, p, unsafe.Sizeof(*p))
	return p.owner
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
func (r *Runtime) resolvingFunctions(o Object) (Object, Object) {
	// The two are made together and live together, so they share one
	// allocation, as do the flag and the promise they both capture via an
	// internal object rather than escaping Go closures.
	pair := &resolvingPair{promise: o}
	pairObj := r.newStateWith(ClassObject, 0, pair, unsafe.Sizeof(*pair))
	return r.newNativeFuncPairWith(1, 1, promiseResolvePairFn, promiseRejectPairFn, Obj(pairObj))
}

func promiseResolvePairFn(rt *Runtime, _ Value, args []Value) (Value, error) {
	pair := rt.objData(rt.capture(0).Object()).(*resolvingPair)
	if pair.settled {
		return Undefined, nil
	}
	pair.settled = true
	rt.resolvePromise(pair.promise, arg(args, 0))
	return Undefined, nil
}

func promiseRejectPairFn(rt *Runtime, _ Value, args []Value) (Value, error) {
	pair := rt.objData(rt.capture(0).Object()).(*resolvingPair)
	if pair.settled {
		return Undefined, nil
	}
	pair.settled = true
	rt.rejectPromise(pair.promise, arg(args, 0))
	return Undefined, nil
}

// resolvingPair is what a pair of resolving functions share: the promise they
// settle and the flag that says it is spoken for.
type resolvingPair struct {
	promise Object
	settled bool
}

// resolvePromise settles a promise with a value.
//
// A thenable value is adopted rather than stored: resolving with a promise
// makes this promise follow it, which is what lets `return somePromise` inside
// a then callback flatten.
func (r *Runtime) resolvePromise(o Object, v Value) {
	p, ok := r.objData(o).(*promiseData)
	if !ok || p.state != promisePending {
		return
	}

	// Resolving a promise with itself is a TypeError rather than a hang.
	if v.IsObject() && v.Object() == o {
		r.rejectPromise(o, Obj(r.newError(errType, "a promise cannot resolve to itself")))
		return
	}

	if v.IsObject() {
		// A job's promise and value are out of the queue, and in nothing
		// else while the getter runs.
		sc := r.heap.OpenHandleScope()
		r.heap.PinRef(heap.Ref(o))
		r.heap.PinValue(v.HeapValue())
		then, err := r.getProp(v.Object(), atomThen, v)
		if err != nil {
			r.rejectPromise(o, r.thrownValue(err))
			r.heap.CloseHandleScope(sc)
			return
		}
		r.heap.CloseHandleScope(sc) // nothing is made from here on
		if r.isCallable(then) {
			// Adopting a thenable happens in a job, not synchronously, so that
			// the ordering guarantee holds for it too.
			j := r.newJob()
			j.kind, j.realm, j.ctx = jobThenable, r.Realm, r.asyncCtx
			j.obj, j.value, j.val1 = o, v, then
			return
		}
	}

	p.state = promiseFulfilled
	p.value = v
	if v.IsHeapRef() {
		r.heap.ObjectBarrier(heap.Ref(o))
	}
	r.scheduleReactions(p)
}

// rejectPromise settles a promise with a reason.
func (r *Runtime) rejectPromise(o Object, reason Value) {
	p, ok := r.objData(o).(*promiseData)
	if !ok || p.state != promisePending {
		return
	}
	p.state = promiseRejected
	p.value = reason
	if reason.IsHeapRef() {
		r.heap.ObjectBarrier(heap.Ref(o))
	}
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
	r.maybeUnhandled, r.unhandledSeen = nil, 0
	// The handler may run script, and the list is no root's any longer.
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	for _, o := range pending {
		r.heap.PinRef(heap.Ref(o))
	}
	for _, o := range pending {
		// The preceding callback may have cleared or replaced the handler.
		handler := r.onUnhandledRejection
		if handler == nil {
			return
		}
		p, ok := r.objData(o).(*promiseData)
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
	p.reactions, p.seen = nil, 0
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
	j := r.newJob()
	j.kind, j.realm, j.ctx, j.obj, j.cap = jobReaction, r.Realm, rc.ctx, result, cap
	j.value, j.val1, j.rejected = value, handler, rejected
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
		_, err = r.call(cap.reject, Undefined, []Value{r.thrownValue(err)})
		if ran && isThrown(err) {
			_, err = r.call(cap.reject, Undefined, []Value{r.thrownValue(err)})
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
func (r *Runtime) thrownValue(err error) Value {
	if t, ok := err.(*Thrown); ok {
		return t.Value
	}
	return Str(r.newString(r.errText(err)))
}

// enqueueJob adds a microtask, which runs in the async context it was queued
// in.
func (r *Runtime) enqueueJob(fn func()) {
	r.enqueueJobIn(r.asyncCtx, fn)
}

// enqueueJobIn adds a microtask that runs in the async context ctx.
func (r *Runtime) enqueueJobIn(ctx Value, fn func()) {
	j := r.newJob()
	j.run, j.realm, j.ctx = fn, r.Realm, ctx
}

// enqueueImport adds a job that settles result, an import()'s promise: of
// request, which referrer names.
//
// The strings are the func's, as few jobs have any; result is the job's, which it
// runs as jobNow.
func (r *Runtime) enqueueImport(run func(*Runtime, string, string, Object), request, referrer string, result Object) {
	j := r.newJob()
	j.realm, j.ctx, j.obj = r.Realm, r.asyncCtx, result
	j.run = func() { run(r, request, referrer, r.jobNow.obj) }
}

// jobKind identifies what a queued microtask runs without capturing VM
// references inside an opaque Go func value (docs/engine-heap-design.md,
// "Func values"). Only jobHost, a job of a package of the module's or an import()'s,
// and jobHostCode, the host's own code (EnqueueHostCode), use run.
type jobKind uint8

const (
	jobHost jobKind = iota
	jobThenable
	jobReaction
	jobMicrotask
	jobHostCode
)

// job is a queued microtask, the realm that queued it, which it runs in --
// what it makes without calling a function, a module it loads, a promise it
// settles, is that realm's -- and the async context it runs in.
//
// Internal jobs carry all VM values in explicit struct fields rather than in a
// Go closure so the engine collector traces them directly.
type job struct {
	run      func() // of jobHost and jobHostCode: a host's callback, which holds public values, or enqueueImport's
	realm    *Realm
	ctx      Value
	prevCtx  Value // the context there was before, while the job runs
	gen      *generator
	cap      *promiseCapability
	value    Value
	val1     Value
	obj      Object
	kind     jobKind
	await    awaitKind
	rejected bool
	next     *job // of the jobs under way or the free ones (Runtime's jobNow, freeJobs)
}

// call runs what the job does.
func (j *job) call(r *Runtime) {
	if j.gen != nil {
		r.resumeAwait(j.gen, j.await, j.value, j.rejected)
		return
	}
	switch j.kind {
	case jobThenable:
		resolveFn, rejectFn := r.resolvingFunctions(j.obj)
		r.heap.PinRef(heap.Ref(rejectFn))
		if _, err := r.call(j.val1, j.value, []Value{Obj(resolveFn), Obj(rejectFn)}); err != nil {
			// The throw is only heard if the thenable had not already
			// settled the promise, which is the pair's business.
			_, _ = r.call(Obj(rejectFn), Undefined, []Value{r.thrownValue(err)})
		}
	case jobReaction:
		handler, value, result, cap, rejected := j.val1, j.value, j.obj, j.cap, j.rejected
		if !r.isCallable(handler) {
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
		res, err := r.callHost(handler, Undefined, []Value{value})
		if result == 0 && cap == nil {
			// A combinator's own reaction, whose promise nobody has. Its
			// functions throw nothing of a script's.
			if err == nil {
				return
			}
			result = r.newPromise()
		}
		if err != nil {
			// A handler that throws rejects the promise it resolves, rather
			// than propagating out of the job queue.
			if cap != nil {
				r.settleCapability(cap, r.thrownValue(err), true, false)
			} else {
				r.rejectPromise(result, r.thrownValue(err))
			}
			return
		}
		if cap != nil {
			r.settleCapability(cap, res, false, true)
		} else {
			r.resolvePromise(result, res)
		}
	case jobMicrotask:
		// What it throws has no caller to reach, so it goes to the host
		// (OnUncaughtException) rather than into an unrelated turn.
		if _, err := r.callHost(j.value, Undefined, nil); err != nil {
			r.reportUncaught(err)
		}
	case jobHostCode:
		if r.below != belowOpen {
			j.run()
			return
		}
		r.HostCode(true)
		j.run()
		if r.below == belowCode { // as HostBack asks first
			r.below = belowOpen
			return
		}
		if !r.HostBack(true) {
			panic(SharedBy("a function that EnqueueJob was given"))
		}
	default:
		if j.run != nil {
			j.run()
		}
	}
}

// trace visits what j holds. A job that waits is not written: a list of them is
// read once (seenCount), and what is written into its generator meanwhile, an
// async one's requests, tells the barrier of it.
func (j *job) trace(v *heap.Visitor) {
	v.VisitValue(j.ctx.HeapValue())
	v.VisitValue(j.prevCtx.HeapValue())
	v.VisitValue(j.value.HeapValue())
	v.VisitValue(j.val1.HeapValue())
	v.VisitRef(heap.Ref(j.obj))
	if j.cap != nil {
		v.VisitRef(heap.Ref(j.cap.promise))
		v.VisitValue(j.cap.resolve.HeapValue())
		v.VisitValue(j.cap.reject.HeapValue())
	}
	if g := j.gen; g != nil && g.self != 0 {
		// Its object's to trace, which whoever writes into it while the job waits
		// tells of, as its last suspension did. Every generator has one, as genAlloc
		// makes them together, and so nothing writes into one that has none.
		v.VisitRef(heap.Ref(g.self))
	} else if g != nil {
		g.TracePayload(v)
	}
	if j.realm != nil && j.realm.recordID != 0 {
		v.VisitRecord(heap.RecordRealm, j.realm.recordID)
	}
}

// jobOver ends the last job begun, whose memory a next one has again.
func (r *Runtime) jobOver() {
	j := r.jobNow
	r.jobNow = j.next
	r.freeJob(j)
}

// freeJob lets go of what j holds, and keeps j for newJob.
func (r *Runtime) freeJob(j *job) {
	*j = job{}
	if r.nFreeJobs < maxFreeJobs {
		r.freeJobs, j.next = j, r.freeJobs
		r.nFreeJobs++
	}
}

// dropJobs empties the queue.
func (r *Runtime) dropJobs() {
	for i := r.jobHead; i < len(r.microtasks); i++ {
		r.freeJob(r.microtasks[i])
		r.microtasks[i] = nil
	}
	r.microtasks, r.jobHead, r.jobsSeen = r.microtasks[:0], 0, 0
}

// runJob runs a job begun, jobNow, in its realm and its async context, puts
// back the context there was before and ends the job (jobOver). It has no
// defers for the ordinary job: a panic that passes here closes the runtime.
func (r *Runtime) runJob(j *job) {
	// The context the job is given back is kept with it (traceHeapRoots).
	j.prevCtx = r.asyncCtx
	r.asyncCtx = j.ctx
	if j.gen != nil && (j.realm == nil || j.realm == r.Realm) {
		// Most of an async function's: it has the collector keep nothing past
		// what does.
		r.resumeAwait(j.gen, j.await, j.value, j.rejected)
		r.asyncCtx = j.prevCtx
		r.jobOver()
		return
	}
	// What the job has the collector keep goes with it.
	sc := r.openHeld()
	if j.realm == nil || j.realm == r.Realm {
		j.call(r)
		r.asyncCtx = j.prevCtx
	} else {
		r.runJobIn(j)
	}
	if sc != r.openHeld() { // most jobs leave nothing
		r.closeHeld(sc)
	}
	r.jobOver()
}

// runJobIn is runJob's call of a job of another realm than r's.
func (r *Runtime) runJobIn(j *job) {
	prev := r.pushRealm(j.realm)
	defer func() {
		r.popRealm(prev)
		r.asyncCtx = j.prevCtx
	}()
	j.call(r)
}

// DrainJobs runs queued microtasks until none remain.
//
// A job may queue more jobs, which is how a chain of thens progresses. A chain
// that queues itself forever is a loop like any other, which the host's
// deadline stops -- the queue checks for one between its jobs -- and a count
// of jobs would stop a program that is only long, as V8 does not.
//
// What stops the script stops the queue, whoever made the call that met it:
// the engine's own job or one of the host's, a posted function, a handler.
// Until the outermost drain has returned it, no call forgets it (ClearStop).
func (r *Runtime) DrainJobs() error {
	defer r.hostLeave(r.hostEnter())
	b := r.levelBegin()
	r.draining++
	defer func() {
		r.draining--
		r.levelEnd(b)
	}()
	if r.stopped != nil {
		return r.stopped
	}
	r.PollGoGC()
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
		if r.stopped != nil {
			// A handler's call met it, and left no job to find it.
			return r.stopped
		}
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
	if !r.HasPendingJobs() {
		return nil
	}
	for r.jobHead < len(r.microtasks) {
		j := r.microtasks[r.jobHead]
		j.next, r.jobNow = r.jobNow, j
		r.microtasks[r.jobHead] = nil
		r.jobHead++
		if r.jobHead == len(r.microtasks) {
			// The queue is empty, and is filled again from its start.
			r.microtasks, r.jobHead, r.jobsSeen = r.microtasks[:0], 0, 0
		} else if r.jobHead >= 64 && 2*r.jobHead >= len(r.microtasks) {
			// A queue that never empties is moved down, rather than grow
			// with the jobs that have run.
			n := copy(r.microtasks, r.microtasks[r.jobHead:])
			clear(r.microtasks[n:])
			r.jobsSeen.gone(r.jobHead)
			r.microtasks, r.jobHead = r.microtasks[:n], 0
		}
		r.runJob(j)
		// A job that met an interrupt has turned it into a rejection, or
		// dropped it; the queue stops here all the same.
		if err := r.checkInterrupt(); err != nil {
			return err
		}
		if r.asked || r.debugWaits() || r.heap != nil && (r.heap.MarkOpen() || r.heap.Stressed()) {
			// A collection is due, or a step of one may be.
			r.checkedSafepoint()
		}
	}
	// For what is asked for by nobody: what the host dropped.
	r.safepointGC()
	return nil
}

// HasPendingJobs reports whether any microtask is queued.
func (r *Runtime) HasPendingJobs() bool { return r.jobHead < len(r.microtasks) }

// promiseThen registers a reaction and returns the promise it resolves.
func (r *Runtime) promiseThen(o Object, onFulfilled, onRejected Value) Object {
	result := r.newPromise()
	r.promiseThenInto(o, onFulfilled, onRejected, result)
	return result
}

// promiseThenInto registers a reaction that settles a promise the caller
// already has, which is PerformPromiseThen with a result capability.
func (r *Runtime) promiseThenInto(o Object, onFulfilled, onRejected Value, result Object) {
	p, ok := r.objData(o).(*promiseData)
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
		if p.owner != 0 {
			r.heap.ObjectBarrier(heap.Ref(p.owner))
		}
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
	promise Object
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
		cap := &promiseCapability{
			promise: o,
			resolve: Obj(resolve),
			reject:  Obj(reject),
		}
		r.holdPayload(cap)
		return cap, nil
	}

	// The two slots start as undefined rather than as the zero Value, so that
	// the guard below can tell "not yet supplied" from "supplied".
	cap := &promiseCapability{resolve: Undefined, reject: Undefined}
	capObj := r.newStateWith(ClassObject, 0, cap, unsafe.Sizeof(*cap))
	r.holdPayload(cap)
	executor := r.newNativeFuncWith("", 2, promiseCapabilityExecutorFn, Obj(capObj))
	r.heap.PinRef(heap.Ref(executor))
	res, err := r.construct(ctor, []Value{Obj(executor)})
	if err != nil {
		return nil, err
	}
	if !r.isCallable(cap.resolve) || !r.isCallable(cap.reject) {
		return nil, r.throwTypeError("the promise constructor did not supply resolve and reject")
	}
	if !res.IsObject() {
		return nil, r.throwTypeError("the promise constructor did not return an object")
	}
	cap.promise = res.Object()
	r.heap.ObjectBarrier(heap.Ref(capObj))
	return cap, nil
}

// speciesConstructor finds the constructor a derived object should be built
// with, which is what lets a subclass decide what its methods return.
func (r *Runtime) speciesConstructor(o Object, fallback Object) (Value, error) {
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
	if !sp.IsObject() || r.objFn(sp.Object()) == nil || r.objFn(sp.Object()).ctorKind == ctorNone {
		return Undefined, r.throwTypeError("the species is not a constructor")
	}
	return sp, nil
}

// defSpecies gives a constructor the Symbol.species accessor, which by default
// simply hands back the constructor a method was reached through, and
// returns its getter.
func (r *Runtime) defSpecies(ctor Object) Object {
	get := r.newNativeFunc("get [Symbol.species]", 0,
		func(rt *Runtime, this Value, args []Value) (Value, error) { return this, nil })
	r.defineAccessor(ctor, r.atoms.internSymbol(r.wellKnown.species), get, 0, propConfigurable)
	return get
}

// promiseThenSpecies is then with the result built by the species constructor,
// so that a subclass's then returns an instance of the subclass. That
// promise is the reaction's capability, which its one job settles, so that
// it settles in the same turn as an intrinsic promise would.
func (r *Runtime) promiseThenSpecies(o Object, onFulfilled, onRejected Value) (Value, error) {
	ctor, err := r.speciesConstructor(o, r.promiseCtor)
	if err != nil {
		return Undefined, err
	}
	if ctor.IsObject() && ctor.Object() == r.promiseCtor {
		return Obj(r.promiseThen(o, onFulfilled, onRejected)), nil
	}
	defer r.closeHeld(r.openHeld())
	cap, err := r.newPromiseCapability(ctor)
	if err != nil {
		return Undefined, err
	}
	p, ok := r.objData(o).(*promiseData)
	if !ok {
		return Undefined, r.throwTypeError("Promise.prototype.then called on an uninitialized promise")
	}
	r.addReaction(p, reaction{onFulfilled: onFulfilled, onRejected: onRejected, cap: cap, ctx: r.asyncCtx})
	return Obj(cap.promise), nil
}

// promiseConstruct is the constructor Promise. The executor is its frame's argument,
// and the promise and the function that rejects it are pinned as it runs.
func promiseConstruct(rt *Runtime, this Value, args []Value) (Value, error) {
	open := rt.calledOpen()
	if err := rt.requireNew("Promise"); err != nil {
		return Undefined, err
	}
	executor := arg(args, 0)
	if !rt.isCallable(executor) {
		return Undefined, rt.throwTypeError("the Promise executor must be a function")
	}
	// The prototype is read here, before the executor runs: a getter that
	// throws stops the construction rather than the executor.
	proto, err := rt.protoFromNewTargetErr(rt.proto.promise)
	if err != nil {
		return Undefined, err
	}
	p := &promiseData{}
	o := rt.newObjWith(proto, ClassPromise, objExtensible, p, unsafe.Sizeof(*p))
	p.owner = o
	// The pair the executor is handed are anonymous, which a script can
	// check.
	resolveFn, rejectFn := rt.resolvingFunctions(o)
	// An executor that takes no parameters holds neither the pair nor,
	// through it, the promise.
	sc := rt.heap.OpenHandleScope()
	defer rt.heap.CloseHandleScope(sc)
	rt.heap.PinRef(heap.Ref(o))
	rt.heap.PinRef(heap.Ref(rejectFn))
	// The executor runs synchronously, unlike everything else here.
	call := (*Runtime).call
	if open {
		call = (*Runtime).callHost
	}
	if _, err := call(rt, executor, Undefined, []Value{Obj(resolveFn), Obj(rejectFn)}); err != nil {
		// A throw rejects the promise through the same pair, so an
		// executor that has already resolved is not overruled by its own
		// failure afterwards.
		if _, err := rt.call(Obj(rejectFn), Undefined, []Value{rt.thrownValue(err)}); err != nil {
			return Undefined, err
		}
	}
	return Obj(o), nil
}

func (r *Runtime) initPromiseBuiltins() {
	r.proto.promise = r.newObj(r.proto.object, ClassObject)
	p := r.proto.promise

	ctor := r.newCtor("Promise", 1, p, promiseConstruct)
	r.saysOpen(ctor)

	r.promiseCtor = ctor
	r.promiseSpecies = r.defSpecies(ctor)

	r.promiseResolveFn = r.defMethod(ctor, "resolve", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		v := arg(args, 0)
		if !this.IsObject() {
			return Undefined, rt.throwTypeError("Promise.resolve requires a constructor receiver")
		}
		// A promise already built by this very constructor is handed back
		// unchanged rather than wrapped in another.
		if v.IsObject() && rt.objClass(v.Object()) == ClassPromise {
			c, err := rt.getProp(v.Object(), atomConstructor, v)
			if err != nil {
				return Undefined, err
			}
			if rt.SameValue(c, this) {
				return v, nil
			}
		}
		return rt.settledPromise(this, v, false)
	})
	r.defMethod(ctor, "reject", 1, func(rt *Runtime, this Value, args []Value) (Value, error) {
		if !this.IsObject() {
			return Undefined, rt.throwTypeError("Promise.reject requires a constructor receiver")
		}
		return rt.settledPromise(this, arg(args, 0), true)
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

	r.promiseThenFn = r.defMethod(p, "then", 2, func(rt *Runtime, this Value, args []Value) (Value, error) {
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
		if !rt.isCallable(cb) {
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
		onFulfilled := rt.newNativeFuncWith("", 1, promiseFinallyFulfilledFn, cb, ctor)
		onRejected := rt.newNativeFuncWith("", 1, promiseFinallyRejectedFn, cb, ctor)
		return rt.invokeThen(this, Obj(onFulfilled), Obj(onRejected))
	})

	r.defToStringTag(p, "Promise")
}

func promiseCapabilityExecutorFn(rt *Runtime, _ Value, a []Value) (Value, error) {
	owner := rt.capture(0).Object()
	cap := rt.objData(owner).(*promiseCapability)
	if !cap.resolve.IsUndefined() || !cap.reject.IsUndefined() {
		return Undefined, rt.throwTypeError("the promise resolvers were supplied twice")
	}
	cap.resolve, cap.reject = arg(a, 0), arg(a, 1)
	rt.heap.ObjectBarrier(heap.Ref(owner))
	return Undefined, nil
}

func promiseFinallyFulfilledFn(rt *Runtime, _ Value, a []Value) (Value, error) {
	cb, ctor := rt.capture(0), rt.capture(1)
	arg0 := arg(a, 0)
	res, err := rt.call(cb, Undefined, nil)
	if err != nil {
		return Undefined, err
	}
	p, err := rt.promiseResolveWith(ctor, res)
	if err != nil {
		return Undefined, err
	}
	thunk := rt.newNativeFuncWith("", 0, promiseFinallyValueThunkFn, arg0)
	// One argument, which is what a then that counts them sees.
	return rt.invokeThen(p, Obj(thunk))
}

func promiseFinallyRejectedFn(rt *Runtime, _ Value, a []Value) (Value, error) {
	cb, ctor := rt.capture(0), rt.capture(1)
	arg0 := arg(a, 0)
	res, err := rt.call(cb, Undefined, nil)
	if err != nil {
		return Undefined, err
	}
	p, err := rt.promiseResolveWith(ctor, res)
	if err != nil {
		return Undefined, err
	}
	thunk := rt.newNativeFuncWith("", 0, promiseFinallyThrowerFn, arg0)
	// One argument, which is what a then that counts them sees.
	return rt.invokeThen(p, Obj(thunk))
}

func promiseFinallyValueThunkFn(rt *Runtime, _ Value, _ []Value) (Value, error) {
	return rt.capture(0), nil
}

func promiseFinallyThrowerFn(rt *Runtime, _ Value, _ []Value) (Value, error) {
	return Undefined, rt.throw(rt.capture(0))
}

// combinatorState is what a combinator's elements share. It is owner's data,
// an object no script sees: every element's holds that object, and a write
// here is owner's to the collector, which of the elements still live, and
// how old each is, notwithstanding.
type combinatorState struct {
	owner Object
	// cap is the promise it answers with and what settles that. Of the
	// intrinsic one (own) the functions are made once an element's then is to be
	// given them, for most combinators at most one, and settled is their flag.
	cap          promiseCapability
	own, settled bool
	kind         combinatorKind
	keyed        bool
	keys         []Atom
	values       []Value
	remaining    int
	keysSeen     seenCount
	wrote        writtenAt // in values
}

// put has the owner keep v as the result of the element i.
func (st *combinatorState) put(r *Runtime, i int, v Value) {
	st.values[i] = v
	if v.IsHeapRef() {
		st.wrote.note(uint32(i), len(st.values))
		r.heap.ObjectBarrier(heap.Ref(st.owner))
	}
}

// combinatorWaits is the value of an element for which neither of its functions
// has been called yet: Undefined is one that a promise may have.
const combinatorWaits = Value(heap.Uninitialized)

// combinatorElement is the combinator and the element of it that the running
// function settles, its captures; false where the element has been settled by it
// or by its other, which then count for nothing.
func (r *Runtime) combinatorElement() (*combinatorState, int, bool) {
	st, i := r.objData(r.capture(0).Object()).(*combinatorState), int(r.capture(1).Number())
	return st, i, st.values[i] == combinatorWaits
}

func (st *combinatorState) settle(r *Runtime, v Value) error {
	if st.own {
		if !st.settled {
			st.settled = true
			r.resolvePromise(st.cap.promise, v)
		}
		return nil
	}
	_, err := r.call(st.cap.resolve, Undefined, []Value{v})
	return err
}

func (st *combinatorState) fail(r *Runtime, v Value) {
	if st.own {
		if !st.settled {
			st.settled = true
			r.rejectPromise(st.cap.promise, v)
		}
		return
	}
	_, _ = r.call(st.cap.reject, Undefined, []Value{v})
}

// resolver and rejecter are the capability's functions, the same at each call.
func (st *combinatorState) resolver(r *Runtime) Value {
	return st.function(r, &st.cap.resolve, promiseCombinatorResolveFn)
}

func (st *combinatorState) rejecter(r *Runtime) Value {
	return st.function(r, &st.cap.reject, promiseCombinatorRejectFn)
}

func (st *combinatorState) function(r *Runtime, at *Value, fn NativeFunc) Value {
	if at.IsUndefined() {
		*at = Obj(r.newNativeFuncWith("", 1, fn, Obj(st.owner)))
		r.heap.ObjectBarrier(heap.Ref(st.owner))
	}
	return *at
}

func promiseCombinatorResolveFn(rt *Runtime, _ Value, a []Value) (Value, error) {
	st := rt.objData(rt.capture(0).Object()).(*combinatorState)
	return Undefined, st.settle(rt, arg(a, 0))
}

func promiseCombinatorRejectFn(rt *Runtime, _ Value, a []Value) (Value, error) {
	st := rt.objData(rt.capture(0).Object()).(*combinatorState)
	st.fail(rt, arg(a, 0))
	return Undefined, nil
}

func (st *combinatorState) collect(r *Runtime) Value {
	if !st.keyed {
		return Obj(r.newArrayFrom(st.values))
	}
	r.EnterNoGC()
	defer r.LeaveNoGC()
	o := r.newObj(0, ClassObject)
	for i, key := range st.keys {
		r.objSetOwnRaw(o, key, st.values[i], propDefault)
	}
	return Obj(o)
}

func (st *combinatorState) finish(r *Runtime) error {
	st.remaining--
	if st.remaining != 0 {
		return nil
	}
	if st.kind == combinatorAny {
		st.fail(r, Obj(r.aggregateRejections(st.values)))
		return nil
	}
	return st.settle(r, st.collect(r))
}

func promiseCombinatorFulfilledFn(rt *Runtime, _ Value, a []Value) (Value, error) {
	st, i, waits := rt.combinatorElement()
	if !waits {
		return Undefined, nil
	}
	v := arg(a, 0)
	switch st.kind {
	case combinatorAllSettled:
		o := rt.newObj(rt.proto.object, ClassObject)
		rt.objSetOwnRaw(o, rt.atoms.intern("status"), Str(rt.newString("fulfilled")), propDefault)
		rt.objSetOwnRaw(o, atomValue, v, propDefault)
		v = Obj(o)
	}
	st.put(rt, i, v)
	// A throw from the settling leaves through this function, as it
	// would through any other callback: the element's own promise
	// rejects, and a combinator still running hears it where it
	// called then.
	return Undefined, st.finish(rt)
}

func promiseCombinatorRejectedFn(rt *Runtime, _ Value, a []Value) (Value, error) {
	st, i, waits := rt.combinatorElement()
	if !waits {
		return Undefined, nil
	}
	v := arg(a, 0)
	switch st.kind {
	case combinatorAllSettled:
		o := rt.newObj(rt.proto.object, ClassObject)
		rt.objSetOwnRaw(o, rt.atoms.intern("status"), Str(rt.newString("rejected")), propDefault)
		rt.objSetOwnRaw(o, rt.atoms.intern("reason"), v, propDefault)
		v = Obj(o)
	}
	st.put(rt, i, v)
	return Undefined, st.finish(rt)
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
	sc := r.openHeld()
	defer r.closeHeld(sc)
	st := &combinatorState{
		kind:      kind,
		keyed:     keyed,
		remaining: 1,
	}
	if ctor.IsObject() && ctor.Object() == r.promiseCtor {
		st.own = true
		st.cap = promiseCapability{promise: r.newPromise(), resolve: Undefined, reject: Undefined}
	} else if cap, err := r.newPromiseCapability(ctor); err != nil {
		return Undefined, err
	} else {
		st.cap = *cap
	}
	result := st.cap.promise
	owner := r.newObjExt(0, ClassObject, 0)
	r.objSetData(owner, st)
	r.heap.PinRef(heap.Ref(owner))

	// The constructor's own resolve is looked up once, before anything is
	// iterated, and used for every element. That is what lets a subclass see
	// each value go past -- and looking it up once means a resolve that
	// replaces itself mid-iteration does not take effect.
	resolveFn, err := r.getProp(ctor.Object(), r.atoms.intern("resolve"), ctor)
	if err != nil {
		st.fail(r, r.thrownValue(err))
		return Obj(result), nil
	}
	if !r.isCallable(resolveFn) {
		st.fail(r, r.thrownValue(r.throwTypeError("the promise constructor has no resolve method")))
		return Obj(result), nil
	}
	if keyed && !iterable.IsObject() {
		st.fail(r, r.thrownValue(r.throwTypeError("%s is not an object", r.describe(iterable))))
		return Obj(result), nil
	}

	resolves := st.own && resolveFn.Object() == r.promiseResolveFn
	visitItem := func(item Value) error {
		i := Int(len(st.values))
		st.values = append(st.values, combinatorWaits)
		st.remaining++

		// Every element goes through the constructor's resolve, so a plain
		// value works too and a subclass gets to see it. Where resolve and
		// then are the realm's and no code would run in them, they are not
		// called: then makes a promise that nobody here has, and resolve one of
		// what is no object.
		plain := resolves && r.plainThen() && (!item.IsObject() || r.plainPromise(item.Object()) && !r.objGetOwn(item.Object(), atomThen).ok())
		var pv, thenFn Value
		if plain {
			// Each is counted as the call of resolve would be, with what comes with
			// one: a look for a host's stop, and the collector's turn, for which all
			// that is held here is where that call would have it.
			if r.interruptCounter--; r.interruptCounter <= 0 {
				if err := r.checkInterruptCall(resolveFn.Object(), ctor, []Value{item}, Undefined); err != nil {
					return err
				}
			}
		} else {
			var err error
			if pv, err = r.call(resolveFn, ctor, []Value{item}); err != nil {
				return err
			}
			if thenFn, err = r.getValueProp(pv, atomThen); err != nil {
				return err
			}
			if !r.isCallable(thenFn) {
				return r.throwTypeError("the resolved value is not thenable")
			}
		}

		// Each element's own settle function may be called once. A thenable
		// that calls it twice -- or calls both halves -- must not make the
		// combinator count the element twice (combinatorElement).
		//
		// Where the whole thing settles on one element, the capability's own
		// function is what each element is given -- the same object every
		// time, which a script can check.
		var fulfil, reject Value
		switch kind {
		case combinatorAll:
			fulfil = Obj(r.newNativeFuncWith("", 1, promiseCombinatorFulfilledFn, Obj(owner), i))
			reject = st.rejecter(r)
		case combinatorAllSettled:
			f, g := r.newNativeFuncPairWith(1, 1, promiseCombinatorFulfilledFn, promiseCombinatorRejectedFn, Obj(owner), i)
			fulfil, reject = Obj(f), Obj(g)
		case combinatorRace:
			fulfil, reject = st.resolver(r), st.rejecter(r)
		case combinatorAny:
			fulfil = st.resolver(r)
			reject = Obj(r.newNativeFuncWith("", 1, promiseCombinatorRejectedFn, Obj(owner), i))
		}
		if !plain {
			_, err := r.call(thenFn, pv, []Value{fulfil, reject})
			return err
		}
		rc := reaction{onFulfilled: fulfil, onRejected: reject, ctx: r.asyncCtx}
		if item.IsObject() {
			r.addReaction(r.objData(item.Object()).(*promiseData), rc)
		} else {
			r.enqueueReaction(&promiseData{state: promiseFulfilled, value: item}, rc)
		}
		return nil
	}

	var iterErr error
	if !keyed {
		iterErr = r.iterate(iterable, visitItem)
	} else {
		o := iterable.Object()
		all, err := r.ownKeysOf(o, true)
		if err != nil {
			iterErr = err
		} else {
			r.pinKeys(all)
			for _, key := range all {
				enumerable, err := r.isEnumerable(o, key)
				if err != nil {
					iterErr = err
					break
				}
				if !enumerable {
					if iterErr = r.tick(); iterErr != nil {
						break
					}
					continue
				}
				v, err := r.getProp(o, key, iterable)
				if err != nil {
					iterErr = err
					break
				}
				st.keys = append(st.keys, key)
				r.heap.ObjectBarrier(heap.Ref(owner))
				if err := visitItem(v); err != nil {
					iterErr = err
					break
				}
			}
		}
	}
	if r.stopped != nil {
		return Undefined, r.stopped // by the host, which no script is to go on from
	}
	if iterErr != nil {
		st.fail(r, r.thrownValue(iterErr))
		return Obj(result), nil
	}

	if len(st.values) == 0 && !keyed {
		switch kind {
		case combinatorAll, combinatorAllSettled:
			if err := st.settle(r, Obj(r.newArrayFrom(nil))); err != nil {
				st.fail(r, r.thrownValue(err))
			}
		case combinatorAny:
			st.fail(r, Obj(r.aggregateRejections(nil)))
		}
		// Promise.race over nothing stays pending forever, which is what the
		// specification says.
		return Obj(result), nil
	}
	if err := st.finish(r); err != nil {
		st.fail(r, r.thrownValue(err))
	}
	return Obj(result), nil
}

// aggregateRejections builds the error Promise.any rejects with, which carries
// every reason it collected in the order the promises were given.
func (r *Runtime) aggregateRejections(reasons []Value) Object {
	e := r.newError(errAggregate, "all promises were rejected")
	r.objSetOwnRaw(e, r.atoms.intern("errors"), Obj(r.newArrayFrom(reasons)), propWritable|propConfigurable)
	return e
}

// promiseResolveWith is PromiseResolve: a promise already built by the given
// constructor is handed back unchanged, and anything else is wrapped in one the
// constructor makes.
func (r *Runtime) promiseResolveWith(ctor Value, v Value) (Value, error) {
	if !ctor.IsObject() {
		return Undefined, r.throwTypeError("a promise constructor is required")
	}
	if v.IsObject() && r.objClass(v.Object()) == ClassPromise {
		c, err := r.getProp(v.Object(), atomConstructor, v)
		if err != nil {
			return Undefined, err
		}
		if r.SameValue(c, ctor) {
			return v, nil
		}
	}
	return r.settledPromise(ctor, v, false)
}

// settledPromise makes a promise with the given constructor and resolves it with
// v, or rejects it. The functions that would settle the intrinsic one nobody is
// given, so none are made.
func (r *Runtime) settledPromise(ctor Value, v Value, reject bool) (Value, error) {
	if ctor.IsObject() && ctor.Object() == r.promiseCtor {
		o := r.newPromise()
		if reject {
			r.rejectPromise(o, v)
		} else {
			r.resolvePromise(o, v) // which holds both
		}
		return Obj(o), nil
	}
	defer r.closeHeld(r.openHeld())
	cap, err := r.newPromiseCapability(ctor)
	if err != nil {
		return Undefined, err
	}
	settle := cap.resolve
	if reject {
		settle = cap.reject
	}
	if _, err := r.call(settle, Undefined, []Value{v}); err != nil {
		return Undefined, err
	}
	return Obj(cap.promise), nil
}

// plainPromise reports whether o is a promise whose constructor is the realm's
// Promise, and that nothing could see read: o has none of its own, and its
// prototype is the realm's, whose constructor is a data property.
func (r *Runtime) plainPromise(o Object) bool {
	return r.objClass(o) == ClassPromise && r.objProto(o) == r.proto.promise && !r.objGetOwn(o, atomConstructor).ok() &&
		r.dataOf(r.proto.promise, atomConstructor) == r.promiseCtor
}

// plainThen reports whether then, called on a promise of the realm's with no
// property of its own that says otherwise, is the realm's and makes the promise it
// answers with by the realm's Promise, running no code to learn it.
func (r *Runtime) plainThen() bool {
	if r.dataOf(r.proto.promise, atomThen) != r.promiseThenFn || r.dataOf(r.proto.promise, atomConstructor) != r.promiseCtor {
		return false
	}
	sp := r.objGetOwn(r.promiseCtor, r.atoms.internSymbol(r.wellKnown.species))
	if !sp.ok() || sp.flags()&propAccessor == 0 {
		return false
	}
	a := sp.value().accessorPair()
	return a != 0 && r.accessorGetter(a) == r.promiseSpecies
}

// dataOf is the object that o's own data property key holds, 0 where that is
// anything else.
func (r *Runtime) dataOf(o Object, key Atom) Object {
	if p := r.objGetOwn(o, key); p.ok() && p.flags()&(propAccessor|propPrivate) == 0 && p.value().IsObject() {
		return p.value().Object()
	}
	return 0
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
	if !r.isCallable(then) {
		return Undefined, r.throwTypeError("then is not a function")
	}
	return r.call(then, this, args)
}

// toPromise coerces a value to a promise, wrapping a plain value and adopting a
// thenable.
func (r *Runtime) toPromise(v Value) Object {
	p, err := r.toPromiseErr(v)
	if err != nil {
		// Reaching here means a promise's own constructor property threw,
		// which the caller had no way to report. Treating it as a rejection
		// keeps the value on the promise track rather than losing it.
		p = r.newPromise()
		r.rejectPromise(p, r.thrownValue(err))
	}
	return p
}

// toPromiseErr is toPromise with the error the lookup may produce.
//
// A promise is handed back as itself only when its constructor is the
// intrinsic, because a subclass's instance has to be adopted rather than
// reused -- and reading that property runs whatever getter is there.
func (r *Runtime) toPromiseErr(v Value) (Object, error) {
	if v.IsObject() && r.objClass(v.Object()) == ClassPromise {
		if r.plainPromise(v.Object()) { // what every await of an async function's finds
			return v.Object(), nil
		}
		sc := r.heap.OpenHandleScope()
		r.heap.PinValue(v.HeapValue())
		ctor, err := r.getProp(v.Object(), atomConstructor, v)
		r.heap.CloseHandleScope(sc)
		if err != nil {
			return 0, err
		}
		if ctor.IsObject() && ctor.Object() == r.promiseCtor {
			return v.Object(), nil
		}
	}
	o := r.newPromise()
	r.resolvePromise(o, v) // which holds both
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
	// Nothing else has the generator until it awaits: no script is given it,
	// and no job resumes it yet (regGenRun).
	sc := r.heap.OpenHandleScope()
	r.heap.PinRef(heap.Ref(g.self))
	r.stepAsync(g, Undefined, resumeNext)
	r.heap.CloseHandleScope(sc)
	return Obj(result)
}

// stepAsync advances an async function by one resumption.
func (r *Runtime) stepAsync(g *generator, sent Value, mode resumeMode) {
	v, done, err := r.resume(g, sent, mode)
	if err != nil {
		// An exception that escapes the body rejects the function's promise
		// rather than propagating to the caller, which has long since returned.
		r.rejectPromise(*g.promiseOf(), r.thrownValue(err))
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
