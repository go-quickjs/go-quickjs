//go:build amd64 || arm64

package baseline

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/zone"
)

// The register cache: the frame slots a block holds in registers, each a
// number's word in a float register. A slot held is known to be a number;
// a dirty one's register holds a value the frame does not have yet;
// refZero says the slot's pointer word is known to be zero, so that its
// write-back need not clear it.

// cacheRegs are the float registers the cache holds slots in, XMM4 to
// XMM15 on amd64 and D4 to D15 on arm64: the native handlers' scratch is
// the first four, and every call of a handler or of Go comes after the
// cache's write-back.
var cacheRegs = [...]XReg{4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}

type centry struct {
	slot           uint16
	x              XReg
	dirty, refZero bool
	// canon says the register's NaN, if it holds one, is the canonical
	// one: a value loaded, an integer made a number, a sum with an
	// immediate. Its write-back makes no NaN canonical then.
	canon bool
}

type cache struct {
	e [len(cacheRegs)]centry
	n int
	// ver counts the changes of which slots the registers hold, and dver
	// those of their dirty and canonical marks too: an entry's loader
	// (cacheLoader) and a miss's descriptor (cacheDesc) are the last
	// asked for while they are unchanged.
	ver, dver uint32
	// ep says the context's CtxFV word holds the running template's
	// global sites' epochs' base (epochsAt): set where the block found it,
	// cleared with the entries, at every point past which the code may
	// have called out -- a handler, a call, Go -- and so another frame
	// may have set the word. An entry into a pc where it is held finds it
	// again (layEntry).
	ep bool
}

func (k *cache) reset() { k.n = 0; k.ver++; k.dver++; k.ep = false }

// blockEpochs reports whether the block at pc, shared code's, has a
// global site whose epoch its code checks (globalSlot): a loop of one
// block's prologue finds the epochs' base for them once.
func (c *Compiler) blockEpochs(pc int) bool {
	if !c.t.Shared {
		return false
	}
	for i := pc; i < len(c.t.Code); i++ {
		if i > pc && c.leader[i] {
			break
		}
		w := c.t.Code[i]
		if op := w.Op(); op == bytecode.RGetGlobal || op == bytecode.RSetGlobal {
			if C := int(w.C()); C < c.t.ICSites && C < c.t.Epochs {
				return true
			}
		}
	}
	return false
}

// find is the index of slot's entry, or -1.
func (k *cache) find(slot uint16) int {
	for i := range k.n {
		if k.e[i].slot == slot {
			return i
		}
	}
	return -1
}

// free is an XMM register no entry holds, or false where all are held.
func (k *cache) free() (XReg, bool) {
	for _, x := range cacheRegs {
		used := false
		for i := range k.n {
			if k.e[i].x == x {
				used = true
				break
			}
		}
		if !used {
			return x, true
		}
	}
	return 0, false
}

// drop forgets slot's entry, whose value the frame is given otherwise.
func (k *cache) drop(slot uint16) {
	if i := k.find(slot); i >= 0 {
		k.e[i] = k.e[k.n-1]
		k.n--
		k.ver++
		k.dver++
	}
}

// snapshot is a copy of the cache's entries, for code laid later.
func (c *Compiler) snapshot() []centry { return c.keep(c.cache.e[:c.cache.n]) }

// keep is a copy of s in the compile's pool of entries, which the next
// compile reuses.
func (c *Compiler) keep(s []centry) []centry {
	i := len(c.pool)
	c.pool = append(zone.Grow(&c.z, c.pool, len(s)), s...)
	return c.pool[i:len(c.pool):len(c.pool)]
}

// endBlock writes the dirty slots back and forgets every entry: at a
// block's end, before a handler or a call of Go.
func (c *Compiler) endBlock() {
	c.writeBack(c.cache.e[:c.cache.n])
	c.cache.reset()
}

