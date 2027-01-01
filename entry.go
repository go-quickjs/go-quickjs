package quickjs

import "github.com/go-quickjs/go-quickjs/internal/vm"

// enterHost begins a guarded host entry on r, tracking nested entry depth,
// noGC deferral for unaudited entries, a deferred ReleaseClosed, and an
// abnormal end (a panic or runtime.Goexit), which closes r (closeBroken).
func (r *Runtime) enterHost(audited bool) (vm.EntryGuard, bool) {
	if r == nil || r.closed || r.rt == nil || r.rt.InitErr() != nil {
		return vm.EntryGuard{}, false
	}
	g := r.rt.EnterEntry(audited, r.closeBroken)
	return g, !r.leaveBroken(&g)
}

// leaveBroken ends an entry just begun of a runtime that an idle collection has left
// with no memory, which the entry has found and closed it for.
func (r *Runtime) leaveBroken(g *vm.EntryGuard) bool {
	if r.closed {
		g.Complete()
		g.Exit()
		*g = vm.EntryGuard{}
	}
	return r.closed
}

// enterHost begins a guarded host entry for a Value method on v's runtime, and keeps v
// until it has (keep).
func (v Value) enterHost(audited bool) (vm.EntryGuard, *Runtime, bool) {
	if v.rt == nil || v.root != nil && v.root.Released() {
		return vm.EntryGuard{}, nil, false
	}
	host, _ := v.rt.Host.(*Runtime)
	if host != nil {
		if host.closed {
			return vm.EntryGuard{}, host, false
		}
		g := v.rt.EnterEntry(audited, host.closeBroken)
		v.keep()
		return g, host, !host.leaveBroken(&g)
	}
	g := v.rt.EnterEntry(audited, nil)
	v.keep()
	return g, nil, true
}
