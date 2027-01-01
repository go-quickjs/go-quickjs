// Package layoutcheck writes the files by which a build of package vm checks at
// its start that its layout is the one its generated machine code was made
// from: nativegen's for the native handlers, regexpgen's and stringgen's for the
// routines the JIT's code calls. The baseline tier's routines are laid from a
// struct of values, not from names, and are checked by its sum (baselinegen).
package layoutcheck

import (
	"bytes"
	"fmt"
	"go/format"
	"maps"
	"slices"
	"strings"
)

// JITBuild is the JIT's build constraint (internal/vm's jit.go and jit_*.go).
const JITBuild = "quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))"

// Reads is what emitters read of a layout while the files of a build's group
// are made: each offset's and size's value by name, as the code was made for
// them.
type Reads struct {
	offsets, sizes map[string]int64
	// conflicts names what two of the group's layouts gave other values.
	conflicts []string
}

// NewReads is what emitters have read before they begin.
func NewReads() *Reads {
	return &Reads{offsets: map[string]int64{}, sizes: map[string]int64{}}
}

// Note records name's value, a size or an offset.
func (s *Reads) Note(name string, v int64, size bool) {
	if s == nil {
		return
	}
	m := s.offsets
	if size {
		m = s.sizes
	}
	if w, ok := m[name]; ok && w != v {
		s.conflicts = append(s.conflicts, name)
	}
	m[name] = v
}

// Take takes what s has of type t out of it.
func (s *Reads) Take(t string) *Reads {
	out := NewReads()
	for name, v := range s.offsets {
		if of, _, _ := strings.Cut(name, "."); of == t {
			out.offsets[name] = v
			delete(s.offsets, name)
		}
	}
	if v, ok := s.sizes[t]; ok {
		out.sizes[t] = v
		delete(s.sizes, t)
	}
	return out
}