// flush writes the dirty slots back and keeps the entries, clean, their
// registers still holding them: before a branch whose taken path keeps
// them (a loop's back edge).
func (c *Compiler) flush() {
	c.writeBack(c.cache.e[:c.cache.n])
	for i := range c.cache.n {
		c.cache.e[i].dirty = false
	}
	c.cache.dver++
}

// num is the register holding register r's number: held, or loaded and
// checked, a slot not a number going to miss.
func (c *Compiler) num(r uint16, miss Label) XReg {
	if i := c.cache.find(r); i >= 0 {
		return c.cache.e[i].x
	}
	x, ok := c.cache.free()
	if !ok {
		panic("baseline: no register free (room)")
	}
	c.loadNum(x, r, miss)
	c.maxX = max(c.maxX, x)
	c.cache.e[c.cache.n] = centry{slot: r, x: x, refZero: true, canon: true}
	c.cache.n++
	c.cache.ver++
	c.cache.dver++
	return x
}

// def is the XMM register register r's new number goes in, dirty: its
// entry's where held, a free one's where not.
func (c *Compiler) def(r uint16) XReg { return c.defCanon(r, false) }

// defCanon is def, its value's NaN, if any, the canonical one where canon.
func (c *Compiler) defCanon(r uint16, canon bool) XReg {
	if i := c.cache.find(r); i >= 0 {
		c.cache.e[i].dirty, c.cache.e[i].canon = true, canon
		c.cache.dver++
		return c.cache.e[i].x
	}
	x, ok := c.cache.free()
	if !ok {
		panic("baseline: no register free (room)")
	}
	c.maxX = max(c.maxX, x)
	c.cache.e[c.cache.n] = centry{slot: r, x: x, dirty: true, canon: canon}
	c.cache.n++
	c.cache.ver++
	c.cache.dver++
	return x
}

// canon reports whether register r is held with its NaN, if any, the
// canonical one.
func (c *Compiler) canon(r uint16) bool {
	i := c.cache.find(r)
	return i >= 0 && c.cache.e[i].canon
}

// room makes sure the cache has k registers free for the instruction
// about to be compiled, ending the block where it has not.
func (c *Compiler) room(k int) {
	if len(cacheRegs)-c.cache.n < k {
		c.endBlock()
	}
}

// barrierRoutine is the compile's one call of the barrier's store of
// RCX at [RAX], shared by every store of a pointer while the collector
// marks: on at R14 after it, the pinned registers put back, which the
// store keeps none of, and the XMM registers the cache holds numbers in,
// kept in the context meanwhile. It is laid last (layBarrier), once the
// compile knows which those are.
func (c *Compiler) barrierRoutine() Label {
	if c.barrier < 0 && !c.sharedRoutine(&c.barrier, rBarrier) {
		c.barrier = c.a.NewLabel()
	}
	return c.barrier
}

// cacheLoader is the loader of the cache's entries (loaderOf): the last
// found while the cache holds the same slots, as at a block's entries one
// after another.
func (c *Compiler) cacheLoader() Label {
	if m := &c.memoLoad; m.ok && m.ver == c.cache.ver {
		return m.l
	}
	l := c.loaderOf(c.cache.e[:c.cache.n])
	c.memoLoad.ver, c.memoLoad.l, c.memoLoad.ok = c.cache.ver, l, true
	return l
}

// cacheDesc is the write-back descriptor of the cache's entries (descOf):
// the last found while the cache and its marks are the same, as at the
// misses of a block's instructions one after another.
func (c *Compiler) cacheDesc() Label {
	if m := &c.memoDesc; m.ok && m.ver == c.cache.dver {
		return m.l
	}
	l := c.descOf(c.cache.e[:c.cache.n])
	c.memoDesc.ver, c.memoDesc.l, c.memoDesc.ok = c.cache.dver, l, true
	return l
}

// cacheMemo is a label found for the cache at its version ver.
type cacheMemo struct {
	ver uint32
	l   Label
	ok  bool
}
