package nativegen

import (
	"bytes"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// readSet is what the emitters read of a layout while the files of a
// build's group are made (GenerateReadable): each offset's and size's
// value by name, as the handlers were made for them.
type readSet struct {
	offsets, sizes map[string]int64
	// conflicts names what two of the group's layouts gave other values.
	conflicts []string
}

// reading is the group being made, nil while no file is: the reader
// notes into it what the emitters read (reader's off and size).
var reading *readSet

func newReadSet() *readSet {
	return &readSet{offsets: map[string]int64{}, sizes: map[string]int64{}}
}

// note records name's value, a size or an offset.
func (s *readSet) note(name string, v int64, size bool) {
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

// words are the words native code of every generator shares, whose offsets the
// emitters take from package abi's constants, not from the layout they read.
var words = []reflect.Type{reflect.TypeFor[abi.Context](), reflect.TypeFor[abi.InWords](), reflect.TypeFor[abi.Bounds]()}

// noteWords records the offset of every field of words: a field that moves
// moves code that is not made again with it, whichever generator's.
func (s *readSet) noteWords() {
	for _, t := range words {
		for i := range t.NumField() {
			if f := t.Field(i); f.IsExported() {
				s.note(t.Name()+"."+f.Name, int64(f.Offset), false)
			}
		}
	}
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
}

// layoutCheck is the Go file, built where build holds, that checks at
// init that package vm's layout is the one the native handlers of such a
// build were made from: every offset and size s holds, compared with
// unsafe.Offsetof and unsafe.Sizeof. The comparisons are constants, which
// the compiler folds: a build whose layout matches runs no check, and one
// that does not -- a field added, the handlers not made again -- panics
// at its start, before any handler reads a field at an offset it no
// longer has.
func layoutCheck(name, build string, s *readSet) (File, error) {
	if len(s.conflicts) > 0 {
		slices.Sort(s.conflicts)
		return File{}, fmt.Errorf("nativegen: the layouts of %s's builds differ at %s", name, strings.Join(slices.Compact(s.conflicts), ", "))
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
			return File{}, fmt.Errorf("nativegen: offset %q names no field", n)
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
	b.WriteString("// Code generated by nativegen (internal/vm/internal/nativegen). DO NOT EDIT.\n\n")
	b.WriteString("package vm\n\n")
	b.WriteString("import (\n")
	for _, p := range imports {
		fmt.Fprintf(&b, "\t%q\n", p)
	}
	b.WriteString(")\n\n")
	b.WriteString("// The offsets and sizes of package vm's types that this build's native\n")
	b.WriteString("// handlers were made for, each compared with the build's own: constants,\n")
	b.WriteString("// which the compiler folds, so that a build whose layout is the handlers'\n")
	b.WriteString("// checks nothing at its start, and one whose layout changed since panics\n")
	b.WriteString("// there, before a handler reads a field where it no longer is.\n")
	b.WriteString("func init() {\n\tif ")
	for i, t := range terms {
		if i > 0 {
			b.WriteString(" ||\n\t\t")
		}
		b.WriteString(t)
	}
	b.WriteString(" {\n\t\tpanic(\"native handlers generated for an older layout: run go generate ./internal/vm\")\n\t}\n}\n")
	return File{Name: name, Data: b.Bytes()}, nil
}
