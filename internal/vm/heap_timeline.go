package vm

import (
	"sort"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// HeapTimeline is DevTools' allocation timeline, as V8 has it (HeapObjectsMap):
// it looks at the heap again and again (Tick), and gives what it has not seen
// before a number. So the objects of a span between two looks are those whose
// numbers the second gave, and each look tells, of every span, how much of it
// still lives. The script allocates as ever meanwhile; what dies before a look is
// in none.
type HeapTimeline struct {
	r     *Runtime
	spans []heapSpan
}

type heapSpan struct {
	_            [0]func()
	last         uint32 // the last number given in it
	at           time.Time
	count, bytes uint64
}

// HeapSpan is how many objects of a span live, and their bytes.
type HeapSpan struct {
	Index        int
	Count, Bytes uint64
}

// NewHeapTimeline begins a timeline: what is reachable now is of its first span.
// Its caller holds the ids (HoldHeapIDs) for as long as it uses it.
func (r *Runtime) NewHeapTimeline() *HeapTimeline {
	t := &HeapTimeline{r: r}
	t.look(func(uint32, uint64) {})
	return t
}

// Tick ends a span, and returns those that have changed since the last, and the
// last id given.
func (t *HeapTimeline) Tick() (changed []HeapSpan, lastID uint64) {
	if t.r.heapClosed {
		return nil, 0
	}
	ids := &t.r.heapProf.ids
	now := make([]heapSpan, len(t.spans)+1)
	before := ids.last
	t.look(func(n uint32, bytes uint64) {
		i := len(t.spans)
		if n <= before {
			i = sort.Search(len(t.spans), func(i int) bool { return n <= t.spans[i].last })
		}
		now[i].count++
		now[i].bytes += bytes
	})
	t.spans = append(t.spans, heapSpan{last: ids.last, at: time.Now()})
	for i := range t.spans {
		s := &t.spans[i]
		if s.count != now[i].count || s.bytes != now[i].bytes {
			s.count, s.bytes = now[i].count, now[i].bytes
			changed = append(changed, HeapSpan{Index: i, Count: s.count, Bytes: s.bytes})
		}
	}
	return changed, heapIDOf(ids.last+1) - 2
}

// look calls f with the number and the bytes of each object that is reachable.
func (t *HeapTimeline) look(f func(n uint32, bytes uint64)) {
	r := t.r
	ids, seen := &r.heapProfiled().ids, make(map[uint32]*[heapIDPageSize / 32]uint32)
	var queue []heap.Ref // gcroot: nothing collects during a look
	var records []uint64
	recSeen := map[uint64]bool{}
	reached := func(ref heap.Ref) (*uint32, uint32) {
		i, _ := heap.RefIndex(ref)
		p := seen[i/heapIDPageSize]
		if p == nil {
			p = new([heapIDPageSize / 32]uint32)
			seen[i/heapIDPageSize] = p
		}
		i %= heapIDPageSize
		return &p[i/32], 1 << (i % 32)
	}
	waiting := map[heap.Ref][]heap.Ref{} // gcroot: as queue
	var met []heap.Ref                   // gcroot: as queue
	// meet puts ref in the queue, and after it the values that waited for it. A value may
	// be a key that others wait for, and those come before the next that waited for ref:
	// met is a work list, the next of it last.
	meet := func(ref heap.Ref) {
		for met = append(met, ref); len(met) != 0; {
			ref := met[len(met)-1]
			met = met[:len(met)-1]
			word, bit := reached(ref)
			if *word&bit != 0 {
				continue
			}
			*word |= bit
			queue = append(queue, ref)
			if len(waiting) != 0 {
				vals := waiting[ref]
				delete(waiting, ref)
				for i := len(vals) - 1; i >= 0; i-- {
					met = append(met, vals[i])
				}
			}
		}
	}
	w := r.heap.NewWalk(meet, func(table heap.RecordTable, id uint32) {
		if k := uint64(table)<<32 | uint64(id); !recSeen[k] {
			recSeen[k] = true
			records = append(records, k)
		}
	})
	w.HostRoots()
	w.Stacks()
	w.Handles()
	w.Roots()
	for len(queue) != 0 || len(records) != 0 {
		if n := len(records); n != 0 {
			k := records[n-1]
			records = records[:n-1]
			w.Record(heap.RecordTable(k>>32), uint32(k))
			continue
		}
		ref := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		f(ids.of(r.heap, ref), r.heap.AllocSize(ref)+r.heap.PayloadBytes(ref))
		if r.heap.Header(ref).Kind == heap.KindEphemeronTable {
			w.Pairs(ref, func(key heap.Ref, val heap.Value) {
				if !val.IsHeapRef() {
					return
				}
				v := val.Ref()
				if word, bit := reached(key); *word&bit != 0 {
					meet(v)
				} else {
					waiting[key] = append(waiting[key], v)
				}
			})
			continue
		}
		w.Object(ref)
	}
}
