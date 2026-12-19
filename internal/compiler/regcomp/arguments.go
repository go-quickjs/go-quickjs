package regcomp

import "github.com/go-quickjs/go-quickjs/internal/ast"

type argumentsNotes struct {
	aliases [][2]notedIdent
	reads   []notedIdent
}

// notedIdent is an identifier the walk noted, by its key and its number
// (ast.Ident.ID), which find its slot.
type notedIdent struct {
	_    [0]func()
	key  identKey
	num  uint32
	name string
}

// noted is id as a notedIdent.
func (r *Record) noted(id *ast.Ident) notedIdent {
	return notedIdent{key: r.keyOf(id), num: r.num(id), name: id.Name}
}

// argumentsNotes is the walk's notes of r's possible arguments aliases,
// or nil.
func (r *Record) argumentsNotes() *argumentsNotes {
	if r.rare == nil {
		return nil
	}
	return r.rare.arguments
}

// argumentsAliases keeps safe aliases on the arguments binding's one
// register, so that a slow index read materializes the object for them all.
// It belongs to this compile; the deferred compiler's AST and Record stay
// unchanged.
type argumentsAliases struct {
	slot  uint32
	inits map[int32]bool
	reads map[int32]bool
}

func (g *gen) argumentsAliases() *argumentsAliases {
	fn := g.fn
	notes := g.rec.argumentsNotes()
	if notes == nil || !fn.UsesArguments || fn.ForwardsArguments || !fn.HasSimpleParams || fn.HasRest ||
		fn.Async || fn.Generator || fn.TopLevel || fn.Debug != nil || g.rec.hasEvals() || g.rec.hasWiths() {
		return nil
	}
	root := -1
	for i, l := range fn.Locals {
		if l.Name == "arguments" {
			if root >= 0 || l.Captured {
				return nil
			}
			root = i
		}
	}
	if root < fn.ParamCount {
		return nil
	}
	a := &argumentsAliases{slot: uint32(root), inits: map[int32]bool{}, reads: map[int32]bool{}}
	aliases := map[uint32]int32{}
	// A declaration directly in the body runs before every later read of
	// its alias. Declarations in branches or loops need a dominance proof.
	for _, pair := range notes.aliases {
		id, src := pair[0], pair[1]
		r, _ := g.rec.readOf(src.key, src.num)
		w, _ := g.rec.writeOf(id.key, id.num)
		if (r.Kind != ResLocal && r.Kind != ResLazyArgs) || int(r.Index) != root ||
			(w.Kind != ResLocal && w.Kind != ResLocalInit) || int(w.Index) < fn.ParamCount ||
			int(w.Index) >= len(fn.Locals) || w.Index == a.slot || fn.Locals[w.Index].Captured {
			continue
		}
		if _, ok := aliases[w.Index]; ok {
			return nil
		}
		aliases[w.Index] = id.key.start
		a.inits[id.key.start], a.reads[src.key.start] = true, true
	}
	if len(aliases) == 0 {
		return nil
	}
	for _, slot := range g.rec.Funcs {
		if _, ok := aliases[slot]; slot == a.slot || ok {
			return nil
		}
	}
	for _, id := range notes.reads {
		r, _ := g.rec.readOf(id.key, id.num)
		if _, ok := aliases[r.Index]; (r.Kind == ResLocal || r.Kind == ResLocalCheck || r.Kind == ResLazyArgs) && (r.Index == a.slot || ok) {
			a.reads[id.key.start] = true
		}
	}
	// Every read must be one the walk proved a member read, or an alias's
	// initializer. Stores, escapes and captures retain the ordinary object.
	ok := true
	g.rec.each(func(s *identSlot) bool {
		if s.read.isSet() && (s.read.kind() == ResLocal || s.read.kind() == ResLocalCheck || s.read.kind() == ResLazyArgs) {
			i := s.read.index()
			if al, isAl := aliases[i]; i == a.slot || isAl {
				if !a.reads[s.pos()] || isAl && s.pos() <= al {
					ok = false
					return false
				}
			}
		}
		if s.write.isSet() && (s.write.kind() == ResLocal || s.write.kind() == ResLocalCheck || s.write.kind() == ResLocalInit) {
			i := s.write.index()
			if _, isAl := aliases[i]; i == a.slot || isAl && !a.inits[s.pos()] {
				ok = false
				return false
			}
		}
		return true
	})
	if !ok {
		return nil
	}
	return a
}

// NoteArgumentsAliases records possible aliases for the existing walk to
// collect reads of. Only declarations directly in the body are candidates:
// their initialization precedes every later read outside a nested function.
func (r *Record) NoteArgumentsAliases(body []ast.Stmt) {
	if r == nil {
		return
	}
	for _, s := range body {
		d, ok := s.(*ast.VarDecl)
		if !ok || d.Kind.IsUsing() {
			continue
		}
		for _, d := range d.Decls {
			id, ok := d.Target.(*ast.Ident)
			if !ok {
				continue
			}
			src, ok := d.Init.(*ast.Ident)
			if ok && src.Name == "arguments" {
				x := r.rareOf()
				if x.arguments == nil {
					x.arguments = &argumentsNotes{}
				}
				x.arguments.aliases = append(x.arguments.aliases, [2]notedIdent{r.noted(id), r.noted(src)})
			}
		}
	}
}

// NoteArgumentsRead records a read of a candidate alias's length or element.
// Calls with a member receiver, stores, updates and deletes walk their base
// directly, so they leave an unapproved binding read in the record.
func (r *Record) NoteArgumentsRead(m *ast.Member) {
	if r == nil || r.rare == nil || r.rare.arguments == nil || m.Optional || !m.Computed && memberName(m) != "length" {
		return
	}
	notes := r.rare.arguments
	id, ok := m.Object.(*ast.Ident)
	if !ok {
		return
	}
	if id.Name != "arguments" {
		found := false
		for _, p := range notes.aliases {
			found = found || p[0].name == id.Name
		}
		if !found {
			return
		}
	}
	notes.reads = append(notes.reads, r.noted(id))
}
