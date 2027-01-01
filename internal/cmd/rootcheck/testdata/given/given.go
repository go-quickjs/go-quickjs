// Package given uses package sample as the public packages use the engine's: what its
// exported functions give, and what its host's are given, is the host's to keep. A line's
// want says that givenHosts reports it.
package given

import (
	"errors"
	"fmt"

	"github.com/go-quickjs/go-quickjs/internal/cmd/rootcheck/testdata/sample"
)

// Value names a value for the host, and root keeps it.
type Value struct {
	v    sample.Value
	root *int
	n    int
}

type Error struct{ v Value }

func (e *Error) Error() string { return "an error" }

func wrap(err error) error {
	if err == nil {
		return nil
	}
	return &Error{Value{v: 1, root: new(int)}}
}

func Raw(r *sample.Runtime) error {
	return r.Fails() // want
}

func RawInAnother(r *sample.Runtime) error {
	if err := r.Fails(); err != nil {
		return fmt.Errorf("it failed: %w", err) // want
	}
	return nil
}

func RawOfTwo(r *sample.Runtime) (int, error) {
	n, err := raw(r)
	return n, err // want
}

func raw(r *sample.Runtime) (int, error) { return 0, r.Fails() }

func RawTogether(r *sample.Runtime) (int, error) {
	return raw(r) // want
}

func RawByName(r *sample.Runtime) (err error) {
	err = r.Fails()
	return // want
}

func RawJoined(r *sample.Runtime) error {
	return errors.Join(nil, r.Fails()) // want
}

func Wrapped(r *sample.Runtime) error {
	if err := r.Fails(); err != nil {
		return wrap(err)
	}
	err := r.Fails()
	err = wrap(err)
	return err
}

func Own() error { return errors.New("its own") }

func Noted(r *sample.Runtime) error {
	return r.Fails() // gcroot: a sample's reason
}

// Host is what a host implements.
type Host interface{ Failed(err error) }

func tell(r *sample.Runtime, h Host, f func(error)) {
	h.Failed(r.Fails()) // want
	h.Failed(wrap(r.Fails()))
}

func Tell(r *sample.Runtime, h Host) { tell(r, h, nil) }

func values(v sample.Value) []Value {
	return []Value{
		{},
		{n: 1, root: new(int)},
		{v: v, root: new(int)},
		{v: v},      // want
		{v, nil, 1}, // want
		{v: 1},
		{v: v}, // gcroot: a sample's reason
	}
}

func Bare(v sample.Value) sample.Value { return v } // want

func (e *Error) Bare() []sample.Value { return nil } // want

type own struct{}

// The engine alone is given an own.
func (own) Bare() sample.Value { return 0 }

// Info is the host's.
type Info struct { // want
	Name string
	V    sample.Value
}

type info struct{ V sample.Value }
