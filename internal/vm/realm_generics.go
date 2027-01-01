package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// keepRegistry has the realm of reg's callback keep reg, which a registration
// has just been made in (watchForCollection). Registries with no live cells
// left are dropped as the set doubles.
func keepRegistry[_ any](r *Runtime, reg Object) {
	d, ok := r.objData(reg).(*finalizationData)
	if !ok || !d.cleanup.IsObject() {
		return
	}
	re := r.Realm
	if o, err := r.functionRealm(d.cleanup.Object()); err == nil {
		re = o
	}
	if len(re.finalizing) >= re.finalizingAt {
		for o := range re.finalizing {
			if d, ok := r.objData(o).(*finalizationData); !ok || len(d.cells) == 0 {
				delete(re.finalizing, o)
			}
		}
		re.finalizingAt = max(2*len(re.finalizing), 8)
	}
	if re.finalizing == nil {
		re.finalizing = map[Object]struct{}{}
	}
	if _, ok := re.finalizing[reg]; !ok {
		re.finalizing[reg] = struct{}{}
		re.realmRootsNew.add(heap.Ref(reg))
		if re != r.Realm {
			r.touchRealm(re) // no collection visits it for being current
		}
	}
}

// setMathFns records the realm's Math.pow, atan2 and hypot.
//
//go:noinline
func setMathFns[_ any](re *Realm, pow, atan2, hypot Object) {
	re.powFn, re.atan2Fn, re.hypotFn = pow, atan2, hypot
}

// turnLeftovers lets go of what the runtime's buffers keep of the code that
// ran, at the end of a turn and at the checks a running script makes for
// interrupts.
//
//go:noinline
func turnLeftovers[_ any](r *Runtime) {
	settleSites[struct{}](r)
	clear(r.joining[len(r.joining):cap(r.joining)])
	if r.frameDepth == 0 {
		clear(r.tailArgs)
		r.tailArgs = r.tailArgs[:0]
	}
}
