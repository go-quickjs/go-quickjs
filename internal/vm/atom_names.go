package vm

// atom.go's test of an atom against a name (names, isName), in a file of its
// own after the layout lock's pad AN (atom_n_layoutpad.go), so that what
// changes in atom.go moves none of it (docs/optimizing.md, "The layout
// lock").

// names reports whether a is the atom of the string key name.
func (t *atomTable) names(a Atom, name string) bool {
	if a.IsIndex() {
		idx, ok := arrayIndexOf(name)
		return ok && idx == a.Index()
	}
	e := t.at(a)
	if e.dead {
		t.deadAtom("compared", a-t.baseLen())
		return false
	}
	return e.sym == 0 && e.name == name
}

// isName reports whether a is the atom of the string key name, and no
// index's.
//
//go:noinline
func (t *atomTable) isName(a Atom, name string) bool {
	if a.IsIndex() {
		return false
	}
	e := t.at(a)
	if e.dead {
		t.deadAtom("compared", a-t.baseLen())
		return false
	}
	return e.sym == 0 && e.name == name
}
