//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"encoding/binary"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
)

//go:linkname runtimeFindObject runtime.findObject
func runtimeFindObject(p, refBase, refOff uintptr) (base uintptr, span unsafe.Pointer, index uintptr)

// Every code of a cache is checked, once, as the runtime's turn ends, to
// hold what it has the address of (internal/jit/README.md, "What code
// holds"): each heap address in the code's constants, and in the
// descriptions of its exits and calls, is of an object something named below
// holds for as long as the code may run -- its keep's lists, the code's own
// lists, or its realm and its runtime, which a run of it has. An address
// nothing holds may be another object's by the time the code compares a value
// with it. Code installed and closed within one turn is not seen.
//
// Two are left out by name. What Go's calls of a site learned (JITInSeen)
// may name a function that is gone: a match there has Go make the call and
// learn nothing. And the code's own function (jitFeedback's holdFns) is held
// by the frame that runs it.
//
// A constant is taken for an address by its value, so a number that looks
// like one has to be told by the compiler (mir.NumberWord), and a word told
// once is a number in every code: an address equal to it is not looked at.
func init() {
	mir.NumberWord = func(w uint64) { jitNumberWords.LoadOrStore(w, true) }
	stack := jitBridgeStackCheck
	jitBridgeStackCheck = func(r *Runtime, returned bool) {
		stack(r, returned)
		if !returned || r.jit == nil {
			return
		}
		for _, e := range r.jit.regCache {
			for _, e := range append([]*jitRegEntry{e}, e.loopCodes()...) {
				if e.code == nil || e.key.gone() { // which nothing runs any more
					continue
				}
				if _, seen := jitHeldSeen.LoadOrStore(weak.Make(e), true); seen {
					continue
				}
				if bad := jitUnheld(r, e); len(bad) != 0 {
					name := "a function"
					if fn := e.key.Value(); fn != nil {
						name = fn.Name
					}
					panic(fmt.Sprintf("vm: the code of %q has addresses nothing holds for it: %s", name, strings.Join(bad, "; ")))
				}
			}
		}
	}
}

// jitNumberWords are the constants the compiler told are numbers.
var jitNumberWords sync.Map

// jitHeldSeen are the codes the check has passed.
var jitHeldSeen sync.Map

// heapPage is the 64 GB of addresses the heap's arenas start in: the
// addresses the check looks for.
var heapPage = uint64(uintptr(unsafe.Pointer(new([64]*int)))) >> 36

// heldSet is a set of heap objects, by their first address.
type heldSet map[uintptr]bool

func heapBase(p uintptr) uintptr {
	if uint64(p)>>36 != heapPage {
		return 0
	}
	base, _, _ := runtimeFindObject(p, 0, 0)
	return base
}

func (h heldSet) add(p unsafe.Pointer) {
	if b := heapBase(uintptr(p)); b != 0 {
		h[b] = true
	}
}

// function adds fn and its register code, which fn holds from the first call
// of it anywhere for as long as it lives (firstReg) and whose address is what
// code knows fn by (jitCodeWord).
func (h heldSet) function(fn *bytecode.Function) {
	h.add(unsafe.Pointer(fn))
	h.add(atomic.LoadPointer(&fn.VMCode))
}

func (h heldSet) closure(cl *closure) {
	if cl == nil {
		return
	}
	h.add(unsafe.Pointer(cl))
	h.function(cl.fn)
	h.add(unsafe.Pointer(cl.realm))
	h.add(unsafe.Pointer(unsafe.SliceData(cl.upvalues)))
	if cl.closureCode != nil {
		h.add(unsafe.Pointer(cl.closureCode))
		h.add(unsafe.Pointer(cl.env))
		h.heap(cl.reg)
		if t := cl.regTyped; t != nil && t.typedExt().twin != cl {
			// Linked: its typed code's closure (asmTwin).
			h.closure(t.typedExt().twin)
		}
	}
}

// heap adds the cell of the heap typed code c reads.
func (h heldSet) heap(c *regCode) {
	if c != nil && c.typed {
		h.add(unsafe.Pointer(c.typedExt().heap))
	}
}

func (h heldSet) object(o *Object) {
	if o == nil {
		return
	}
	h.add(unsafe.Pointer(o))
	if fd := o.fn(); fd != nil {
		h.closure(fd.closure)
	}
}

// fields adds what the pointers among v's own fields point to.
func (h heldSet) fields(v reflect.Value) {
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			h.fields(v.Field(i))
		}
	case reflect.Array:
		for i := range v.Len() {
			h.fields(v.Index(i))
		}
	case reflect.Pointer, reflect.UnsafePointer:
		h.add(v.UnsafePointer())
	}
}

