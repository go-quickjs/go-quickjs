package quickjs

import "github.com/go-quickjs/go-quickjs/internal/vm"

// enterHost begins a guarded host entry on r, tracking nested entry depth,
// noGC deferral for unaudited entries, a deferred ReleaseClosed, and an
// abnormal end (a panic or runtime.Goexit), which closes r (closeBroken). The
// entry is g's, a zero guard of its caller's.
func (r *Runtime) enterHost(audited bool, g *vm.EntryGuard) bool {
	if r == nil || r.closed || r.rt == nil || r.rt.InitErr() != nil {
		return false
	}
	r.rt.EnterGuard(audited, g, r.rt.OnUnwound)
	return !r.leaveBroken(g)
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

// enterHost begins a guarded host entry for a Value method on v's runtime, whose guard is
// g, and keeps v until it has (keep).
func (v Value) enterHost(audited bool, g *vm.EntryGuard) (*Runtime, bool) {
	if v.rt == nil || v.root != nil && v.root.Released() {
		return nil, false
	}
	host, _ := v.rt.Host.(*Runtime)
	if host != nil && host.closed {
		return host, false
	}
	// A runtime of the public API's is closed by closeBroken, which it has set there.
	v.rt.EnterGuard(audited, g, v.rt.OnUnwound)
	v.keep()
	return host, host == nil || !host.leaveBroken(g)
}

// readable reports whether v's runtime may be read (vm.Runtime.ReadProp): v has not been
// released, nor its runtime closed. Who reads keeps v until then (keep).
func (v Value) readable() bool {
	if v.rt == nil || v.root == nil || v.root.Released() {
		return false
	}
	host, _ := v.rt.Host.(*Runtime)
	return host == nil || !host.closed
}
