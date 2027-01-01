package nativegen

import (
	"reflect"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/vm/internal/layoutcheck"
)

// reading is the group being made, nil while no file is: the reader
// notes into it what the emitters read (reader's off and size).
var reading *layoutcheck.Reads

// words are the words native code of every generator shares, whose offsets the
// emitters take from package abi's constants, not from the layout they read.
var words = []reflect.Type{reflect.TypeFor[abi.Context](), reflect.TypeFor[abi.InWords](), reflect.TypeFor[abi.Bounds]()}

// noteWords records in s the offset of every field of words: a field that moves
// moves code that is not made again with it, whichever generator's.
func noteWords(s *layoutcheck.Reads) {
	for _, t := range words {
		for i := range t.NumField() {
			if f := t.Field(i); f.IsExported() {
				s.Note(t.Name()+"."+f.Name, int64(f.Offset), false)
			}
		}
	}
}

// layoutCheck is the file name, built where build holds, that checks at init
// that package vm's layout is the one the native handlers were made from.
func layoutCheck(name, build string, s *layoutcheck.Reads) (File, error) {
	data, err := layoutcheck.File(name, "vm", build, "nativegen", "native handlers", s)
	return File{Name: name, Data: data}, err
}
