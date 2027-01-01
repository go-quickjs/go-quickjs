package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// heapIDs numbers objects for the clients of the inspector: an object has one
// number for as long as it lives, and no other is ever given it, so that a client
// can compare two snapshots. An address would not do, which another object has
// once a collection has freed the first. A number is given when a snapshot or the
// timeline first comes to the object, as V8 gives its own (HeapObjectsMap), so
// that they tell what was made in between, and not at each allocation.
//
// The table is kept while a client holds it (HoldHeapIDs), and a collection
// sweeps it.
type heapIDs struct {
	_     [0]func()
	users int
	last  uint32 // the last number given
	pages map[uint32]*heapIDPage
	young []heap.Ref // numbered since the last collection, and young
}

// heapIDPage has the numbers of the objects that begin in 32 KB of the heap,
// each twice, with the half of heap.RefIndex; 0 for none.
type heapIDPage [heapIDPageSize]uint32

const heapIDPageSize = 2048

// firstHeapID is the first object's id. Ids of objects are odd, and the one past
// an object's is its buffer's; those before are the snapshot's own nodes'.
const firstHeapID = 101

// lastHeapNumber is the last number there is, ids being of 32 bits in DevTools:
// were so many given while the ids are held, all objects after would share it.
const lastHeapNumber = 1<<31 - 1<<16

// heapIDOf is the id of the object of number n, from 1.
func heapIDOf(n uint32) uint64 { return firstHeapID + 2*(uint64(n)-1) }

// HoldHeapIDs keeps the numbers that snapshots give objects until the func it
// returns is called.
func (r *Runtime) HoldHeapIDs() (release func()) {
	t := &r.heapProfiled().ids // gcroot: it holds none: a collection takes the dead from it (sweep)
	t.users++
	return func() {
		if t.users--; t.users == 0 {
			t.pages, t.young, t.last = nil, nil, 0
		}
	}
}

// get is ref's number, 0 for none.
func (t *heapIDs) get(ref heap.Ref) uint32 {
	i, _ := heap.RefIndex(ref)
	if p := t.pages[i/heapIDPageSize]; p != nil {
		return p[i%heapIDPageSize] >> 1
	}
	return 0
}

// of is ref's number, given now if it has none.
func (t *heapIDs) of(h *heap.Heap, ref heap.Ref) uint32 {
	i, half := heap.RefIndex(ref)
	p := t.pages[i/heapIDPageSize]
	if p == nil {
		if t.pages == nil {
			t.pages = make(map[uint32]*heapIDPage)
		}
		p = new(heapIDPage)
		t.pages[i/heapIDPageSize] = p
	}
	n := &p[i%heapIDPageSize]
	if *n == 0 {
		t.last = min(t.last+1, lastHeapNumber)
		*n = t.last<<1 | half
		if h.IsYoung(ref) {
			t.young = append(t.young, ref)
		}
	}
	return *n >> 1
}

// sweep takes the numbers from what a collection found dead. A minor one frees
// what is young alone.
func (t *heapIDs) sweep(isMajor bool, isLive func(heap.Ref) bool) {
	young := t.young
	t.young = t.young[:0]
	if !isMajor {
		for _, ref := range young {
			if !isLive(ref) {
				i, _ := heap.RefIndex(ref)
				t.pages[i/heapIDPageSize][i%heapIDPageSize] = 0
			}
		}
		return
	}
	for k, p := range t.pages {
		left := false
		for i, n := range p {
			if n == 0 {
				continue
			}
			if isLive(heap.RefAt(k*heapIDPageSize+uint32(i), n&1)) {
				left = true
			} else {
				p[i] = 0
			}
		}
		if !left {
			delete(t.pages, k)
		}
	}
}

// find is the object of the id, which only a client asks for: by a look at all.
func (t *heapIDs) find(id uint64) heap.Ref {
	if id < firstHeapID || id%2 != firstHeapID%2 {
		return heap.RefNull
	}
	n := (id-firstHeapID)/2 + 1
	if n > lastHeapNumber {
		return heap.RefNull
	}
	for k, p := range t.pages {
		for i, m := range p {
			if uint64(m>>1) == n {
				return heap.RefAt(k*heapIDPageSize+uint32(i), m&1)
			}
		}
	}
	return heap.RefNull
}

// HeapObjectByID is the object that a snapshot, or the timeline, has under id,
// and whether there is one and it is alive.
func (r *Runtime) HeapObjectByID(id uint64) (Object, bool) {
	if r == nil || r.heapClosed || r.heapProf == nil {
		return 0, false
	}
	ref := r.heapProf.ids.find(id)
	if ref == heap.RefNull || r.heap.Header(ref).Kind >= heap.KindValueArray {
		return 0, false
	}
	return Object(ref), true
}

// HeapObjectID is the id that a snapshot, or the timeline, has given o, 0 for
// none.
func (r *Runtime) HeapObjectID(o Object) uint64 {
	if r == nil || r.heapClosed || r.heapProf == nil || o == 0 {
		return 0
	}
	if n := r.heapProf.ids.get(heap.Ref(o)); n != 0 {
		return heapIDOf(n)
	}
	return 0
}
