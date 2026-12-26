//go:build !quickjs_verify

package ssa

// verifyLiveness is set by the quickjs_verify build tag (liveverify_on.go).
const verifyLiveness = false

func liveAcrossRef(*Func) ([]*Value, [][]*Value) { panic("ssa: liveAcrossRef without quickjs_verify") }

func checkKeeps(*Func) { panic("ssa: checkKeeps without quickjs_verify") }

func checkCallStates(*Func) { panic("ssa: checkCallStates without quickjs_verify") }

func checkOperands(*Func) { panic("ssa: checkOperands without quickjs_verify") }

func checkUnmade(*Func) { panic("ssa: checkUnmade without quickjs_verify") }

func checkSlotStores(*Func) { panic("ssa: checkSlotStores without quickjs_verify") }

func checkShadows(*Func) { panic("ssa: checkShadows without quickjs_verify") }