// jitUnheld is what e's code has the address of that nothing holds for it.
func jitUnheld(r *Runtime, e *jitRegEntry) (bad []string) {
	h := heldSet{}
	h.add(unsafe.Pointer(r))
	re := e.key.realm.Value()
	h.add(unsafe.Pointer(re))
	if fn := e.key.Value(); fn != nil {
		h.function(fn)
		h.heap((*regCode)(fn.VMCode))
	}
	if k := e.keep; k != nil {
		for _, x := range k.shapes {
			h.add(unsafe.Pointer(x))
		}
		for _, x := range k.holders {
			h.object(x)
		}
		for _, x := range k.cells {
			h.add(unsafe.Pointer(x))
		}
		for _, x := range k.chainCells {
			h.add(unsafe.Pointer(x))
		}
		for _, x := range k.links {
			h.add(unsafe.Pointer(x))
		}
		for _, x := range slices.Concat(k.inlined, k.made, k.linked) {
			h.closure(x)
		}
		for _, x := range k.pools {
			h.add(unsafe.Pointer(x))
		}
		for _, x := range k.tables {
			h.add(unsafe.Pointer(unsafe.SliceData(x)))
		}
		for _, x := range k.fns {
			h.function(x)
		}
	}
	for _, x := range e.code.Bindings() {
		h.add(x)
	}
	h.add(unsafe.Pointer(e.code.Broken()))
	for _, x := range e.code.GoCallStates() {
		h.add(unsafe.Pointer(x))
	}
	for _, x := range e.code.CallStates() {
		h.add(unsafe.Pointer(x))
	}
	exits := reflect.ValueOf(e.code).Elem().FieldByName("exits")
	for i := range exits.Len() {
		h.add(exits.Index(i).UnsafePointer())
	}
	more := false
	look := func(v uintptr, where string) {
		if uint64(v)>>36 != heapPage {
			return
		}
		// Asked first: Go's runtime stops the process at a word that names
		// a page of the heap no longer in use, as a number's may.
		if _, number := jitNumberWords.Load(uint64(v)); number {
			return
		}
		b := heapBase(v)
		if b == 0 || h[b] { // of no object, or of one held
			return
		}
		if !more && re != nil {
			// The runtime's cells, strings, caches and symbols, and the
			// realm's intrinsics and its modules' environments, asked for
			// by few codes.
			more = true
			h.fields(reflect.ValueOf(r).Elem())
			h.fields(reflect.ValueOf(r.jit).Elem())
			h.fields(reflect.ValueOf(re).Elem())
			for _, m := range re.modules {
				h.add(unsafe.Pointer(m.env))
			}
			for i := range r.atoms.entries {
				h.add(unsafe.Pointer(r.atoms.entries[i].sym))
			}
			if h[b] {
				return
			}
		}
		bad = append(bad, fmt.Sprintf("%s has %#x, of the object at %#x", where, v, b))
	}
	jitCodeAddresses(e.code.Text(), look)
	for _, x := range e.code.GoCallStates() {
		look(x.Inline, "a call of Go's Inline")
		look(x.Leaf, "a call of Go's Leaf")
		look(x.Give, "a call of Go's Give")
	}
	for _, x := range e.code.CallStates() {
		for _, f := range x.Callees {
			look(f, "a call's Callees")
		}
	}
	if f := e.code.Frame(); f != nil {
		for i := range f.Inlines {
			look(uintptr(f.Inlines[i].Closure), "an inlined frame's Closure")
			look(uintptr(f.Inlines[i].Callee), "an inlined frame's Callee")
		}
	}
	if e.keep != nil {
		for _, t := range e.keep.tables {
			for i := range t {
				look(t[i].Callee, "a function table's Callee")
				look(t[i].Closure, "a function table's Closure")
				look(t[i].Upvalues, "a function table's Upvalues")
				look(t[i].Link, "a function table's Link")
			}
		}
	}
	return bad
}

