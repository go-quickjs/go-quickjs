package vm

import (
	"context"
	"sync"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Fetching modules through an asynchronous loader.
//
// A ModuleLoader answers before it returns, which holds the runtime up for as
// long as a fetch takes. An AsyncModuleLoader answers later, from any
// goroutine, and the modules of a graph are asked for all at once -- as many
// at a time as the runtime's limit allows, the rest waiting in turn.
//
// What a module graph needs is fetched before it is linked: each answer is
// compiled on the runtime's goroutine, the modules it requests are asked for
// in turn, and what each request resolved to is kept in the realm's requested
// map -- where linking, evaluating and resolvedNameOf then find everything,
// as they find what a ModuleLoader loaded, without asking again.
//
// An import() fetches without holding the runtime: its graph's answers are
// posted to the runtime's goroutine as host work, the script and its jobs run
// meanwhile, and the import goes on when the last of them is in. EvalModule,
// RequireModule and the linking of a graph whose modules are not in hand
// return their module, and so wait -- running nothing else, as they would
// while a ModuleLoader read -- with the fetches still made at once.

// AsyncModuleLoader fetches a module's source without answering before it
// returns: it calls done once, from any goroutine, with what a ModuleLoader
// returns. It is called on the runtime's goroutine. ctx ends when the module
// is no longer wanted, after which done need not be called.
type AsyncModuleLoader func(ctx context.Context, specifier, referrer string, done func(source, resolved string, err error))

// fetchLimiter holds the concurrency limit and slot notification channel for
// moduleFetch without referencing any VM types, so cross-goroutine loader
// completion callbacks can release slots without capturing VM references.
type fetchLimiter struct {
	mu       sync.Mutex
	inFlight int
	limit    int
	slot     chan struct{}
}

func (l *fetchLimiter) release() {
	l.mu.Lock()
	l.inFlight--
	l.mu.Unlock()
	select {
	case l.slot <- struct{}{}:
	default:
	}
}

type fetchContKind uint8

const (
	fetchContEvaluated fetchContKind = iota + 1
	fetchContDeferred
	fetchContSource
)

type fetchContinuation struct {
	kind     fetchContKind
	request  string
	referrer string
	result   Object
}

func (c fetchContinuation) run(r *Runtime, err error) {
	switch c.kind {
	case fetchContEvaluated:
		r.runImportEvaluatedFetched(c.request, c.referrer, c.result, err)
	case fetchContDeferred:
		r.runImportDeferredFetched(c.request, c.referrer, c.result, err)
	case fetchContSource:
		r.runImportSourceFetched(c.request, c.referrer, c.result, err)
	}
}

// moduleFetch is a runtime's asynchronous loader, the calls of it in flight,
// and the hook that makes a loader's error the exception it stands for.
type moduleFetch struct {
	loader AsyncModuleLoader
	// ctx is the runtime's lifetime, which every fetch's context is cut
	// from: a fetch for an import() outlives the call that started it.
	ctx context.Context
	// errHook makes a loader's error -- a ModuleLoader's or an
	// AsyncModuleLoader's -- into the exception it stands for, on the
	// runtime's goroutine.
	errHook func(error) error

	// queue holds the calls waiting for one in flight to come back, in the
	// order they were asked for. Only the runtime's goroutine touches it.
	queue []*fetchCall

	limiter *fetchLimiter

	// fetches holds active async graphFetches by numeric ID on the runtime's
	// goroutine (slot 0 unused), while activeWork lets any goroutine post
	// completions using only the numeric fetchID.
	fetches      []*graphFetch
	freeFetchIDs []uint32
	workMu       sync.Mutex
	activeWork   map[uint32]*HostWork
}

// fetchCall is one call of the loader: a request of a referrer, for a graph.
type fetchCall struct {
	g                   *graphFetch
	id                  uint32
	key                 [2]string
	specifier, referrer string
	typ                 string
	// source marks a request for the module's source alone, whose own
	// requests are not wanted; visit, one for the module too, made while
	// the call was out.
	source, visit bool
}

// fetchResult is what a call came back with (pointer-free of VM types).
type fetchResult struct {
	callID           uint32
	source, resolved string
	err              error
}

// moduleFetching returns the runtime's moduleFetch, made when first wanted.
func (r *Runtime) moduleFetching() *moduleFetch {
	if r.modfetch == nil {
		r.modfetch = &moduleFetch{
			limiter: &fetchLimiter{limit: 1, slot: make(chan struct{}, 1)},
		}
	}
	return r.modfetch
}

// SetAsyncModuleLoader installs an asynchronous loader in place of any loader,
// with at most limit calls of it outstanding at once -- one, for a limit below
// one -- and the runtime's lifetime, which ends every call's context. A nil
// loader removes it.
func (r *Runtime) SetAsyncModuleLoader(fn AsyncModuleLoader, limit int, lifetime context.Context) {
	f := r.moduleFetching()
	f.loader, f.limiter.limit, f.ctx = fn, max(limit, 1), lifetime
	r.moduleLoader = nil
	// What the old loader resolved requests to is the old loader's.
	r.requested = nil
}

// SetLoaderErrorHook installs what makes a module loader's error the
// exception it stands for, before loaderError decides what to throw.
func (r *Runtime) SetLoaderErrorHook(fn func(error) error) {
	r.moduleFetching().errHook = fn
}

// asyncLoader is the runtime's asynchronous loader, or nil.
func (r *Runtime) asyncLoader() AsyncModuleLoader {
	if r.modfetch == nil {
		return nil
	}
	return r.modfetch.loader
}

// graphFetch is the fetching of what one module graph needs.
type graphFetch struct {
	r  *Runtime
	id uint32
	// ctx is the calls' context, which cancel ends when the fetch finishes:
	// a call still out then is no longer wanted.
	ctx    context.Context
	cancel context.CancelFunc
	// pending counts the calls asked for and not yet received.
	pending int
	// err is the first failure, after which nothing more is asked for and
	// what comes back is dropped; done marks a fetch that has finished.
	err  error
	done bool
	// seen are the modules whose requests have been asked for, asked the
	// requests asked for, and calls indexes each fetchCall by its uint32 id.
	seen  map[*Module]bool
	asked map[[2]string]*fetchCall
	calls []*fetchCall
	// syncResults receives completions for synchronous fetchNow calls; for
	// asynchronous fetchThen calls it is nil and completions post via id.
	syncResults *resultQueue
	// Async fetchThen state (kept on graphFetch, never captured in closures).
	work  *HostWork
	realm *Realm
	cont  fetchContinuation
}

// traceHeld visits what the fetch holds: the first failure, which may be an
// exception a loader threw or a module's syntax error, stays with the fetch
// while the loader is called for others.
func (g *graphFetch) traceHeld(v *heap.Visitor) {
	visitObjRef(v, g.cont.result)
	if g.realm != nil && g.realm.recordID != 0 {
		v.VisitRecord(heap.RecordRealm, g.realm.recordID)
	}
	if !v.PassesSeen() { // which frees no module's record
		for m := range g.seen {
			if m != nil && m.recordID != 0 {
				v.VisitRecord(heap.RecordModule, m.recordID)
			}
		}
	}
	visitThrown(v, g.err)
}

func (r *Runtime) newGraphFetch() *graphFetch {
	parent := r.modfetch.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	return &graphFetch{r: r, ctx: ctx, cancel: cancel, seen: map[*Module]bool{}, asked: map[[2]string]*fetchCall{}}
}

// want asks for the module a request names from referrer, and then for what
// that module requests, unless it is in hand -- or the request is for its
// source alone, which needs nothing it requests.
func (g *graphFetch) want(request, referrer string) {
	r := g.r
	request, _ = bytecode.SplitDeferRequest(request)
	request, source := bytecode.SplitSourceRequest(request)
	specifier, typ := bytecode.SplitModuleRequest(request)
	if typ == "" && r.nativeModule(specifier) != nil {
		return
	}
	key := [2]string{referrer, request}
	if m, ok := r.requested[key]; ok {
		if typ == "" && !source {
			g.visit(m)
		}
		return
	}
	if c := g.asked[key]; c != nil || g.err != nil {
		if c != nil && !source {
			c.visit = true
		}
		return
	}
	callID := uint32(len(g.calls))
	c := &fetchCall{g: g, id: callID, key: key, specifier: specifier, referrer: referrer, typ: typ, source: source, visit: !source}
	g.calls = append(g.calls, c)
	g.asked[key] = c
	g.pending++
	f := r.modfetch
	f.queue = append(f.queue, c)
	r.pumpFetches()
}

// visit asks for what a module requests that is not in hand. A module linked
// already has its graph in hand.
func (g *graphFetch) visit(m *Module) {
	if g.seen[m] || m.state != ModuleUnlinked {
		return
	}
	g.seen[m] = true
	for _, request := range m.requests {
		g.want(request, m.Specifier)
	}
}

func (f *moduleFetch) registerAsyncFetch(g *graphFetch, w *HostWork) uint32 {
	if len(f.fetches) == 0 {
		f.fetches = append(f.fetches, nil) // reserve slot 0
	}
	var id uint32
	if n := len(f.freeFetchIDs); n > 0 {
		id = f.freeFetchIDs[n-1]
		f.freeFetchIDs = f.freeFetchIDs[:n-1]
		f.fetches[id] = g
	} else {
		id = uint32(len(f.fetches))
		f.fetches = append(f.fetches, g)
	}
	g.id = id
	f.workMu.Lock()
	if f.activeWork == nil {
		f.activeWork = make(map[uint32]*HostWork)
	}
	f.activeWork[id] = w
	f.workMu.Unlock()
	return id
}

func (f *moduleFetch) unregisterAsyncFetch(id uint32) {
	if id == 0 || int(id) >= len(f.fetches) {
		return
	}
	f.workMu.Lock()
	delete(f.activeWork, id)
	f.workMu.Unlock()
	if f.fetches[id] != nil {
		f.fetches[id] = nil
		f.freeFetchIDs = append(f.freeFetchIDs, id)
	}
}

func (r *Runtime) postAsyncFetchResult(fetchID uint32, res fetchResult) {
	f := r.modfetch
	if f == nil {
		return
	}
	f.workMu.Lock()
	w := f.activeWork[fetchID]
	f.workMu.Unlock()
	if w == nil {
		return
	}
	w.Post(func() { r.deliverAsyncFetchResult(fetchID, res) }, nil) // gcroot: the loader's error, of no script's value
}

func (r *Runtime) deliverAsyncFetchResult(fetchID uint32, res fetchResult) { // gcroot: the loader's error, of no script's value
	f := r.modfetch
	if f == nil || fetchID == 0 || int(fetchID) >= len(f.fetches) {
		return
	}
	g := f.fetches[fetchID]
	if g == nil || g.done {
		return
	}
	r.InRealm(g.realm, func() {
		g.receive(res)
		if g.pending == 0 || g.err != nil {
			g.finishAsync()
		}
	})
}

func (g *graphFetch) finishAsync() {
	g.done = true
	g.cancel()
	g.r.modfetch.unregisterAsyncFetch(g.id)
	g.work.Done()
	g.cont.run(g.r, g.err)
}

// pumpFetches calls the loader for the calls queued, while fewer than the
// limit are in flight. A call for a fetch that has finished -- failed -- is
// dropped. It runs on the runtime's goroutine.
func (r *Runtime) pumpFetches() {
	f := r.modfetch
	limiter := f.limiter
	for len(f.queue) > 0 {
		c := f.queue[0]
		if c.g.done {
			f.queue[0] = nil
			f.queue = f.queue[1:]
			continue
		}
		limiter.mu.Lock()
		if limiter.inFlight >= limiter.limit {
			limiter.mu.Unlock()
			return
		}
		limiter.inFlight++
		limiter.mu.Unlock()
		f.queue[0] = nil
		f.queue = f.queue[1:]
		// The call's place is given back when done is called, or when its
		// context ends first: a loader that stops then need not answer.
		// Extract plain values so none of the escaping callbacks capture c, g,
		// or f (which reference *Module / *Realm).
		var once sync.Once
		stop := context.AfterFunc(c.g.ctx, func() { once.Do(limiter.release) })
		fetchID := c.g.id
		callID := c.id
		syncQ := c.g.syncResults
		loader := f.loader
		callCtx := c.g.ctx
		spec := c.specifier
		ref := c.referrer
		r.hostCall(func() {
			loader(callCtx, spec, ref, func(source, resolved string, err error) {
				stop()
				answered := false
				once.Do(func() {
					limiter.release()
					answered = true
				})
				if answered {
					res := fetchResult{callID: callID, source: source, resolved: resolved, err: err}
					if syncQ != nil {
						syncQ.push(res)
					} else {
						r.postAsyncFetchResult(fetchID, res)
					}
				}
			})
		})
		if r.stopped != nil {
			// The loader closed the runtime: nothing more goes out.
			return
		}
	}
}

// receive takes what a call came back with, on the runtime's goroutine: the
// module it is, compiled, kept as what its request resolved to, and its own
// requests asked for.
func (g *graphFetch) receive(res fetchResult) {
	r := g.r
	g.pending--
	if r.stopped != nil {
		g.err = r.stopped
		return
	}
	// A call has come back, so another queued may go out.
	defer r.pumpFetches()
	if g.err != nil {
		return
	}
	c := g.calls[res.callID] // gcroot: its references are g's, which the wait for it holds, or the list of fetches
	if res.err != nil {
		g.err = r.loaderError(c.specifier, res.err)
		return
	}
	var m *Module
	var err error
	switch {
	case c.typ != "":
		m, err = r.makeTypedModule(c.specifier, c.typ, res.source, res.resolved)
	default:
		var ok bool
		if m, ok = r.modules[res.resolved]; !ok {
			m, err = hostCompileModule(r, res.resolved, res.source)
		}
	}
	if err != nil {
		g.err = err
		return
	}
	if r.requested == nil {
		r.requested = map[[2]string]*Module{}
	}
	r.requested[c.key] = m
	if c.typ == "" && c.visit {
		g.visit(m)
	}
}

// fetchNow fetches what a graph needs, from where start begins it, and waits
// for it on the runtime's goroutine, running nothing else -- only starting
// the loader's calls as earlier ones come back. It stops early if the
// runtime's context ends.
func (r *Runtime) fetchNow(start func(g *graphFetch)) error {
	defer r.closeHeld(r.openHeld())
	results := &resultQueue{ready: make(chan struct{}, 1)} // gcroot: text, and a host's error, which has a root for its value
	g := r.newGraphFetch()
	r.hold(g)
	g.syncResults = results
	start(g)
	ctx := r.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	for g.pending > 0 && g.err == nil {
		if r.stopped != nil {
			// Halted -- closed, from the loader.
			g.err = r.stopped
			break
		}
		if res, ok := results.pop(); ok { // gcroot: text, and a host's error, which has a root for its value
			g.receive(res)
			continue
		}
		select {
		case <-results.ready:
		case <-r.modfetch.limiter.slot:
			r.pumpFetches()
		case <-ctx.Done():
			g.err = ctx.Err()
		case <-g.ctx.Done():
			// The runtime's lifetime ended.
			g.err = g.ctx.Err()
		}
	}
	g.done = true
	g.cancel()
	return g.err
}

// fetchThen fetches what a request's graph needs from referrer without
// waiting for it, and runs cont on the runtime's goroutine, in the realm it
// was asked in, once all of it is in hand -- at once, if it is -- or once a
// call has failed. The fetch keeps the runtime busy until then.
func (r *Runtime) fetchThen(request, referrer string, cont fetchContinuation) {
	w := r.StartHostWork()
	g := r.newGraphFetch() // gcroot: registered below, before anything is asked for
	g.work = w
	g.realm = r.Realm
	g.cont = cont
	r.modfetch.registerAsyncFetch(g, w)
	g.want(request, referrer)
	if g.pending == 0 || g.err != nil {
		g.finishAsync()
	}
}

// whenFetched runs cont once what a request's graph needs from referrer is
// in hand: at once with a ModuleLoader, which loads as it links, and once the
// asynchronous loader has fetched it with one.
func (r *Runtime) whenFetched(request, referrer string, cont fetchContinuation) {
	if r.asyncLoader() == nil {
		cont.run(r, nil)
		return
	}
	r.fetchThen(request, referrer, cont)
}

// fetchedDependency is loadDependency with an asynchronous loader: what the
// request resolved to when it was fetched -- now, waiting for it, if it has
// not been.
func (r *Runtime) fetchedDependency(request, specifier, typ, referrer string) (*Module, error) {
	if typ == "" {
		if m := r.nativeModule(specifier); m != nil {
			return m, nil
		}
	}
	key := [2]string{referrer, request}
	if m, ok := r.requested[key]; ok {
		return m, nil
	}
	if err := r.fetchNow(func(g *graphFetch) { g.want(request, referrer) }); err != nil {
		return nil, err
	}
	if m, ok := r.requested[key]; ok {
		return m, nil
	}
	return nil, r.throwTypeError("cannot import %q", specifier)
}

// resultQueue carries what the loader's calls come back with, from any
// goroutine, to a fetch waiting on the runtime's.
type resultQueue struct {
	mu    sync.Mutex
	items []fetchResult
	ready chan struct{}
}

func (q *resultQueue) push(res fetchResult) {
	q.mu.Lock()
	q.items = append(q.items, res)
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *resultQueue) pop() (fetchResult, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return fetchResult{}, false
	}
	res := q.items[0]
	q.items[0] = fetchResult{}
	q.items = q.items[1:]
	return res, true
}
