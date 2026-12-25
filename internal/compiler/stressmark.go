package compiler

import (
	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/compiler/regcomp"
)

// stressStatement begins statement s with a debug instruction where its
// function is one of regcomp.StressMark's, chosen by where its first statement
// lies, so that a program's are the same at each run.
func (c *compiler) stressStatement(s ast.Stmt) {
	if c.stressMarked == 0 {
		c.stressMarked = 1
		if c.parent != nil && uint32(s.Pos())*2654435761>>16%*regcomp.StressMark == 0 {
			c.stressMarked = 2
		}
	}
	if c.stressMarked == 2 {
		c.reg.NoteDebug(int32(s.Pos()), 0, false)
	}
}
