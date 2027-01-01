package vm

import (
	"strconv"
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/sourcemap"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
)

// Stack traces through source maps, as Node's --enable-source-maps writes
// them: a frame in a script that names its source map with
// //# sourceMappingURL= is placed in the source it was compiled from -- the
// TypeScript, say -- and called by the name the map gives it there.
//
// A runtime maps nothing until a host gives it a loader, and then reads a
// script's map the first time a stack in it is written, once. A trace a
// script's Error.prepareStackTrace makes gets the frames as they are, as
// Node's does.

// SourceMapLoader reads the source map a script names: script is the name
// it was run under, and url what its //# sourceMappingURL= comment says. It
// returns the map's JSON and its own URL, against which the sources it
// names are resolved, or false for no map.
type SourceMapLoader func(script, url string) (data []byte, base string, ok bool)

// sourceMaps is a runtime's maps, by the script they are of; nil where a
// script's could not be read.
type sourceMaps struct {
	load SourceMapLoader
	// maps' keys are weak: a script a host has let go of goes, with its map.
	maps map[weak.Pointer[bytecode.Script]]*sourcemap.Map
	// at is how many entries maps is to have before it is looked through for
	// scripts since collected.
	at int
}

// SetSourceMapLoader has stack traces mapped through the source maps load
// reads; nil maps none.
func (r *Runtime) SetSourceMapLoader(load SourceMapLoader) {
	if load == nil {
		r.sourceMaps = nil
		return
	}
	r.sourceMaps = &sourceMaps{load: load, maps: map[weak.Pointer[bytecode.Script]]*sourcemap.Map{}, at: 32}
}

// mapped is what a trace asks a source map of a frame, and what it says of
// the frame beside what the map gives. It names nothing of the heap, so that
// a stack read after the runtime has closed is placed too (closedStack).
type mapped struct {
	script             *bytecode.Script
	at, starts, caller scriptPos // the frame, its function, and what called it
	calledHere         bool      // caller is in the same script
	construct          bool
	typeName, fnName   string
}

// scriptPos is a line and a column of a script, from 1.
type scriptPos struct{ line, col int32 }

// find is the place m gives p.
func (p scriptPos) find(m *sourcemap.Map) (sourcemap.Entry, bool) {
	return m.Find(int(p.line)-1, int(p.col)-1)
}

// mappedOf is what the map of fr's script would be asked of fr, and false
// where the script names none. next is the frame that called it, or nil.
func (r *Runtime) mappedOf(fr, next *stackFrame) (mapped, bool) {
	if fr.fn == nil || fr.fn.Script == nil || fr.isEval() || fr.fn.Script.SourceMapURL() == "" {
		return mapped{}, false
	}
	p := mapped{script: fr.fn.Script, construct: fr.construct(), fnName: fr.functionName(r)}
	p.at.line, p.at.col = fr.position()
	p.starts.line, p.starts.col = fr.enclosing()
	if next != nil && next.fn != nil && next.fileName() == fr.fileName() {
		p.calledHere = true
		p.caller.line, p.caller.col = next.position()
	}
	if !p.construct && !r.isToplevel(fr) {
		p.typeName = r.typeName(fr)
		if p.fnName == "" {
			p.fnName = r.methodName(fr)
		}
	}
	return p, true
}

// mapOf is the map of script s, read the first time it is asked for, or nil.
func (sm *sourceMaps) mapOf(s *bytecode.Script) *sourcemap.Map {
	if m, seen := sourceMapSeen[struct{}](sm, s); seen {
		return m
	}
	var m *sourcemap.Map
	if data, base, ok := sm.load(s.Name, s.SourceMapURL()); ok {
		m, _ = sourcemap.Parse(data, base)
	}
	keepSourceMap[struct{}](sm, s, m)
	return m
}

// write writes a frame placed through its script's source map, as Node's
// serializeJSStackFrame does, and reports false where the script has none or
// the map places the frame nowhere.
func (p *mapped) write(b *strings.Builder, sm *sourceMaps) bool {
	m := sm.mapOf(p.script)
	if m == nil {
		return false
	}
	e, ok := p.at.find(m)
	if !ok {
		return false
	}
	if p.construct {
		b.WriteString("new ")
	}
	if p.typeName != "" && p.typeName != "global" {
		b.WriteString(p.typeName)
		b.WriteByte('.')
	}
	switch name := p.originalName(m); {
	case name != "":
		b.WriteString(name)
	case p.fnName != "":
		b.WriteString(p.fnName)
	default:
		b.WriteString("<anonymous>")
	}
	b.WriteString(" (")
	b.WriteString(sourcemap.Path(e.Source))
	b.WriteByte(':')
	b.WriteString(strconv.Itoa(e.Line + 1))
	b.WriteByte(':')
	b.WriteString(strconv.Itoa(e.Column + 1))
	b.WriteByte(')')
	return true
}

// originalName is the name a frame's function had in the source, as Node's
// getOriginalSymbolName finds it: the name the map gives the function's
// start, or else the one it gives the call of it in the same script.
func (p *mapped) originalName(m *sourcemap.Map) string {
	if e, ok := p.starts.find(m); ok && e.Name != "" {
		return e.Name
	}
	if p.calledHere {
		if e, ok := p.caller.find(m); ok {
			return e.Name
		}
	}
	return ""
}

// enclosing is where the frame's function begins, as
// CallSite.getEnclosingLineNumber and getEnclosingColumnNumber say: the
// file's start for code placed above it, a wrapper's.
func (fr *stackFrame) enclosing() (line, col int32) {
	if fr.fn == nil || fr.fn.Script == nil {
		return 0, 0
	}
	line, col = fr.fn.Script.Position(fr.fn.Start)
	if line < 1 {
		return 1, 1
	}
	return line, col
}
