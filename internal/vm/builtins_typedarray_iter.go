package vm

import "unsafe"

// typedSource collects the values an iterable gives a typed array before
// the view is made, as IterableToList does: the constructor's and from's.
// They are Go slices, which the memory limit's walk cannot see, so they are
// charged to the limit as they grow (charge); and they are bounded as a buffer is,
// at maxBufferLength bytes of values (maxTypedSourceLength), so that an
// iterable that never ends is a RangeError in a runtime without a limit
// too, rather than the end of the process. The iterable is not asked how
// long it is: the refusal has to come from the count.
//
// The values are kept in chunks of typedSourceChunk, not in one slice
// grown by copying: near the bound such a slice needed a block of 1.25
// times its length beside the one it was copied from, each a block larger
// than any the heap had freed, and a 32-bit process's address space -- 2
// GB on Windows -- had none left at 1.47 GB of heap, 0.6 GB of it live,
// where the RangeError was due (TestTypedArrayFromEndlessIterable, in
// internal/vm's run on Windows/386).
type typedSource struct {
	// Keep the start of the first chunk on the stack. Only a longer
	// iterable needs a slice that can grow on the heap.
	first   [32]Value
	r       *Runtime
	chunks  [][]Value // completed chunks
	current []Value
	// n is how many values the chunks hold, and held the bytes they take.
	n, held int64
	// charged is what of held was charged, as of the heap's measurement
	// numbered epoch.
	charged int64
	epoch   uint16
}

// typedSourceChunk is how many values a typedSource's chunk holds: its
// first grows to it, as a slice does, so that a short source takes little,
// and the next are made whole.
const typedSourceChunk = 1 << 16

// maxTypedSourceLength is how many values a typedSource holds at most:
// maxBufferLength bytes of them on a 64-bit platform, and an eighth of that
// on a 32-bit one, whose address space, 2 to 4 GB for all the process
// holds, could not hold 2 GiB of values, and the process would end there
// instead.
const maxTypedSourceLength = maxBufferLength >> ((8 - unsafe.Sizeof(uintptr(0))) * 3 / 4) / int64(unsafe.Sizeof(Value{}))

func (r *Runtime) newTypedSource() *typedSource {
	return &typedSource{r: r}
}

// last returns the unfinished chunk, which may still be in first.
func (c *typedSource) last() []Value {
	if c.current == nil {
		return c.first[:c.n]
	}
	return c.current
}

// add appends v, the iterable's next value.
func (c *typedSource) add(v Value) error {
	if c.n < int64(len(c.first)) {
		c.first[c.n] = v
		c.n++
		return nil
	}
	if c.n >= maxTypedSourceLength {
		return c.r.throwRangeError("the typed array length is too large")
	}
	if c.current == nil {
		c.current = make([]Value, len(c.first), 2*len(c.first))
		copy(c.current, c.first[:])
		c.held = int64(cap(c.current)) * valueSize
	} else if len(c.current) == typedSourceChunk {
		c.chunks = append(c.chunks, c.current)
		c.current = make([]Value, 0, typedSourceChunk)
		c.held += typedSourceChunk * valueSize
	}
	had := cap(c.current)
	c.current = append(c.current, v)
	c.held += int64(cap(c.current)-had) * valueSize
	c.n++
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

// each calls f with each value the source gave, in order, and its index.
func (c *typedSource) each(f func(i int, v Value) error) error {
	i := 0
	for k := 0; k <= len(c.chunks); k++ {
		chunk := c.last()
		if k < len(c.chunks) {
			chunk = c.chunks[k]
		}
		for _, v := range chunk {
			if err := f(i, v); err != nil {
				return err
			}
			i++
		}
	}
	return nil
}
