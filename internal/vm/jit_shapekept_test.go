//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

func init() {
	inLearned := func(f func(l *jitLearned) **shape) func(r *Runtime) **shape {
		return func(r *Runtime) **shape {
			if r.jit == nil {
				return nil
			}
			for _, cl := range sharedFieldsFuncs(r) {
				if l := r.jit.regLearned[r.jitRegKeyOf(cl)]; l != nil && l.jitLearned != nil {
					if s := f(l.jitLearned); s != nil {
						return s
					}
				}
			}
			return nil
		}
	}
	literal := inLearned(func(l *jitLearned) **shape {
		for i := range l.literals {
			if l.literals[i].root != nil {
				return &l.literals[i].root
			}
		}
		return nil
	})
	sharedFields = append(sharedFields,
		sharedField{name: "jitLiteral.root", in: literal},
		sharedField{name: "jitPoolSource.root", in: inLearned(func(l *jitLearned) **shape {
			for i := range l.literals {
				if p := l.literals[i].pool; p != nil && p.Source != nil {
					if src := (*jitPoolSource)(p.Source); src.root != nil {
						return &src.root
					}
				}
			}
			return nil
		})},
		sharedField{name: "jitDeepAdd.next", in: inLearned(func(l *jitLearned) **shape {
			for i := range l.poly {
				if len(l.poly[i].adds) != 0 {
					return &l.poly[i].adds[0].next
				}
			}
			return nil
		})},
		sharedField{name: "jitDeepSeen.next", in: inTemplates(func(cc *closureCode) **shape {
			for i := range cc.ic {
				if p := cc.ic[i].poly; p != nil && p.seen != nil && len(p.seen.deep) != 0 {
					return &p.seen.deep[0].next
				}
			}
			return nil
		})},
		sharedField{name: "jitCopyEntry.to", in: func(r *Runtime) **shape {
			if r.jit != nil && r.jit.copies != nil {
				for i := range r.jit.copies {
					if r.jit.copies[i].to != nil {
						return &r.jit.copies[i].to
					}
				}
			}
			return nil
		}},
		sharedField{name: "MegaEntry.Next", in: func(r *Runtime) **shape {
			if r.jit != nil && r.jit.mega != nil {
				for i := range r.jit.mega {
					if e := &r.jit.mega[i]; e.Shape != 0 && e.Next != 0 && e.Index&(abi.MegaCell|abi.MegaNear) == 0 {
						return (**shape)(unsafe.Pointer(&e.Next))
					}
				}
			}
			return nil
		}})
}
