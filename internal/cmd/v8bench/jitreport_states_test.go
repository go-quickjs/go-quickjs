//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package main

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
)

// TestCodeStatesLeavesOutStatics has codeStates hash two descriptions
// apart only where the code is described apart: an encoding's addresses
// of the binary's statics, which linux/amd64 loads from 0x400000, below
// 1<<32, differ between two builds and are left out; a PC is not.
func TestCodeStatesLeavesOutStatics(t *testing.T) {
	t.Parallel()
	code := func(cell, barrier uint64, pc uint32) *mir.Code {
		enc := &abi.Encoding{UndefinedCell: cell, WriteBarrier: barrier, Undefined: 0xfff9800000000001}
		f := &abi.ExitFrame{Locals: 4, Enc: enc}
		return &mir.Code{Exits: []*abi.ExitDescriptor{{Kind: 1, PC: pc, Frame: f}}}
	}
	a := codeStates(code(47433184, 47608400, 12))
	if b := codeStates(code(47429104, 47604304, 12)); a != b {
		t.Errorf("the statics' addresses of two linux builds hash apart: %s, %s", a, b)
	}
	if b := codeStates(code(0x1404a2b40, 0x1404b6c80, 12)); a != b {
		t.Errorf("the statics' addresses of a windows build hash apart from a linux one's: %s, %s", a, b)
	}
	if b := codeStates(code(47433184, 47608400, 13)); a == b {
		t.Errorf("descriptions of two PCs hash alike: %s", a)
	}
}