// qualified are the types of other packages the layout gives offsets of,
// by the name the layout gives them, and the package each is in.
var qualified = map[string][2]string{
	"Context":          {"abi.Context", "github.com/go-quickjs/go-quickjs/internal/jit/abi"},
	"InWords":          {"abi.InWords", "github.com/go-quickjs/go-quickjs/internal/jit/abi"},
	"Bounds":           {"abi.Bounds", "github.com/go-quickjs/go-quickjs/internal/jit/abi"},
	"SwitchCase":       {"bytecode.SwitchCase", "github.com/go-quickjs/go-quickjs/internal/bytecode"},
	"Function":         {"bytecode.Function", "github.com/go-quickjs/go-quickjs/internal/bytecode"},
	"RegCode":          {"bytecode.RegCode", "github.com/go-quickjs/go-quickjs/internal/bytecode"},
	"Constant":         {"bytecode.Constant", "github.com/go-quickjs/go-quickjs/internal/bytecode"},
	"NativeFast":       {"regexp.NativeFast", "github.com/go-quickjs/go-quickjs/internal/regexp"},
	"Header":           {"heap.Header", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"ValueArrayHeader": {"heap.ValueArrayHeader", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"RawArrayHeader":   {"heap.RawArrayHeader", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"ObjectHeader":     {"heap.ObjectHeader", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"ArrayHeader":      {"heap.ArrayHeader", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"ExoticHeader":     {"heap.ExoticHeader", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"FunctionHeader":   {"heap.FunctionHeader", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"CellHeader":       {"heap.CellHeader", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"StringHeader":     {"heap.StringHeader", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"ConsStringObj":    {"heap.ConsStringObj", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"ExternStringObj":  {"heap.ExternStringObj", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"SliceStringObj":   {"heap.SliceStringObj", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"AccessorObj":      {"heap.AccessorObj", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"SymbolObj":        {"heap.SymbolObj", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"RecordWordObj":    {"heap.RecordWordObj", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"HeapBigIntObj":    {"heap.HeapBigIntObj", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"ExternSlot":       {"heap.ExternSlot", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"View":             {"heap.View", "github.com/go-quickjs/go-quickjs/internal/heap"},
	"GoCallState":      {"abi.GoCallState", "github.com/go-quickjs/go-quickjs/internal/jit/abi"},
	"GoArg":            {"abi.GoArg", "github.com/go-quickjs/go-quickjs/internal/jit/abi"},
	"ObjectPool":       {"abi.ObjectPool", "github.com/go-quickjs/go-quickjs/internal/jit/abi"},
	"Encoding":         {"abi.Encoding", "github.com/go-quickjs/go-quickjs/internal/jit/abi"},
}

// File is the Go file, name in package pkg, vm or another, built where build
// holds, that
// checks at init that package vm's layout is the one from which generator made
// what such a build runs, what: every offset and size s holds, compared with
// unsafe.Offsetof and unsafe.Sizeof. The comparisons are constants, which
// the compiler folds: a build whose layout matches runs no check, and one
// that does not -- a field added, what not made again -- panics
// at its start, before any of it reads a field at an offset it no
// longer has.
func File(name, pkg, build, generator, what string, s *Reads) ([]byte, error) {
	if len(s.conflicts) > 0 {
		slices.Sort(s.conflicts)
		return nil, fmt.Errorf("layoutcheck: the layouts of %s's builds differ at %s", name, strings.Join(slices.Compact(s.conflicts), ", "))
	}
	typeOf := func(t string) string {
		if q, ok := qualified[t]; ok {
			return q[0]
		}
		return t
	}
	imports := []string{"unsafe"}
	var terms []string
	for _, n := range slices.Sorted(maps.Keys(s.offsets)) {
		t, f, ok := strings.Cut(n, ".")
		if !ok {
			return nil, fmt.Errorf("layoutcheck: offset %q names no field", n)
		}
		if q, ok := qualified[t]; ok && !slices.Contains(imports, q[1]) {
			imports = append(imports, q[1])
		}
		terms = append(terms, fmt.Sprintf("unsafe.Offsetof((*%s)(nil).%s) != %d", typeOf(t), f, s.offsets[n]))
	}
	for _, n := range slices.Sorted(maps.Keys(s.sizes)) {
		if q, ok := qualified[n]; ok && !slices.Contains(imports, q[1]) {
			imports = append(imports, q[1])
		}
		terms = append(terms, fmt.Sprintf("unsafe.Sizeof(*(*%s)(nil)) != %d", typeOf(n), s.sizes[n]))
	}
	slices.Sort(imports)
	var b bytes.Buffer
	fmt.Fprintf(&b, "//go:build %s\n\n", build)
	fmt.Fprintf(&b, "// Code generated by %s (internal/vm/internal/%[1]s). DO NOT EDIT.\n\n", generator)
	fmt.Fprintf(&b, "package %s\n\n", pkg)
	b.WriteString("import (\n")
	for _, p := range imports {
		fmt.Fprintf(&b, "\t%q\n", p)
	}
	b.WriteString(")\n\n")
	b.WriteString(comment(fmt.Sprintf("The offsets and sizes of package %s's types that this build's %s were made for, each compared with the build's own: constants, which the compiler folds, so that a build whose layout is theirs checks nothing at its start, and one whose layout changed since panics there, before any of them reads a field where it no longer is.", pkg, what)))
	b.WriteString("func init() {\n\tif ")
	for i, t := range terms {
		if i > 0 {
			b.WriteString(" ||\n\t\t")
		}
		b.WriteString(t)
	}
	b.WriteString(" {\n\t\tpanic(\"" + what + " generated for an older layout: run go generate ./internal/vm\")\n\t}\n}\n")
	return format.Source(b.Bytes())
}

// comment is text as a comment of lines of 77 columns at most.
func comment(text string) string {
	var b strings.Builder
	line := "//"
	for _, w := range strings.Fields(text) {
		if len(line)+1+len(w) > 77 {
			b.WriteString(line + "\n")
			line = "//"
		}
		line += " " + w
	}
	return b.String() + line + "\n"
}
