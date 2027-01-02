package quickjs

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// Scope has values that the host lets go of together, by Close. It is for a host
// that reads many: a Value that is a scope's costs the host no memory of its own
// and leaves Go's collector nothing to find out.
//
//	s := rt.NewScope()
//	defer s.Close()
//	list := s.Value(answer)
//	for i := range list.Len() {
//		item, err := list.Index(i) // a value of the scope's, as list is
//		...
//	}
//
// What is got from a scope's value -- by Get, Index, Call, New, Await, or as a Value
// that Decode fills in -- is a value of the same scope. A scope's value is used
// like any other, and may be passed wherever a Value may: what the runtime was given
// it keeps as long as it needs, also after the scope.
//
// Close ends the scope and with it its values and all copies of them. To use one
// after that is a mistake that is told: each method that returns an error returns one
// that errors.Is finds ErrClosed in, and the others answer as those of a released Value
// do: String gives "<closed>". So the host takes what it needs, a string's text too,
// before it closes the scope. A value that is to outlast its scope is taken out of it by
// Value.Keep, which costs what an ordinary Value does, or handed to another scope by
// Scope.Value.
//
// Scopes need not end in the order in which they began, and one may be kept for as
// long as the host likes, across calls too. One that is never closed keeps what it has
// until the Runtime is closed, for nothing finds out that the host has dropped it:
// Runtime.OpenScopes tells how many there are. Closing the Runtime ends all of them.
//
// Like a Runtime, a Scope is used by one goroutine at a time, the one that has the
// runtime.
type Scope struct {
	s  heap.Scope
	rt *vm.Runtime
}

// NewScope begins a scope, which its Close ends. That of a closed runtime has ended
// already. A Go function that a script calls gets a scope for the call by taking a *Scope
// as its first parameter (see Encode).
func (r *Runtime) NewScope() *Scope {
	s := new(Scope)
	s.s.Begin()
	if r == nil || r.closed || r.rt == nil {
		s.s.Cell().Ends()
		return s
	}
	s.rt = r.rt
	r.scopes++
	return s
}

// Value gives v as a value of the scope, so that what is got from it is too. v
// itself stays what it was, an ordinary Value or another scope's: it does not end with
// this one. A Release of v meanwhile ends v and its copies but not what Value gave,
// which goes on until the scope ends. A number, a boolean, undefined or null is in no
// scope, and is given back as it is. Where the scope has ended, v has, or v is of
// another runtime, the result is a value that has ended.
func (s *Scope) Value(v Value) Value {
	c := s.s.Cell()
	if v.root == nil || v.root == c {
		return v
	}
	if s.rt != v.rt || v.closed() {
		return ended(v)
	}
	if !c.Released() && !c.Lend(v.root) {
		s.rt.BeginUse()
		s.rt.KeepInScope(c, v.v)
		s.rt.EndUseNow()
		v.keep()
	}
	return Value{v: v.v, root: c, rt: v.rt}
}

// ended is v as a value of a scope that has ended.
func ended(v Value) Value {
	var s heap.Scope
	s.Begin()
	s.Cell().Ends()
	out := Value{v: v.v, root: s.Cell(), rt: v.rt}
	v.keep()
	return out
}

// Close ends the scope, its values and their copies. What the runtime has of them no
// other way is garbage from then on. A second Close does nothing, nor does one after the
// Runtime's.
func (s *Scope) Close() {
	c := s.s.Cell()
	if c.Released() {
		return
	}
	s.ended()
	if !c.Ends() {
		s.rt.BeginUse()
		s.rt.CloseScope(c)
		s.rt.EndUseNow()
	}
}

// closeInCall is Close within a call of the runtime's, which has it already.
func (s *Scope) closeInCall() {
	if c := s.s.Cell(); !c.Released() {
		s.ended()
		s.rt.CloseScope(c)
	}
}

// ended counts s out of the open ones.
func (s *Scope) ended() {
	if host, _ := s.rt.Host.(*Runtime); host != nil {
		host.scopes--
	}
}

// Keep gives v as a value of no scope, one that the host has until it drops it or calls
// its Release. Of a scope's value it is another Value, which the scope's end leaves as it
// is. Of one that is in no scope it is the same again, and a Release of either ends
// both. Of one whose scope has ended it is no more than that.
//
// What Bytes gave of a WebAssembly memory for the scope's value still ends with the
// scope: a host that keeps the value asks the kept one for its Bytes again.
func (v Value) Keep() Value {
	if v.root == nil || !v.root.IsScope() || v.closed() {
		return v
	}
	root, ok := v.rt.ReadRoot(v.v)
	v.keep()
	if !ok {
		var g vm.EntryGuard
		if _, ok := v.enterHost(true, &g); !ok {
			return v
		}
		defer g.Exit()
		root = v.rt.NewHostRoot(v.v)
		v.keep()
		g.Complete()
	}
	return Value{v: v.v, root: root, rt: v.rt}
}

// OpenScopes is how many of the runtime's scopes have not been closed. It is for a
// test, or a host's own figures, to find one that was forgotten.
func (r *Runtime) OpenScopes() int {
	if r == nil {
		return 0
	}
	return r.scopes
}

// give is val, which was got from v, for the host: of v's scope if v is of one.
func (v Value) give(val vm.Value) Value { return wrapOf(v.rt, v.root, val) }

// wrapOf is wrapValue, but of the scope that has the cell of, if it is a scope's. One that
// has ended meanwhile gives a value that has ended.
func wrapOf(rt *vm.Runtime, of *heap.RootCell, val vm.Value) Value {
	var root *heap.RootCell
	if val.NeedsHostRoot() {
		root = rootOf(rt, of, val)
	}
	return Value{v: val, root: root, rt: rt}
}

// rootOf is the root of val, which needs one: that of the scope that has the cell of, if it
// is a scope's, and otherwise one of its own.
func rootOf(rt *vm.Runtime, of *heap.RootCell, val vm.Value) *heap.RootCell {
	if of != nil && of.IsScope() {
		rt.KeepInScope(of, val)
		return of
	}
	return rt.NewHostRoot(val)
}

// closedErr is the error of a value that is closed.
func (v Value) closedErr() error {
	if v.root != nil && v.root.IsScope() && v.root.Released() {
		return errScopeEnded
	}
	return ErrClosed
}

// errScopeEnded is ErrClosed of a value whose scope has ended.
var errScopeEnded error = scopeEnded{}

type scopeEnded struct{}

func (scopeEnded) Error() string { return "quickjs: the scope of the value has ended" }
func (scopeEnded) Unwrap() error { return ErrClosed }
