package main

import (
	"fmt"
	"go/types"
	"sort"
)

// fields lists the fields and package variables of the packages outside that
// have a reference in them, or in memory they point to, other than by a type of
// those packages that is listed itself: each is memory of Go's that a
// collection does not read, and is right only where the type is rooted.
func fields(p *pkgInfo, r rules) (out []string) {
	c, _, done := checked(p, r)
	defer done()
	bare := func(t types.Type) bool { return false }
	seen := map[types.Type]bool{}
	bare = func(t types.Type) bool {
		t = types.Unalias(t)
		if seen[t] {
			return false
		}
		seen[t] = true
		defer delete(seen, t)
		if types.Identical(t, errorType) || c.isRooted(t) {
			return false
		}
		if n, ok := t.(*types.Named); ok {
			if n.Obj().Pkg() != p.pkg && p.pkgs[n.Obj().Pkg()] {
				if _, ok := n.Underlying().(*types.Struct); ok {
					return false // listed by itself
				}
			} else {
				return c.keepsAny(t)
			}
		}
		switch u := t.Underlying().(type) {
		case *types.Slice:
			return bare(u.Elem())
		case *types.Array:
			return bare(u.Elem())
		case *types.Pointer:
			return bare(u.Elem())
		case *types.Chan:
			return bare(u.Elem())
		case *types.Map:
			return bare(u.Elem()) || bare(u.Key())
		case *types.Struct:
			for i := range u.NumFields() {
				if bare(u.Field(i).Type()) {
					return true
				}
			}
		}
		return false
	}
	q := func(o *types.Package) string { return o.Name() }
	for pkg := range p.pkgs {
		if pkg == p.pkg {
			continue
		}
		for _, name := range pkg.Scope().Names() {
			o := pkg.Scope().Lookup(name)
			if v, ok := o.(*types.Var); ok && bare(v.Type()) {
				out = append(out, fmt.Sprintf("%s: var %s.%s %s", p.at(v.Pos()), pkg.Name(), name, types.TypeString(v.Type(), q)))
			}
		}
	}
	for id, o := range p.info.Defs {
		t, ok := o.(*types.TypeName)
		if !ok || t.Pkg() == p.pkg || !p.pkgs[t.Pkg()] {
			continue
		}
		s, ok := t.Type().Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for i := range s.NumFields() {
			if f := s.Field(i); bare(f.Type()) {
				out = append(out, fmt.Sprintf("%s: %s.%s.%s %s", p.at(f.Pos()), t.Pkg().Name(), id.Name, f.Name(), types.TypeString(f.Type(), q)))
			}
		}
	}
	sort.Strings(out)
	return out
}
