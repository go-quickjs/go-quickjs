package vm

import "unsafe"

// typedSource collects the values an iterable gives a typed array before
// the view is made, as IterableToList does: the constructor's and from's.
// They are Go slices, which the memory limit's walk cannot see, so they are
// charged to the limit as they grow (charge); and they are bounded as a
// buffer is, at maxBufferLength bytes of values (maxTypedSourceLength), so
// that an iterable that never ends is a RangeError in a runtime without a
// limit too, rather than the end of the process. The iterable is not asked
// how long it is: the refusal has to come from the count.
//
// The values are kept in chunks of at most typedSourceChunk, not in one
// slice grown by copying: near the bound such a slice needed a block of 1.25
// times its length beside the one it was copied from, each a block larger
// than any the heap had freed, and a 32-bit process's address space -- 2
// GB on Windows -- had none left at 1.47 GB of heap, 0.6 GB of it live,
// where the RangeError was due (TestTypedArrayFromEndlessIterable, in
// internal/vm's run on Windows/386).
type typedSource struct {
	// Keep the first chunk on the stack even as the list grows.
	first [32]Value
	r     *Runtime
	// The chunks growing the heap storage to 65536 values need
	// no heap allocation for their slice headers.
	small     [11][]Value
	completed int
	full      [][]Value // completed chunks of typedSourceChunk values
	current   []Value
	// n is how many values the chunks hold, and held the bytes they take.
	n, held int64
	// charged is what of held was charged, as of the heap's measurement
	// numbered epoch.
	charged int64
	epoch   uint16
	// refs is those of the values that are references, for the collector:
	// the chunks, of Numbers nearly always, are where it does not look.
	refs heldList
}

// typedSourceChunk bounds the size of a chunk. The first heap chunk
// has room for twice the stack chunk. Each further chunk doubles
// the heap storage until the chunks reach this size.
const typedSourceChunk = 1 << 16

// maxTypedSourceLength is how many values a typedSource holds at most:
// maxBufferLength bytes of them on a 64-bit platform, and an eighth of that
// on a 32-bit one, whose address space, 2 to 4 GB for all the process
// holds, could not hold 2 GiB of values, and the process would end there
// instead.
const maxTypedSourceLength = maxBufferLength >> ((8 - unsafe.Sizeof(uintptr(0))) * 3 / 4) / int64(unsafe.Sizeof(Value(0)))

// newTypedSource is an empty source for r, small enough to inline so that
// a caller that lets it go no further keeps it, first and all, on its stack.
// Its values are held until the caller's scope is closed.
func (r *Runtime) newTypedSource() *typedSource {
	return &typedSource{r: r, refs: r.newHeldList()}
}

// add appends v without copying the values already collected.
func (c *typedSource) add(v Value) error {
	if v.IsHeapRef() {
		c.refs.add(v)
	}
	if c.n < int64(len(c.first)) {
		c.first[c.n] = v
		c.n++
		return nil
	}
	if c.n >= maxTypedSourceLength {
		return c.r.throwRangeError("the typed array length is too large")
	}
	if len(c.current) == cap(c.current) {
		if err := c.grow(); err != nil {
			return err
		}
	}
	c.current = append(c.current, v)
	c.n++
	return nil
}

// grow puts the full chunk away and makes the next, charged to the limit.
func (c *typedSource) grow() error {
	if len(c.current) == typedSourceChunk {
		c.full = append(c.full, c.current)
	} else if c.current != nil {
		c.small[c.completed] = c.current
		c.completed++
	}
	first := int64(len(c.first))
	size := min(max(2*first, c.n-first), typedSourceChunk)
	c.current = make([]Value, 0, size)
	c.held += size * valueSize
	return c.charge()
}

// charge charges what the chunks hold, each builderChunk more, as
// chargeElems charges an array a built-in fills: a measurement of the heap
// made since the last charge, by the interrupt check, which no value lets
// reach the chunks, let go of what had been charged for them, which is
// charged again. Charged by their growth alone, chunks a measurement had
// let go of each time were never over a limit: under 8 MB an iterable that
// never ends ran to the count's RangeError, 256 MiB of values.
func (c *typedSource) charge() error {
	m := c.r.meter
	if m == nil || c.held-c.charged < builderChunk {
		return nil
	}
	from := c.charged
	if c.epoch != m.epoch {
		from = 0
	}
	err := c.r.chargeValue(Undefined, c.held-from, c.held)
	c.charged, c.epoch = c.held, m.epoch
	return err
}

// chunk gives the list in order: the stack chunk, completed heap
// chunks and the unfinished one. A dense snapshot is all in current.
func (c *typedSource) chunk(k int) []Value {
	if k == 0 {
		if c.n == int64(len(c.current)) {
			return c.current
		}
		return c.first[:min(c.n, int64(len(c.first)))]
	}
	if k <= c.completed {
		return c.small[k-1]
	}
	k -= c.completed + 1
	if k < len(c.full) {
		return c.full[k]
	}
	return c.current
}

// store writes whole chunks until a conversion can run script. From
// then on each store must check the buffer again, even in later chunks.
func (c *typedSource) store(t *typedArrayData, mapValue func(int, Value) error) error {
	i := 0
	plain := mapValue == nil
	for k := 0; int64(i) < c.n; k++ {
		chunk := c.chunk(k) // gcroot: those that are references are in refs
		if plain && t.kind.acceptsPrimitives(chunk) {
			t.storePrimitivesAt(i, chunk)
			i += len(chunk)
			continue
		}
		plain = false
		for _, v := range chunk {
			var err error
			if mapValue != nil {
				err = mapValue(i, v)
			} else {
				err = c.r.setElem(t, i, v)
			}
			if err != nil {
				return err
			}
			i++
		}
	}
	return nil
}
