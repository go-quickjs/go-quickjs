package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Using declarations: the steps of an await using scope's disposal
// (usingStep).
//
// Its functions are variables, each assigned a closure in init, laid
// out after every other closure of the package, so that no hot code
// moves for them (see AGENTS.md).

// usingScope keeps the register's object, its capability and room for
// the first resource together. Once disposal ends, drop the first
// resource too, even where the stack grew out of that room.
type usingScope struct {
	self  Object
	cap   disposeCapability
	first [1]disposableResource
	step  *disposeWalk
}

// TracePayload traces all engine-heap references held by a using scope.
func (s *usingScope) TracePayload(v *heap.Visitor) {
	if s == nil {
		return
	}
	if s.self != 0 {
		v.VisitRef(heap.Ref(s.self))
	}
	for _, res := range s.cap.stack {
		v.VisitValue(res.value.HeapValue())
		v.VisitValue(res.method.HeapValue())
	}
	v.VisitValue(s.first[0].value.HeapValue())
	v.VisitValue(s.first[0].method.HeapValue())
	if w := s.step; w != nil {
		for _, res := range w.walk {
			v.VisitValue(res.value.HeapValue())
			v.VisitValue(res.method.HeapValue())
		}
		if t, ok := w.completion.(*Thrown); ok {
			t.TracePayload(v)
		}
		if t, ok := w.leaving.(*Thrown); ok {
			t.TracePayload(v)
		}
	}
}

// disposeWalk lives between the awaits of an await using scope alone.
// It holds the resources being walked, the next of them, whether an await
// of nothing is owed and whether anything has been awaited, the completion
// so far and the one the scope was leaving with.
type disposeWalk struct {
	walk                   []disposableResource
	next                   int
	needsAwait, hasAwaited bool
	completion, leaving    error
}

var (
	// usingStep is a step of an await using scope's disposal, as the
	// specification's DisposeResources walks it, the awaits
	// it makes being the compiler's between the steps. cp is the scope's
	// capability. The first step, with DisposeStart in mode, takes the
	// resources, and, with DisposeRecord, the completion the finally
	// clause's record beneath -- a the value, b the kind -- says the scope
	// is leaving with. One with DisposeFail folds a, what the await before
	// it threw, into the completion. Each runs the disposers, last added
	// first, until one leaves a value to await, which it reports, or none
	// is left, when it reports false. The end, with DisposeFinish, throws
	// what the disposers threw where it is not what the scope was already
	// leaving with.
	usingStep func(r *Runtime, cp, a, b Value, mode uint32) (Value, bool, error)
)

func init() {

	usingStep = func(r *Runtime, cp, a, b Value, mode uint32) (Value, bool, error) {
		scope := r.objData(cp.Object()).(*usingScope)
		c := scope.step
		switch {
		case mode&bytecode.DisposeStart != 0:
			c = &disposeWalk{walk: scope.cap.stack, next: len(scope.cap.stack) - 1}
			scope.step, scope.cap.stack = c, nil
			if mode&bytecode.DisposeRecord != 0 && completionKind(b.Number()) == completionThrow {
				c.completion = r.throw(a)
			}
			c.leaving = c.completion
			r.heap.ObjectBarrier(heap.Ref(cp.Object()))
		case mode&bytecode.DisposeFail != 0:
			// What an async disposer returned rejected.
			c.completion = r.suppress(c.completion, r.throw(a))
			r.heap.ObjectBarrier(heap.Ref(cp.Object()))
		case mode&bytecode.DisposeFinish != 0:
			err, leaving := c.completion, c.leaving
			scope.step, scope.first[0] = nil, disposableResource{}
			if err != nil && err != leaving {
				return Undefined, false, err
			}
			return Undefined, false, nil
		}
		for c.next >= 0 {
			res := c.walk[c.next]
			if !res.async && c.needsAwait && !c.hasAwaited {
				// A sync disposer after an await using of nothing waits
				// for the await it owed.
				c.needsAwait = false
				return Undefined, true, nil
			}
			c.next--
			if res.method.IsUndefined() {
				c.needsAwait = true
				continue
			}
			v, err := r.callScriptMethod(res.method, res.value, nil)
			if err != nil {
				c.completion = r.suppress(c.completion, err)
				r.heap.ObjectBarrier(heap.Ref(cp.Object()))
				if _, ok := err.(*Thrown); !ok {
					scope.step, scope.first[0] = nil, disposableResource{}
					return Undefined, false, err
				}
				continue
			}
			if res.async {
				c.hasAwaited = true
				return v, true, nil
			}
		}
		if c.needsAwait && !c.hasAwaited {
			// An await using of nothing still awaits once.
			c.needsAwait = false
			return Undefined, true, nil
		}
		return Undefined, false, nil
	}
}