// jitCodeAddresses has look see each constant of text, an SSA code's
// bytes, that may be an address: on amd64 movabs's, and the code's own
// constants, past its instructions at multiples of eight bytes, where a
// load or a compare names one by its distance; on arm64 what a MOVZ and
// the MOVKs of its register after it make. Not what is in the last 63
// bytes, which may be past the code: it is placed at multiples of 64, and
// what other code left there stays. On amd64 the bytes are not decoded: any
// that read as a movabs are taken for one and its eight bytes of immediate
// are stepped over, which may themselves read as another's start; bytes of
// another instruction that read as a movabs so hide what starts in the
// eight after them.
func jitCodeAddresses(text []byte, look func(v uintptr, where string)) {
	end := len(text) - 63
	if runtime.GOARCH == "arm64" {
		for i := 0; i < end; i += 4 {
			w := binary.LittleEndian.Uint32(text[i:])
			if w&0xFF800000 != 0xD2800000 {
				continue
			}
			v := uint64(w>>5&0xFFFF) << (w >> 21 & 3 * 16)
			for j := i + 4; j+4 <= len(text); j += 4 {
				k := binary.LittleEndian.Uint32(text[j:])
				if k&0xFF800000 != 0xF2800000 || k&31 != w&31 {
					break
				}
				v |= uint64(k>>5&0xFFFF) << (k >> 21 & 3 * 16)
			}
			look(uintptr(v), fmt.Sprintf("the instruction at %#x", i))
		}
		return
	}
	word := func(at int) uintptr { return uintptr(binary.LittleEndian.Uint64(text[at:])) }
	for i := 0; i < end; i++ {
		if text[i]&0xF8 != 0x48 {
			continue // no REX.W
		}
		switch op := text[i+1]; {
		case op&0xF8 == 0xB8:
			look(word(i+2), fmt.Sprintf("the movabs at %#x", i))
			i += 9
		case (op == 0x8B || op == 0x3B) && text[i+2]&0xC7 == 5:
			at := i + 7 + int(int32(binary.LittleEndian.Uint32(text[i+3:])))
			if at > i && at&7 == 0 && at+8 <= len(text) {
				look(word(at), fmt.Sprintf("the constant at %#x", at))
			}
		}
	}
}

// TestHeldCheckFindsFunctions holds the check to its word: use's code, whose
// native call, loop's step or call of next compares a function's address,
// passes with the functions its keep holds (jitFeedback's fns), and is found
// without them.
func TestHeldCheckFindsFunctions(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range heldFnsCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r, _, _ := heldFnsWarm(t, c)
			e := r.jit.regCache[r.jitRegKeyOf(jitGlobalClosure(r, "use"))]
			if e == nil || e.code == nil {
				t.Fatal("use has no code")
			}
			if bad := jitUnheld(r, e); len(bad) != 0 {
				t.Errorf("use's code has addresses nothing holds: %v", bad)
			}
			fns := e.keep.fns
			e.keep.fns = nil
			bad := jitUnheld(r, e)
			e.keep.fns = fns
			if len(bad) == 0 {
				t.Error("the check passes use's code with the function it compares held by nothing")
			}
		})
	}
}

// TestHeldCheckReadsConstants holds what the check reads of a code's bytes:
// a movabs's immediate and no word that starts inside it, and a constant a
// load names by its distance.
func TestHeldCheckReadsConstants(t *testing.T) {
	t.Parallel()
	if runtime.GOARCH != "amd64" {
		t.Skip("amd64's bytes")
	}
	text := []byte{
		0x48, 0xB8, 0x48, 0xBF, 0x35, 0x81, 0x3C, 0x02, 0, 0, // movabs rax, 0x23c8135bf48
		0xE9, 0xB1, 0x37, 0, 0, // jmp
		0x48, 0x8B, 0x0D, 0x0A, 0, 0, 0, // mov rcx, [rip+10]
		0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90,
		0x40, 0x50, 0x60, 0x02, 0xC0, 0, 0, 0, // the constant at 32
	}
	text = append(text, make([]byte, 63)...)
	var got []uintptr
	jitCodeAddresses(text, func(v uintptr, _ string) { got = append(got, v) })
	if want := []uintptr{0x23C8135BF48, 0xC002605040}; !slices.Equal(got, want) {
		t.Errorf("read %#x, want %#x", got, want)
	}
}

// TestHeldCheckKnowsNumbers holds that the compiler tells the check a word
// of two offsets, which with the first of them over 0xc0 looks like the
// address of an object on the hosts whose heap starts at 0xc000000000.
func TestHeldCheckKnowsNumbers(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	if _, err := r.Run(compileForTest(t, `function f(n) { var s = ""; for (var i = 0; i < n; i++) s = "a" + (i * 1.5); return s }
		for (var k = 0; k < 40; k++) f(300)`)); err != nil {
		t.Fatal(err)
	}
	e := r.jit.regCache[r.jitRegKeyOf(jitGlobalClosure(r, "f"))]
	if e == nil || e.code == nil {
		t.Fatal("f has no code")
	}
	told := 0
	jitCodeAddresses(e.code.Text(), func(v uintptr, _ string) {
		if _, ok := jitNumberWords.Load(uint64(v)); ok {
			told++
		}
	})
	if told == 0 {
		t.Error("f's code has no constant the compiler told is a number")
	}
}
