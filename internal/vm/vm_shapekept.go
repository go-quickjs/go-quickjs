package vm

import (
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// asksShared reports whether v is a look by which a heap checks itself: a verifier's
// walk, or the second marking of what a mark in steps has marked.
func asksShared(v *heap.Visitor) bool { return v.IsVerifying() || v.IsChecking() }

// askShared asks of s, the layout that field keeps for objects, that objects share it
// (sharedLayout), in a look by which a heap checks itself. Each field of which rootcheck's
// rule of layouts kept takes that for granted is asked here, by the name the rule has for
// it (TestSharedLayoutsAreLookedAt), where the look comes by it.
//
//go:noinline
func askShared(field string, s *shape) {
	if s != nil && s != setterNext && s != noShape && sharedLayout(s) == nil {
		panic(fmt.Sprintf("vm: %s keeps the layout %d for objects (%s), which is one object's own", field, s.recordID, s.describe()))
	}
}

// askProtoNoted asks, in a heap that checks itself, of the prototype that the object
// of layout s is noted as registered with (protoInfo's up), that it is the layout's own:
// no other is kept, and its place may be another object's.
//
//go:noinline
func (s *shape) askProtoNoted(r *Runtime) {
	if up := s.side.info.up; up != 0 && up != s.proto {
		if c := r.heap.Checks(); c.VerifyHeap || c.Poison || c.Stress != 0 {
			panic(fmt.Sprintf("vm: the layout %d (%s) is noted as registered with %#x", s.recordID, s.describe(), up))
		}
	}
}

// askSharedCaches is askShared of what the caches of cc give objects.
//
//go:noinline
func (cc *closureCode) askSharedCaches() {
	for i := range cc.ic {
		cc.ic[i].askShared()
	}
	if cc.fwd != nil {
		for i := range cc.fwd {
			cc.fwd[i].askShared()
		}
	}
	for i := range cc.regCalls {
		if cf := cc.regCalls[i].ctor; cf != nil {
			askShared("ctorFast.root", cf.root)
		}
	}
	if ci := cc.ctorInit; ci != nil && ci.to != ci.from {
		askShared("initCache.to", ci.to)
	}
	for _, ar := range cc.arraySites() {
		if ar != nil && ar.shapeID != 0 {
			askShared("arrayRoom.shapeID", cc.recordRT.shapeByID(ar.shapeID))
		}
	}
}

// askShared is askShared of what c gives its receivers, and of the layout they come
// from: an addition from one that is one object's own is noted nowhere.
func (c *propCache) askShared() {
	ask := func(c *propCache) {
		if c.next != nil && c.next != setterNext {
			askShared("propCache.next", c.next)
			askShared("propCache.shape", c.shape)
		}
	}
	ask(c)
	if c.poly != nil {
		for i := range c.poly.n {
			ask(&c.poly.entries[i])
		}
		c.poly.askSharedSeen()
	}
}

// askSharedSide is askShared of what objects made of s's are given.
//
//go:noinline
func (d *shapeSide) askSharedSide() {
	if d.spread != nil {
		for _, to := range d.spread.to {
			askShared("spreadLayouts.to", to)
		}
	}
	for e := d.rest; e != nil; e = e.next {
		askShared("restLayout.to", e.to)
	}
	if d.programs != nil {
		for _, p := range d.programs.byCode {
			for _, s := range p.roots {
				askShared("programSites.roots", s)
			}
		}
	}
}

// askSharedRealm is askShared of what re keeps itself.
//
//go:noinline
func (re *Realm) askSharedRealm() {
	if re.deep != nil {
		for i := range re.deep {
			askShared("deepAdd.next", re.deep[i].next)
		}
	}
	if re.jsonHints != nil {
		for _, s := range re.jsonHints {
			askShared("jsonParser.hints", s)
		}
	}
}

// askSharedTree is askShared of what t's own tables keep, and of what is kept beside
// each layout there is: one that caches alone hold is not among those the look comes by.
//
//go:noinline
func (t *shapeTree) askSharedTree() {
	for _, s := range t.roots {
		askShared("shapeTree.roots", s)
	}
	askShared("shapeTree.poly", t.poly)
	for _, s := range t.rt.shapeTable {
		if s != nil && !s.recordDead && s.side != nil {
			s.side.askSharedSide()
		}
	}
}
