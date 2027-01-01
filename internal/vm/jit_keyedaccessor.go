//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// An element read by a key string whose site met one key and a getter by
// it, compiled as a named read's accessor site behind a test of the key
// (ssa's keyedAccessor): what the site learns, and what Accessor answers.

// jitKeyAtom is the atom k, a string, names a property by, other than an
// index's: one the runtime has, made by none here.
func (r *Runtime) jitKeyAtom(k Value) (Atom, bool) {
	if !k.IsString() {
		return 0, false
	}
	var n propertyName
	if err := r.toPropertyName(k, &n); err != nil {
		return 0, false
	}
	a, ok := n.atom, n.hasAtom
	if !ok {
		a, ok = n.lookup(r)
	}
	return a, ok && !a.IsIndex()
}

// jitSiteKey is the key an element read's site has learned, a string: its text
// beside its atom. The site keeps no name alive, and the number of one that has
// died is another's in time, a string's or a symbol's.
type jitSiteKey struct {
	atom Atom
	name string
}

// siteKey is the atom of the key k now, or false where no name has k's text: its
// number while that stands for the text, or the one the text was given since.
func (r *Runtime) siteKey(k *jitSiteKey) (Atom, bool) {
	if k == nil {
		return 0, false
	}
	if e := r.atoms.at(k.atom); !e.dead && e.sym == 0 && e.name == k.name {
		return k.atom, true
	}
	a, ok := r.atoms.lookup(k.name)
	if !ok {
		return 0, false
	}
	return a, true
}

// jitKeyedAccessorSeen learns, at the element read at register pc rpc that
// met o's property named by k, a string, as a getter's -- o's own or a
// prototype's (jitAccessorCaseOf) -- the getter with the key's atom: a site
// that met one key, its receivers of a few shapes and one getter, is then
// compiled as a named read's accessor site behind a test that the key is
// that key's string (ssa's keyed accessor read, OpKeyIs), its getter called
// natively, where Go could not call it from native code and the read left
// at each. A second key, or what jitAddAccessorCase makes megamorphic,
// leaves the read as before. It reports whether it learned anything.
func (r *Runtime) jitKeyedAccessorSeen(l *jitEntry, rpc int, o Object, k Value) bool {
	atom, ok := r.jitKeyAtom(k)
	if !ok {
		return false
	}
	sh := r.objCacheShape(o)
	if sh == nil {
		return false
	}
	if p := jitPolyAt(l.poly, rpc); p != nil && p.mega {
		// Before the case is looked for, which may give o a layout of its
		// own (jitChainLayout): a factory's objects had each been given one.
		return false
	}
	a, ok := r.jitAccessorCaseOf(o, sh, atom, false)
	if !ok {
		return false
	}
	p := jitPolySiteAt(l, rpc)
	switch {
	case p.mega:
		return false
	case p.key == nil || p.key.atom != atom:
		name := r.atoms.entry(atom).name
		if p.key != nil && p.key.name != name {
			p.mega = true
			return true
		}
		p.key = &jitSiteKey{atom, name}
	case r.atoms.entry(atom).name != p.key.name:
		p.mega = true
		return true
	}
	return r.jitAddAccessorCase(p, a)
}

// keyedAccessorOf is Accessor's site for the element read at register pc
// rpc, of either form's code, that met one key and getters by it
// (jitKeyedAccessorSeen): a named read's of the key's atom, by the cases
// the code learned at its exits, as accessorOf makes one.
func (fb *jitFeedback) keyedAccessorOf(rpc int) (ssa.AccessorSite, []jitAccessorFn, bool) {
	if fb.e == nil || fb.root != nil && !fb.e.reg {
		return ssa.AccessorSite{}, nil, false
	}
	p := jitPolyAt(fb.e.poly, rpc)
	if p == nil || p.mega {
		return ssa.AccessorSite{}, nil, false
	}
	key, ok := fb.r.siteKey(p.key)
	if !ok {
		return ssa.AccessorSite{}, nil, false
	}
	k := fb.keep()
	k.learned = append(k.learned, key)
	cases, fns := fb.r.jitAccessorsAt(&propCache{}, p, false)
	a, ok := fb.accessorSiteOf(cases, fns, key, false)
	return a, fns, ok
}

// keyedAccessorAt is Accessor's answer for the element read at register
// pc rpc that met one key's getter (keyedAccessorOf).
func (f *jitRegFeedback) keyedAccessorAt(rpc int) (ssa.AccessorSite, bool) {
	a, fns, ok := f.fb.keyedAccessorOf(rpc)
	return f.accessorCalled(a, fns, ok, false)
}

// keyedAccessorAt is the register pc of the program's instruction pc where
// it is an element read by a key, read as it is (get_index's), which a
// key string may name a getter at (jitKeyedAccessorSeen).
func (c *jitPropCode) keyedAccessorAt(pc int) (int, bool) {
	w, op, ok := c.at(pc)
	if !ok || !c.cl || op != ir.ArrayRead || !c.p.Code[pc].Reference || w.Op() != bytecode.RGetIndex {
		return 0, false
	}
	return int(c.p.Origin[pc]), true
}
