// Package numbers has record numbers held over a collection, and beside each
// what is like it and in order (TestRecordNumbers).
package numbers

type Value uint64

type layout struct{ recordID uint32 }

type Runtime struct{ used uint32 }

func (r *Runtime) collect() {}

func (r *Runtime) use(id uint32) { r.used = id }

func numberOf(l *layout) uint32 { return l.recordID }

func heldField(r *Runtime, l *layout) {
	id := l.recordID
	r.collect()
	r.use(id)
}

func usedBefore(r *Runtime, l *layout) {
	id := l.recordID
	r.use(id)
	r.collect()
	after := l.recordID
	r.use(after)
}

func heldResult(r *Runtime, l *layout) {
	n := int(numberOf(l))
	r.collect()
	r.use(uint32(n))
}

func heldParam(r *Runtime, id uint32) {
	r.collect()
	r.use(id)
}

func givesParam(r *Runtime, l *layout) { heldParam(r, l.recordID) }

func noNumber(r *Runtime, n uint32) {
	r.collect()
	r.use(n)
}

func givesNone(r *Runtime) { noNumber(r, r.used) }
