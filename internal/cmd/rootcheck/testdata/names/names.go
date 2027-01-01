// Package names has what a JIT keeps and what writes names into it, each write that
// nobody is told of marked, and beside it what is in order.
package names

import (
	"slices"
	"unsafe"
)

type Object uint32
type shape struct{ recordID uint32 }

type Runtime struct{ jit *jitState }

type jitState struct {
	young    jitYoung
	table    []*shape // which a collection reads
	forgot   []*shape // which none does
	compared []*shape // nor this, with a reason
}

type jitYoung struct{}

type jitLearned struct {
	calls []call
	sites []site
	count int
	other other
}

type other struct{ o Object } // of which the rule does not know

type call struct {
	o  Object
	at int
}

type site struct {
	shape *shape
	mega  bool
}

type ObjectPool struct {
	Refs   [4]uint32
	Count  uint64
	Source unsafe.Pointer
}

type source struct{ o Object }

func (r *Runtime) collect()                        {}
func (l *jitLearned) took()                        {}
func (y *jitYoung) pool(*ObjectPool)               {}
func (s *jitState) fill(p *ObjectPool) *ObjectPool { return p }
func (s *jitState) filled(*ObjectPool)             {}
func siteAt(l *jitLearned) *site                   { return &l.sites[0] }
func live(l []call) []call                         { return l }
func addShape(p *site, s *shape)                   { p.shape = s }
func (r *Runtime) traceJITRoots()                  { _ = r.jit.table }

func (r *Runtime) learned(l *jitLearned, o Object, s *shape) {
	l.calls = append(l.calls, call{o: o}) // want
	l.calls[0].o = o                      // want
	l.sites[0] = site{shape: s}           // want
	l.calls[0].at, l.count = 1, 2
	l.sites[0].mega = true
	l.calls = slices.Delete(slices.Clone(l.calls), 0, 1)
	l.calls = live(l.calls)
	l.calls = nil
	r.collect()
	l.calls = append(l.calls, call{o: o})
	l.took()
}

func (r *Runtime) late(l *jitLearned, o Object) {
	l.took()
	r.collect()
	l.calls[0].o = o // want
}

func (r *Runtime) cases(l *jitLearned, o Object, n int) {
	switch n {
	case 0:
		l.took()
		l.calls[0].o = o
	case 1:
		l.calls[0].o = o // want
	case 2:
		if n == l.count {
			r.collect()
			return
		}
		l.took()
		l.calls[0].o = o
	}
}

func (r *Runtime) left(l *jitLearned, o Object, n int) {
	l.took()
	if n == 0 {
		r.leave()
		return
	}
	if n == 1 {
		return
	}
	l.calls[0].o = o // want
}

func (r *Runtime) leaves(l *jitLearned, o Object, n int) error {
	l.took()
	if n == 0 {
		return r.leave()
	}
	l.calls[0].o = o
	return nil
}

func (r *Runtime) leave() error { r.collect(); return nil }

func (r *Runtime) asked(l *jitLearned, s *shape) {
	addShape(siteAt(l), s)
	p := siteAt(l)
	r.collect()
	addShape(p, s) // want
}

func (r *Runtime) pools(p *ObjectPool, o Object) {
	p.Refs[0] = uint32(o) // want
	p.Refs[0], p.Count = 0, 1
	p.Source = unsafe.Pointer(&source{o: o}) // want
	p.Source = nil
	r.collect()
	p.Refs[1] = uint32(o)
	r.jit.young.pool(p)
}

func (r *Runtime) filling(p *ObjectPool, o Object) {
	if r.jit != nil {
		defer r.jit.filled(r.jit.fill(p))
	}
	for i := range p.Refs {
		r.collect()
		p.Refs[i] = uint32(o)
	}
}

func (r *Runtime) swept(l *jitLearned, o Object) { l.calls[0].o = o }

func (r *Runtime) twice(l *jitLearned, o Object) {
	l.took()
	l.calls[0].o = o
	l.took()
}

// key is a name's number beside its text.
type key struct {
	atom uint32
	text string
}

func (r *Runtime) keyNow(k *key) bool { return k.atom != 0 && k.text != "" }

func (r *Runtime) keyUnasked(k *key) uint32 { return k.atom }

func (r *Runtime) keyNever(k *key) string { return k.text }
