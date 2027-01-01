//go:build amd64 || arm64

package baseline

import (
	"math/bits"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/zone"
)

// The register cache: the frame slots a block holds in registers, each a
// number's word in a float register. A slot held is known to be a number;
// a dirty one's register holds a value the frame does not have yet.

// cacheRegs are the float registers the cache holds slots in, XMM4 to
// XMM15 on amd64 and D4 to D15 on arm64: the native handlers' scratch is
// the first four, and every call of a handler or of Go comes after the
// cache's write-back.
var cacheRegs = [...]XReg{4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}

type centry struct {
	slot  uint16
	x     XReg
	dirty bool
	// canon says the register's NaN, if it holds one, is the canonical
	// one: a value loaded, an integer made a number, a sum with an
	// immediate. Its write-back makes no NaN canonical then.
	canon bool
}

type cache struct {
	_ [0]func()
	e [len(cacheRegs)]centry
	n int
	// used has bit (x - cacheRegs[0]) set for each register currently held
	// in e[:n], so free() finds the lowest unused cache register in O(1).
	// dirty has the same bit set for each dirty entry in e[:n].
	used  uint16
	dirty uint16
	// loadN is how many prefix entries in e[:n] have their loader label
	// cached in Compiler.loadPrefix.
	loadN uint8
	// ver counts the changes of which slots the registers hold, and dver
	// those of which slots are dirty: an entry's loader (cacheLoader) and
	// a miss's descriptor (cacheSpill) are the last asked for while they
	// are unchanged.
	ver, dver uint32
	// ep says the context's CtxFV word holds the running template's
	// global sites' epochs' base (epochsHold): set where a block's global
	// site has another after it in the block, cleared with the entries,
	// at every point past which the code may have called out -- a
	// handler, a call, Go -- and so another frame may have set the word,
	// and past the block's last global site (epLast), whose instructions
	// after it then need no entry that finds the base again. An entry
	// into a pc where it is held finds it again (layEntry, by the
	// compile's epochsRoutine). epLoop says a loop of one block's
	// prologue found it, which its back edge keeps: held to the block's
	// end.
	ep     bool
	epLoop bool
	epLast int32
	// dw holds the packed 3-word write-back descriptor (slot+1 in each 16-bit
	// lane) incrementally while dirty != 0 so spillForDirty needs no loop.
	dw [3]uint64
}

func (k *cache) reset() {
	if k.dirty != 0 {
		k.dirty = 0
		k.dw = [3]uint64{}
	}
	k.n = 0
	k.used = 0
	k.loadN = 0
	k.ver++
	k.dver++
	k.ep = false
	k.epLoop = false
	k.epLast = -1
}

// lastGlobalInBlock is the pc of the last global site with an epoch and
// an entry (globalSlot's) in pc's block from pc on, up to the block's next
// leader or call, return or throw; pc itself where there is none past it.
// A scan answers the global sites after pc in the stretch it covered as
// well (Compiler's globals), so that a block of many global sites, each
// past a handler's instruction that let go of the epochs, is scanned
// once, not once from each.
func (c *Compiler) lastGlobalInBlock(pc int) int {
	if g := &c.globals; int32(pc) >= g.from && int32(pc) < g.end {
		return max(int(g.last), pc)
	}
	last := pc
	code := c.t.Code
	i := pc + 1
scan:
	for ; i < len(code); i++ {
		if c.leader[i] {
			break
		}
		w := code[i]
		switch w.Op() {
		case bytecode.RGetGlobal, bytecode.RSetGlobal:
			if C := int(w.C()); C < c.t.ICSites && C < c.t.Epochs {
				last = i
			}
		case bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT, bytecode.RNewW,
			bytecode.RRet, bytecode.RRetUndef, bytecode.RThrow:
			break scan
		}
	}
	c.globals.from, c.globals.end, c.globals.last = int32(pc), int32(i), int32(last)
	return last
}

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
	m := ^k.used & ((1 << len(cacheRegs)) - 1)
	if m == 0 {
		return 0, false
	}
	return cacheRegs[bits.TrailingZeros16(m)], true
}

