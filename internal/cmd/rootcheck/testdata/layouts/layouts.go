// Package layouts is a sample for the rule of layouts kept.
package layouts

type shape struct {
	recordID uint32
	unique   bool
}

type object struct{ layout *shape }

type runtime struct {
	first *shape
	kinds [2]*shape
	id    uint32
	table []uint32
}

type cache struct {
	seen, next *shape
	pool       *shape
	poolID     uint32
}

var last *shape

func sharedLayout(s *shape) *shape {
	if s == nil || s.unique {
		return nil
	}
	return s
}

func markProgram(s *shape) *shape               { return s }
func (r *runtime) rootFor(class int) *shape     { return &shape{} }
func (r *runtime) layoutNumber(s *shape) uint32 { return s.recordID }
func (r *runtime) newShapedLiteral(s *shape, n int) *object {
	return &object{layout: s}
}
func (r *runtime) AllocArrayBatch(id uint32, n int) {}
func (r *runtime) pair() (*shape, uint32)           { return nil, 0 }

func (r *runtime) keeps(o *object, c *cache) {
	c.seen = o.layout
	c.pool = o.layout // want
	c.pool = sharedLayout(o.layout)
	c.poolID = o.layout.recordID // want
	c.poolID = r.layoutNumber(sharedLayout(o.layout))
	last = o.layout                 // want
	r.first = markProgram(o.layout) // want
	r.first = markProgram(sharedLayout(o.layout))
	r.kinds[1] = o.layout          // want
	r.table[0] = o.layout.recordID // want
	r.id = 7
	if s := sharedLayout(o.layout); s != nil {
		r.first, r.id = s, s.recordID
	}
	s := o.layout
	if s = sharedLayout(s); s != nil {
		c.pool = s
	}
	root, n := r.pair()
	c.pool, r.id = root, n     // want
	_ = &cache{pool: o.layout} // want
	_ = cache{pool: sharedLayout(o.layout), seen: o.layout}
	c.pool = c.next
	c.pool = r.first
}

func (r *runtime) given(s, t *shape) {
	s = markProgram(s)
	r.first = s // want
	if t = sharedLayout(t); t != nil {
		r.first = t
	}
}

func (r *runtime) many(c *cache, n int) {
	root := r.rootFor(1)
	for range n {
		r.newShapedLiteral(root, 1) // want
		r.newShapedLiteral(r.rootFor(1), 1)
		r.newShapedLiteral(c.seen, 1) // want
		r.newShapedLiteral(c.next, 1)
		r.newShapedLiteral(sharedLayout(root), 1)
		own := r.rootFor(1)
		r.newShapedLiteral(own, 1)
		each := root
		if n > 1 {
			each = r.rootFor(1)
		}
		r.newShapedLiteral(each, 1) // want
	}
	shared := sharedLayout(root)
	for range n {
		each := shared
		if each == nil {
			each = r.rootFor(1)
		}
		r.newShapedLiteral(each, 1)
	}
	r.newShapedLiteral(root, 1)
	r.AllocArrayBatch(r.layoutNumber(root), n) // want
	id := r.layoutNumber(root)
	r.AllocArrayBatch(id, n) // want
	if s := sharedLayout(root); s != nil {
		r.AllocArrayBatch(s.recordID, n)
	}
}
