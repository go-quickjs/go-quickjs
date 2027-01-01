//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"encoding/binary"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	weak "github.com/go-quickjs/go-quickjs/internal/weakref"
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
// A constant is taken for an address by its value, so a number that may be
// one, by its size, has to be told by the compiler (mir.NumberWord), and a
// word told once is a number in every code: an address equal to it is not
// looked at. A word of such a size that is neither told nor in the program,
// the heap or the codes' memory fails the check too, wherever the heap lies:
// where it lay over the number, Go's runtime would stop the process at it.
func init() {
	mir.NumberWord = func(w uint64) {
		// The others are never looked up, and keeping one allocates, which
		// TestJITCompileWork counts as the compiler's.
		if addressSized(uintptr(w)) {
			jitNumberWords.LoadOrStore(w, true)
		}
	}
	jit.CodePlaced = func(s *jit.SSACode, c *mir.Code) {
		at := weak.Make(s)
		jitConstants.Store(at, jitConstantsOf(c, runtime.GOARCH))
		runtime.AddCleanup(s, func(at weak.Pointer[jit.SSACode]) { jitConstants.Delete(at) }, at)
	}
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
				at := weak.Make(e)
				if _, seen := jitHeldSeen.LoadOrStore(at, true); seen {
					continue
				}
				runtime.AddCleanup(e, func(at weak.Pointer[jitRegEntry]) { jitHeldSeen.Delete(at) }, at)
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

// jitNumberWords are the constants the compiler told are numbers that may be
// an address by their size.
var jitNumberWords sync.Map

// jitHeldSeen are the codes the check has passed, by their entry's weak
// pointer, each until the entry is gone (a cleanup of the entry takes its
// key out), so that it holds the codes alive alone: a key kept for every
// code the package's tests compile would be marked by every collection
// after it.
var jitHeldSeen sync.Map

// jitConstants has the constants of each code placed, by its jit.SSACode's
// weak pointer, until the code is gone: a collection, which some tests force
// at every call, would look at those of every code of the run.
var jitConstants sync.Map

// jitConstant is a constant of a code, and where in its bytes it is.
type jitConstant struct {
	at int
	v  uint64
}

// addressSized reports whether v may be an address by its size: below 1<<32
// is no heap of Go's, and from 1<<47 on no program's.
func addressSized(v uintptr) bool { return v>>32 != 0 && v>>47 == 0 }

// near reports whether v is within d bytes of at.
func near(v, at, d uintptr) bool { return v-at+d < 2*d }

// heldSet is a set of heap objects, by their first address.
type heldSet map[uintptr]bool

// heapBase is the first address of the object of the heap p is in, or 0
// where p is in none: Go's runtime knows its arenas, wherever they lie, and
// nothing here bounds them -- the heap may start anywhere, and go on in
// another place. The runtime stops the process where p is in a page of the
// heap no longer in use: it is asked of no word the compiler told is a
// number.
func heapBase(p uintptr) uintptr {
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

// object adds o, an object of the engine's heap, by its address there, which
// amd64's code knows it by, and what it holds of Go's: a function's closure.
func (h heldSet) object(r *Runtime, o Object) {
	if o == 0 {
		return
	}
	h[objectAddress(r, o)] = true
	if fd := r.objFn(o); fd != nil {
		h.closure(fd.closure)
	}
}

func objectAddress(r *Runtime, o Object) uintptr { return r.heap.Base() + uintptr(o)<<3 }

// heldField is a field of a type, its structs' and arrays' own fields among
// them, that holds a pointer (kind Pointer), an Object (Uint32) or a Value
// (Uint64).
type heldField struct {
	off  uintptr
	kind reflect.Kind
}

// heldFields has a type's heldFields, a []heldField, from the first question:
// reflection finds them, and a Runtime has thousands of fields, looked
// through for most codes the package's tests compile.
var heldFields sync.Map

func heldFieldsOf(t reflect.Type) []heldField {
	if fs, ok := heldFields.Load(t); ok {
		return fs.([]heldField)
	}
	var fs []heldField
	var walk func(t reflect.Type, off uintptr)
	walk = func(t reflect.Type, off uintptr) {
		switch {
		case t == reflect.TypeFor[Object]():
			fs = append(fs, heldField{off, reflect.Uint32})
		case t == reflect.TypeFor[Value]():
			fs = append(fs, heldField{off, reflect.Uint64})
		case t.Kind() == reflect.Struct:
			for i := range t.NumField() {
				if t == reflect.TypeFor[runtimeTail]() && t.Field(i).Name == "scratch" {
					// scratchOf's cache holds nothing past its question.
					continue
				}
				walk(t.Field(i).Type, off+t.Field(i).Offset)
			}
		case t.Kind() == reflect.Array:
			for i := range t.Len() {
				walk(t.Elem(), off+uintptr(i)*t.Elem().Size())
			}
		case t.Kind() == reflect.Pointer, t.Kind() == reflect.UnsafePointer:
			fs = append(fs, heldField{off, reflect.Pointer})
		}
	}
	walk(t, 0)
	heldFields.Store(t, fs)
	return fs
}

// heldFieldsIn adds what the pointers among v's own fields point to, and r's
// objects. It loads each pointer atomically, since the fields of atomic types
// are among them, which other goroutines may write: a cleanup of the runtime's
// takes away what waits for its rest (idleState.rest). The others are written by
// the runtime's own goroutine alone, which is the one here.
func heldFieldsIn[T any](h heldSet, r *Runtime, v *T) {
	for _, f := range heldFieldsOf(reflect.TypeFor[T]()) {
		at := unsafe.Add(unsafe.Pointer(v), f.off)
		switch f.kind {
		case reflect.Uint32:
			h.object(r, *(*Object)(at))
		case reflect.Uint64:
			if x := *(*Value)(at); x.IsObject() {
				h.object(r, x.Object())
			}
		default:
			h.add(atomic.LoadPointer((*unsafe.Pointer)(at)))
		}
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
		h.heap((*regCode)(atomic.LoadPointer(&fn.VMCode)))
	}
	if k := e.keep; k != nil {
		for _, x := range k.shapes {
			h.add(unsafe.Pointer(x))
		}
		for _, x := range k.holders {
			h.object(r, x)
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
	code := uintptr(unsafe.Pointer(unsafe.SliceData(e.code.Text())))
	look := func(v uintptr, where string) {
		if !addressSized(v) {
			return
		}
		if _, number := jitNumberWords.Load(uint64(v)); number {
			return
		}
		b := heapBase(v)
		object := b == 0 && abi.UntagRef(uint64(v), uint64(r.heap.Base())) != 0
		if object {
			b = v // of the engine's heap
		}
		if h[b] {
			return
		}
		if b == 0 {
			if !near(v, uintptr(unsafe.Pointer(&jitNumberWords)), 1<<28) && !near(v, code, 1<<31) { // in the program, or in the codes' memory
				bad = append(bad, fmt.Sprintf("%s has %#x, no address and no number the compiler told (mir.NumberWord)", where, v))
			}
			return
		}
		if !more && re != nil {
			// The runtime's cells and caches and the realm's intrinsics,
			// asked for by few codes.
			more = true
			heldFieldsIn(h, r, r)
			heldFieldsIn(h, r, r.jit)
			heldFieldsIn(h, r, re)
			if h[b] {
				return
			}
		}
		what := ""
		if object {
			o := Object(abi.UntagRef(uint64(v), uint64(r.heap.Base())))
			what = ", of the engine's heap"
			if fd := r.objFn(o); fd != nil {
				what += fmt.Sprintf(", a function %+v", *fd)
			}
		}
		bad = append(bad, fmt.Sprintf("%s has %#x, of the object at %#x%s", where, v, b, what))
	}
	constants, ok := jitConstants.Load(weak.Make(e.code))
	if !ok {
		return []string{"constants the check was not told of"}
	}
	for _, x := range constants.([]jitConstant) {
		look(uintptr(x.v), fmt.Sprintf("the constant at %#x", x.at))
	}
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
				look(t[i].Link, "a function table's Link")
			}
		}
	}
	return bad
}

// jitConstantsOf is each constant of c, code for arch, that may be an
// address: on amd64 the words past its instructions (mir's movImm, cmpWord);
// on arm64 what a MOVZ and the MOVKs of its register after it make, between
// which a long code may have a pool of branches, a B over it. Among the
// instructions lie the call markers, no addresses, and the addresses of
// calls' descriptions before some of them (mir.Code's Data). An exit's
// description, which amd64 names in an instruction, is of the code's own
// exits (mir's exitThen).
func jitConstantsOf(c *mir.Code, arch string) (out []jitConstant) {
	add := func(at int, v uint64) {
		if addressSized(uintptr(v)) {
			out = append(out, jitConstant{at, v})
		}
	}
	text, data := c.Bytes, map[int]bool{}
	for _, at := range c.Data() {
		data[at] = true
	}
	word := func(at int) uint64 { return binary.LittleEndian.Uint64(text[at:]) }
	for at := range data {
		if data[at+abi.CallLinkSize] && abi.CallMarkerHasLink(word(at+abi.CallLinkSize)) {
			add(at, word(at))
		}
	}
	if arch == "amd64" {
		for at := (c.Text + 7) &^ 7; at+8 <= len(text); at += 8 {
			add(at, word(at))
		}
		return out
	}
	for i := 0; i+4 <= len(text); i += 4 {
		if data[i] {
			i += 4
			continue
		}
		w := binary.LittleEndian.Uint32(text[i:])
		if w&0xFF800000 != 0xD2800000 {
			continue
		}
		v := uint64(w>>5&0xFFFF) << (w >> 21 & 3 * 16)
		for j := i + 4; j+4 <= len(text) && !data[j]; j += 4 {
			k := binary.LittleEndian.Uint32(text[j:])
			if over := j + int(k&0xFFFFFF)*4; k&0xFF000000 == 0x14000000 && over > j && over+4 <= len(text) {
				j = over
				k = binary.LittleEndian.Uint32(text[j:])
			}
			if k&0xFF800000 != 0xF2800000 || k&31 != w&31 {
				break
			}
			v |= uint64(k>>5&0xFFFF) << (k >> 21 & 3 * 16)
		}
		add(i, v)
	}
	return out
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

// TestHeldCheckAsksOfEveryObject holds that the check finds the object of a
// constant wherever it lies in the heap: of objects of many sizes, to 8 MB,
// each passes where the code's keep holds it, by its first address and by
// its last word's, and is reported by its object where nothing does. A word
// of an address's size in none of the heap is reported as no address.
func TestHeldCheckAsksOfEveryObject(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	r, _, _ := heldFnsWarm(t, heldFnsCases[0])
	e := r.jit.regCache[r.jitRegKeyOf(jitGlobalClosure(r, "use"))]
	if e == nil || e.code == nil {
		t.Fatal("use has no code")
	}
	at := weak.Make(e.code)
	was, _ := jitConstants.Load(at)
	tables := e.keep.tables
	defer func() { jitConstants.Store(at, was); e.keep.tables = tables }()
	for _, n := range []int{1, 2, 5, 40, 300, 5000, 1 << 18} {
		table := make([]abi.TableEntry, n)
		first := uintptr(unsafe.Pointer(&table[0]))
		for _, v := range []uintptr{first, uintptr(unsafe.Pointer(&table[n-1].Link))} {
			jitConstants.Store(at, []jitConstant{{8, uint64(v)}})
			e.keep.tables = [][]abi.TableEntry{table}
			if bad := jitUnheld(r, e); len(bad) != 0 {
				t.Errorf("%#x, in a table of %d the code's keep holds, is reported: %v", v, n, bad)
			}
			e.keep.tables = nil
			want := fmt.Sprintf("the constant at 0x8 has %#x, of the object at %#x", v, first)
			if bad := jitUnheld(r, e); !slices.Equal(bad, []string{want}) {
				t.Errorf("%#x, in a table of %d nothing holds, is reported as %q, want %q", v, n, bad, want)
			}
		}
		runtime.KeepAlive(table)
	}
	// In no object, and no number any code of the run has: the compiler
	// tells of numbers for the whole process (jitNumberWords), those of
	// other tests' codes too, compiled beside this one, so a round word may
	// be told at any moment. This one is in no script.
	none := uintptr(0x2B5D_93D1_6A2F)
	for heapBase(none) != 0 || near(none, uintptr(unsafe.Pointer(&jitNumberWords)), 1<<30) || near(none, uintptr(unsafe.Pointer(unsafe.SliceData(e.code.Text()))), 1<<32) {
		none += 1 << 36
	}
	jitConstants.Store(at, []jitConstant{{8, uint64(none)}})
	if bad := jitUnheld(r, e); len(bad) != 1 || !strings.Contains(bad[0], "no address and no number") {
		t.Errorf("%#x, in none of the heap, is reported as %q", none, bad)
	}
}

// TestHeldCheckReadsConstants holds what the check reads of amd64's code: the
// words past its instructions, and the address before a linked call marker;
// no marker, and nothing in the instructions that reads as a load of one or
// as a constant.
func TestHeldCheckReadsConstants(t *testing.T) {
	t.Parallel()
	word := binary.LittleEndian.AppendUint64
	text := []byte{0x48, 0x8B, 0x0D, 0x11, 0, 0, 0, 0xE9} // mov rcx, [the marker at 24]; jmp
	text = append(text, 0x48, 0xB8, 0x48, 0xBF, 0x35, 0x81, 0x3C, 0x02)
	text = word(text, 0xC002605040)
	text = word(text, abi.CallMarker(1, 4|abi.CallMarkerLinked))
	text = word(text, 0xC3)
	text = word(text, abi.CallMarker(1, 4))
	text = append(text, 0xC3) // and seven bytes to the constants
	n := len(text)
	text = append(text, make([]byte, 7)...)
	text = word(word(word(text, 0x40), 0xC002605080), math.Float64bits(1.5))
	c := &mir.Code{Bytes: text, Text: n, Calls: []*abi.CallState{{Cont: 32, Lazy: 48}}}
	if got, want := jitConstantsOf(c, "amd64"), []jitConstant{{16, 0xC002605040}, {64, 0xC002605080}}; !slices.Equal(got, want) {
		t.Errorf("read %#x, want %#x", got, want)
	}
}

// TestHeldCheckReadsMoves holds what the check reads of arm64's code: what a
// MOVZ and its MOVKs make, those past a pool of branches between them too,
// and nothing of a call marker that reads as a MOVZ.
func TestHeldCheckReadsMoves(t *testing.T) {
	t.Parallel()
	const movz, movk, b, ret = 0xD2800000, 0xF2800000, 0x14000000, 0xD65F03C0
	var text []byte
	for _, w := range []uint32{
		movz | 0x5040<<5 | 1, movk | 1<<21 | 0x0260<<5 | 1, movk | 2<<21 | 0xC0<<5 | 1, // x1 = 0xC002605040
		movz | 0x5080<<5 | 2, b | 3, b | 9, b | 9, movk | 1<<21 | 0x0260<<5 | 2, b | 2, b | 9, movk | 2<<21 | 0xC0<<5 | 2, // x2 = 0xC002605080, two pools in it
		movz | 2<<21 | 0x6680<<5 | 3, b | 2, b | 9, movk | 3<<21 | 0x40C9<<5 | 3, // x3 = 13005.0
		ret,
	} {
		text = binary.LittleEndian.AppendUint32(text, w)
	}
	text = binary.LittleEndian.AppendUint64(text, abi.CallMarker(movz|2<<21|0xC0<<5|4, 7))
	c := &mir.Code{Bytes: text, Text: len(text), Calls: []*abi.CallState{{Cont: uint32(len(text))}}}
	if got, want := jitConstantsOf(c, "arm64"), []jitConstant{{0, 0xC002605040}, {12, 0xC002605080}}; !slices.Equal(got, want) {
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
	constants, _ := jitConstants.Load(weak.Make(e.code))
	for _, x := range constants.([]jitConstant) {
		if _, ok := jitNumberWords.Load(x.v); ok {
			told++
		}
	}
	if told == 0 {
		t.Error("f's code has no constant the compiler told is a number")
	}
}

// TestHeldCheckTakesNumbersOfAddressSize: constants of a program whose bits may
// be an address by their size are numbers to the check: a double below 2^-1022,
// folded or written, by itself and as a value's word, and eight bytes of a
// string that a comparison has, the last of them zeros. The check runs as the
// program ends.
func TestHeldCheckTakesNumbersOfAddressSize(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, c := range []struct {
		name, body, want string
		word             uint64
	}{
		{"folded", `var k = 4294967297, s; for (var i = 0; i < n; i++) { s = k * 5e-324; s += o.x } return s`, "2.1219957915e-314", 0x100000001},
		{"written", `var s = 0; for (var i = 0; i < n; i++) s = o.x + 2.1219957924e-314; return s`, "2.1219957924e-314", 0x100000003},
		{"stored", `for (var i = 0; i < n; i++) o.y = 2.121995793e-314; return o.y`, "2.121995793e-314", 0x100000004},
		{"compared", `var k = 0; for (var i = 0; i < n; i++) if (o.z === 2.1219957934e-314) k++; return k`, "0", 0x100000005},
		{"a string's bytes", `var k = 0; for (var i = 0; i < n; i++) if (o.z === "abcdef\0\0") k++; return k`, "200", 0x666564636261},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			v, err := r.Run(compileForTest(t, "function use(o, n) { "+c.body+" } var z = 'abcdef' + String.fromCharCode(0, 0); for (var j = 0; j < 40; j++) var a = use({ x: 0, y: 0, z: z }, 200); String(a)"))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != c.want {
				t.Errorf("%s, want %s", got, c.want)
			}
			e := r.jit.regCache[r.jitRegKeyOf(jitGlobalClosure(r, "use"))]
			if e == nil || e.code == nil {
				countSkipf(t, "use has no code")
			}
			constants, _ := jitConstants.Load(weak.Make(e.code))
			if !slices.ContainsFunc(constants.([]jitConstant), func(x jitConstant) bool { return x.v == c.word }) {
				countErrorf(t, "use's code has no constant %#x: the test shows nothing", c.word)
			}
		})
	}
}