// drop forgets slot's entry, whose value the frame is given otherwise.
func (k *cache) drop(slot uint16) {
	if i := k.find(slot); i >= 0 {
		bit := uint16(1) << (k.e[i].x - cacheRegs[0])
		k.used &^= bit
		if k.e[i].dirty {
			idx := uint(k.e[i].x - cacheRegs[0])
			k.dirty &^= bit
			k.dw[idx>>2] &^= uint64(0xFFFF) << ((idx & 3) * 16)
			k.dver++
		}
		k.e[i] = k.e[k.n-1]
		k.n--
		if uint8(i) < k.loadN {
			k.loadN = uint8(i)
		}
		if int(k.loadN) > k.n {
			k.loadN = uint8(k.n)
		}
		k.ver++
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
	if c.cache.dirty != 0 {
		c.writeBack(c.cache.e[:c.cache.n])
	}
	c.cache.reset()
}

// flush writes the dirty slots back and keeps the entries, clean, their
// registers still holding them: before a branch whose taken path keeps
// them (a loop's back edge).
func (c *Compiler) flush() {
	if c.cache.dirty != 0 {
		c.writeBack(c.cache.e[:c.cache.n])
		for i := range c.cache.n {
			c.cache.e[i].dirty = false
		}
		c.cache.dirty = 0
		c.cache.dw = [3]uint64{}
		c.cache.dver++
	}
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
	c.cache.e[c.cache.n] = centry{slot: r, x: x, canon: true}
	c.cache.used |= 1 << (x - cacheRegs[0])
	c.cache.n++
	c.cache.ver++
	return x
}

// def is the XMM register register r's new number goes in, dirty: its
// entry's where held, a free one's where not.
func (c *Compiler) def(r uint16) XReg { return c.defCanon(r, false) }

// defCanon is def, its value's NaN, if any, the canonical one where canon.
func (c *Compiler) defCanon(r uint16, canon bool) XReg {
	if i := c.cache.find(r); i >= 0 {
		if !c.cache.e[i].dirty {
			idx := uint(c.cache.e[i].x - cacheRegs[0])
			c.cache.e[i].dirty = true
			c.cache.dirty |= 1 << idx
			c.cache.dw[idx>>2] |= uint64(r+1) << ((idx & 3) * 16)
			c.cache.dver++
		}
		c.cache.e[i].canon = canon
		return c.cache.e[i].x
	}
	x, ok := c.cache.free()
	if !ok {
		panic("baseline: no register free (room)")
	}
	c.maxX = max(c.maxX, x)
	idx := uint(x - cacheRegs[0])
	bit := uint16(1) << idx
	c.cache.e[c.cache.n] = centry{slot: r, x: x, dirty: true, canon: canon}
	c.cache.used |= bit
	c.cache.dirty |= bit
	c.cache.dw[idx>>2] |= uint64(r+1) << ((idx & 3) * 16)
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

// objBarrierRoutine is the compile's shared StickyImmix object/cell write
// barrier (owner ptr in RSI/x3, return in R14/lnk), called after storing a
// heap-ref Value. Laid last (layBarrier) once maxX is known.
func (c *Compiler) objBarrierRoutine() Label {
	if c.objBarrier < 0 && !c.sharedRoutine(&c.objBarrier, rObjBarrier) {
		c.objBarrier = c.a.NewLabel()
	}
	return c.objBarrier
}

// propBarrierRoutine is the compile's shared StickyImmix property write
// barrier (owner ptr in RSI/x3, slot ptr in RAX/x0, return in R14/lnk),
// handling both inline and carded out-of-line PropStores. Laid last
// (layBarrier) once maxX is known.
func (c *Compiler) propBarrierRoutine() Label {
	if c.propBarrier < 0 && !c.sharedRoutine(&c.propBarrier, rPropBarrier) {
		c.propBarrier = c.a.NewLabel()
	}
	return c.propBarrier
}

// elemBarrierRoutine is the compile's shared StickyImmix dense-array
// element write barrier (array ptr in RSI/x3, slot ptr in RAX/x0, return in
// R14/lnk), handling both uncarded and carded ValueArrays. Laid last
// (layBarrier) once maxX is known.
func (c *Compiler) elemBarrierRoutine() Label {
	if c.elemBarrier < 0 && !c.sharedRoutine(&c.elemBarrier, rElemBarrier) {
		c.elemBarrier = c.a.NewLabel()
	}
	return c.elemBarrier
}

// cacheLoader is the loader of the cache's entries (loaderStep's): the last
// found while the cache holds the same slots, as at a block's entries one
// after another.
func (c *Compiler) cacheLoader() Label {
	if m := &c.memoLoad; m.ok && m.ver == c.cache.ver {
		return m.l
	}
	k := &c.cache
	n := k.n
	if n == 0 {
		l := c.loadDoneRoutine()
		c.memoLoad.ver, c.memoLoad.l, c.memoLoad.ok = k.ver, l, true
		return l
	}
	var parent Label
	if k.loadN == 0 {
		parent = c.loadDoneRoutine()
	} else {
		parent = c.loadPrefix[k.loadN-1]
	}
	for i := int(k.loadN); i < n; i++ {
		e := k.e[i]
		parent = c.loaderStep(parent, e.x, e.slot)
		c.loadPrefix[i] = parent
	}
	k.loadN = uint8(n)
	c.memoLoad.ver, c.memoLoad.l, c.memoLoad.ok = k.ver, parent, true
	return parent
}

// cacheSpill is the misses' way into their handlers for the cache's dirty
// entries (spillForDirty): the clean spill routine when no entry is dirty,
// else memoized while the dirty entries are unchanged.
func (c *Compiler) cacheSpill() Label {
	if c.cache.dirty == 0 {
		if l := c.spill[0]; l >= 0 {
			return l
		}
		return c.spillRoutine(false)
	}
	if m := &c.memoDesc; m.ok && m.ver == c.cache.dver {
		return m.l
	}
	l := c.spillForDirty()
	c.memoDesc.ver, c.memoDesc.l, c.memoDesc.ok = c.cache.dver, l, true
	return l
}

// cacheMemo is a label found for the cache at its version ver.
type cacheMemo struct {
	ver uint32
	l   Label
	ok  bool
}
