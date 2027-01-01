//go:build !quickjs_verify

// Package weakref is package weak, whose reads a build with the verifier's tag counts
// (Count).
//
// Who reads a weak pointer (weak.Pointer.Value) as Go's collector is about to end its
// marking waits until it has: on a machine whose CPUs are taken for 30 to 270 ms, in
// which a script stands still. So a read that a script's goroutine can put off waits for
// a time at which Go does not mark, and none is made at each evaluation of anything
// (TestVerifyWeakReadsOfTurns in internal/vm).
package weakref

import "weak"

// Pointer is weak.Pointer.
type Pointer[T any] = weak.Pointer[T]

// Make is weak.Make.
func Make[T any](ptr *T) Pointer[T] { return weak.Make(ptr) }

// Marks reports whether a test has the heaps go on as if Go's collector marked.
func Marks() bool { return false }
