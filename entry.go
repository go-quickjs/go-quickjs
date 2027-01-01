package quickjs

import "github.com/go-quickjs/go-quickjs/internal/vm"

// enterHost begins a guarded host entry on r, tracking nested entry depth,
// noGC deferral for unaudited entries, a deferred ReleaseClosed, and an
// abnormal end (a panic or runtime.Goexit), which closes r (closeBroken).
func (r *Runtime) enterHost(audited bool) (vm.EntryGuard, bool) {
	if r == nil || r.closed || r.rt == nil || r.rt.InitErr() != nil {
		return vm.EntryGuard{}, false
	}
	return r.rt.EnterEntry(audited, r.closeBroken), true
}

// enterHost begins a guarded host entry for a Value method on v's runtime.
func (v Value) enterHost(audited bool) (vm.EntryGuard, *Runtime, bool) {
	if v.rt == nil || v.root != nil && v.root.Released() {
		return vm.EntryGuard{}, nil, false
	}
	host, _ := v.rt.Host.(*Runtime)
	if host != nil {
		if host.closed {
			return vm.EntryGuard{}, host, false
		}
		return v.rt.EnterEntry(audited, host.closeBroken), host, true
	}
	return v.rt.EnterEntry(audited, nil), nil, true
}
