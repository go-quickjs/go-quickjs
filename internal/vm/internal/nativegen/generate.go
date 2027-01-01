package nativegen

import (
	"bytes"
	"fmt"
	"go/build/constraint"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// File is a file the generator writes in internal/vm.
type File struct {
	Name string
	Data []byte
}

// megaEntryOps are the operations whose megamorphic step (megaRead,
// megaWrite) plain's block exports, in its table after the operations', for
// baseline code's misses (jit/baseline's megaMiss): get_prop,
// get_method_w and set_prop.
var megaEntryOps = [3]bytecode.ROp{bytecode.RGetProp, bytecode.RGetMethodW, bytecode.RSetProp}

// block is an emitter's code for a variant: its bytes, where its exits
// and each handler start, and the operations in the code's order.
type block struct {
	code          []byte
	exit, exitRet int
	at            map[bytecode.ROp]int
	order         []bytecode.ROp
	// resume is the baseline tier's resume stub's offset, in a block of a
	// variant that has the baseline table (variant's baseline), or -1
	// where the architecture has none yet.
	resume int
	// typedResume is, in the feedback variant's block where the
	// architecture has one, the typed baseline table's resume stub
	// (typedBaselineTable), or -1.
	typedResume int
	// resumes are, where the block has them, the resume stub's copy for
	// each operation's entry of the baseline table: each its own indirect
	// jump, as each handler has its own dispatch, so that the branch
	// predictor keeps a history for each.
	resumes []int
	// blCont is, in the owned variant's block, its blCont routine's
	// offset.
	blCont int
	// megaEntries are, in plain's block, the offsets of the megamorphic
	// steps of get_prop, get_method_w and set_prop (megaEntryOps), which
	// baseline code's misses enter past the handlers' own entries'
	// checks (noteMegaEntry's contract), or -1.
	megaEntries [3]int
	// bridgeCheck and bridgeIn are, in the feedback variant's block, the
	// bridge's routines (regNativeBridgeTable), 0 where it has none.
	bridgeCheck, bridgeIn int
	// levelEnd is, in the feedback variant's block, the offset of its
	// levelEnd routine, which a continuation of the handlers' goes to where
	// a level they entered with no frame of their own has ended.
	levelEnd int
	// jitIn and jitBack are, in the feedback variant's block, where the
	// optimizing tier's code calls a callee with no optimized code by the
	// handlers, and the continuation of such a callee's frame record
	// (regNativeBridgeTable's third and fourth slots), and jitInFast
	// jitIn's entry for a call of Go that goes to GoFast (its fifth).
	jitIn, jitBack, jitInFast int
	// cmp is, in the feedback variant's block, where the native
	// comparison's routine is (jitCompare), which vm's jitCompareStub
	// jumps to; levelBack the continuation of the frame record of a level
	// Go unwound as a frame of the native loop (its seventh slot).
	cmp, levelBack int
	// linkIn and linkBack are, in the feedback variant's block, where the
	// optimizing tier's native call of a function with no optimized code
	// runs it by the handlers (abi.Encoding's LinkInRoutine), and the
	// continuation of such a callee's frame record (its ninth and tenth
	// slots); linkTail where its call in tail position of such a function
	// gives its frame up and runs it so (LinkTailRoutine, its eleventh).
	linkIn, linkTail, linkBack int
}

// entry is op's table entry, its handler's offset in b, the exit stub's
// where it has none.
func (b *block) entry(op bytecode.ROp) int {
	if o, ok := b.at[op]; ok {
		return o
	}
	return b.exit
}

// arch is an architecture's emitter and the files it writes.
type arch struct {
	goarch string
	// emit makes variant v's block from the layout loaded (lay).
	emit func(v *variant) (*block, error)
	// tableAddr is the assembly of a Go function, func name() uintptr,
	// that returns the address of symbol sym.
	tableAddr func(name, sym string) string
	// emitter and ctxReg name the emitter and the register the context is
	// in, for the files' comments; words says the assembler takes the
	// machine code as 32-bit words (WORD), not bytes.
	emitter, ctxReg string
	words           bool
}

// file is the name of v's file for ar: the handlers' file for plain, and
// the feedback dispatcher's sorted right after it. Package vm's assembly is
// laid out in file order, and the feedback handlers, which only a build
// with the JIT has, had sorted before plain's (native_feedback_<arch>.s),
// between them and the entry and exit stubs before them (nativeEnter,
// nativeCallH, native_<arch>.s), which every exit to Go runs: they lay
// 4.6 KB further from the handlers with the JIT built in, on other sets of
// the op cache, whether the JIT ran or not.
func (ar *arch) file(v *variant) string {
	switch v {
	case plain:
		return "native_handlers_" + ar.goarch + ".s"
	case variants[1]:
		return "native_handlers_feedback_" + ar.goarch + ".s"
	}
	return "native_" + v.name + "_" + ar.goarch + ".s"
}

// arches are the architectures whose handlers are generated.
var arches = []*arch{
	{goarch: "amd64", emit: nativeEmit, tableAddr: tableAddrAMD64, emitter: "nativeEmit", ctxReg: "DI"},
	{goarch: "arm64", emit: armEmit, tableAddr: tableAddrARM64, emitter: "armEmit", ctxReg: "R25", words: true},
}

// genMu holds lay while an emitter runs.
var genMu sync.Mutex

// emitFrom runs ar's emitter on layout l for variant v.
func (ar *arch) emitFrom(l *Layout, v *variant) (*block, error) {
	genMu.Lock()
	defer genMu.Unlock()
	lay = &reader{l: l}
	defer func() { lay = nil }()
	// The constants first: the offsets relative to rt and cc are by
	// rtBase and ccBase.
	loadConsts()
	loadOffsets()
	if err := lay.err(); err != nil {
		return nil, err
	}
	emit := ar.emit
	if own := v.own[ar.goarch]; own != nil {
		emit = own
	}
	b, err := emit(v)
	if err != nil {
		return nil, fmt.Errorf("nativegen: %s: %v", ar.goarch, err)
	}
	if err := lay.err(); err != nil {
		return nil, err
	}
	if !v.typedOps {
		if err := handlerOrder(ar.goarch, b.order); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// Dispatcher is a variant's dispatcher as generated: the variant's own
// block -- plain's, the handlers' block -- and its table, each entry an
// offset in that block or in plain's.
type Dispatcher struct {
	Name  string
	Code  []byte
	Table []Slot
}

// Output is what the generator makes for one architecture from the
// layout of one build: the dispatchers that build has, plain's first,
// and their files.
type Output struct {
	Files       []File
	Dispatchers []Dispatcher
	// TypedCode is the typed variant's block the feedback variant's build
	// made for the typed baseline table, nil where it made none.
	TypedCode []byte
}

func lookup(goarch string) (*arch, error) {
	for _, ar := range arches {
		if ar.goarch == goarch {
			return ar, nil
		}
	}
	return nil, fmt.Errorf("nativegen: no emitter for %s", goarch)
}

// Build generates goarch's dispatchers that a build for goarch on this
// host's GOOS with the tags tags has -- plain, and each variant whose
// file's constraint holds there -- from that build's layout (ReadLayout).
// A build none of whose variants needs the JIT has its layout read as it
// is, with the quickjs_jit tag or not: darwin's on amd64 has no JIT
// whatever its tags.
func Build(goarch string, tags ...string) (*Output, error) {
	ar, err := lookup(goarch)
	if err != nil {
		return nil, err
	}
	want := func(v *variant) bool { return v.in(goarch, tags) }
	needJIT := false
	for _, v := range variants {
		if v != plain && want(v) && slices.Contains(v.tags, "quickjs_jit") {
			needJIT = true
		}
	}
	l, err := readLayout(goarch, needJIT, tags)
	if err != nil {
		return nil, err
	}
	return ar.build(l, want)
}

// build makes the variants that want says, plain always, from layout l.
func (ar *arch) build(l *Layout, want func(*variant) bool) (*Output, error) {
	out := new(Output)
	var p *block
	for _, v := range variants {
		if v != plain && !want(v) {
			continue
		}
		b, err := ar.emitFrom(l, v)
		if err != nil {
			return nil, err
		}
		if v == plain {
			p = b
		}
		out.Dispatchers = append(out.Dispatchers, Dispatcher{Name: v.name, Code: b.code, Table: v.table(p, b)})
		out.Files = append(out.Files, File{Name: ar.file(v), Data: ar.source(v, p, b)})
		if v.baseline && b.typedResume >= 0 {
			// The typed baseline table, of the typed variant's block as
			// this layout makes it, which its own file's build makes the
			// same (GenerateReadable checks).
			tv := typedVariant()
			tb, err := ar.emitFrom(l, tv)
			if err != nil {
				return nil, err
			}
			out.TypedCode = tb.code
			out.Files = append(out.Files, File{Name: "native_typed_baseline_" + ar.goarch + ".s", Data: ar.typedBaselineSource(v, tv, p, b, tb)})
		}
		if v.baseline {
			// The baseline tier's stencils, from the same layout: the
			// feedback variant's part of a handler reads the JIT's fields.
			set, err := ar.stencilsFrom(l)
			if err != nil {
				return nil, err
			}
			out.Files = append(out.Files, stencilFile(ar.goarch, set))
		}
	}
	return out, nil
}

// stencilsFrom makes ar's stencils (stencil.go) from layout l: none, since
// the stencil baseline tier is being retired.
func (ar *arch) stencilsFrom(l *Layout) ([]Stencil, error) {
	return nil, nil
}

// in reports whether a build for goarch, on this host's GOOS, with the
// tags tags, has v: whether its file's constraint holds.
func (v *variant) in(goarch string, tags []string) bool {
	if v.build == "" {
		return true
	}
	return holds(v.build, goarch, runtime.GOOS, tags)
}

// holds reports whether the build constraint expr holds in a build for
// goos and goarch with the tags tags.
func holds(expr, goarch, goos string, tags []string) bool {
	e, err := constraint.Parse("//go:build " + expr)
	if err != nil {
		panic(fmt.Sprintf("nativegen: constraint %q: %v", expr, err))
	}
	return e.Eval(func(tag string) bool {
		return tag == goarch || tag == goos || slices.Contains(tags, tag)
	})
}

// GeneratePlainAndTyped generates plain, typed, and native_layoutcheck.go
// for every architecture without requiring the quickjs_jit build tag.
func GeneratePlainAndTyped() ([]File, error) {
	layouts := map[string]*Layout{}
	read := newReadSet()
	defer func() { reading = nil }()
	var files []File
	for _, ar := range arches {
		key := helperArch(ar.goarch)
		l := layouts[key]
		if l == nil {
			var err error
			if l, err = readLayout(ar.goarch, false, nil); err != nil {
				return nil, err
			}
			layouts[key] = l
		}
		reading = read
		out, err := ar.build(l, func(w *variant) bool { return w == plain || w.typedOps })
		reading = nil
		if err != nil {
			return nil, err
		}
		files = append(files, out.Files...)
	}
	f, err := layoutCheck(layoutCheckFile, "(amd64 || arm64) && !"+layoutTag, read)
	if err != nil {
		return nil, err
	}
	files = append(files, f)
	return files, nil
}

// Generate makes every architecture's files, on any host that runs its
// programs and whose own build has the JIT: plain's from the layout of a
// build without tags, each other variant's from the layout of a build
// with its tags. plain's file, which every build has, must be what each
// variant's build makes of it too.
func Generate() ([]File, error) {
	files, unread, err := GenerateReadable()
	if err == nil && len(unread) > 0 {
		err = fmt.Errorf("nativegen: %s/%s cannot read the layouts of %s, whose builds have the JIT: generate on linux or windows amd64, or darwin or linux arm64", runtime.GOOS, runtime.GOARCH, strings.Join(unread, ", "))
	}
	return files, err
}

// GenerateReadable is Generate on a host that may not read every
// variant's layout -- one whose own build has no JIT, darwin's on amd64,
// cannot read a layout with the JIT's fields (ReadLayout) -- making
// every file it can and naming those it leaves out.
func GenerateReadable() (files []File, unread []string, err error) {
	layouts := map[string]*Layout{}
	typedCode, typedOwn := map[string][]byte{}, map[string][]byte{}
	// What the handlers of a build without the JIT and of one with it
	// read of vm's layout, which each build's layout check compares with
	// its own (layoutCheck).
	read := map[bool]*readSet{false: newReadSet(), true: newReadSet()}
	jitUnread := false
	defer func() { reading = nil }()
	for _, ar := range arches {
		var base *Output
		for _, v := range variants {
			if v.own != nil && v.own[ar.goarch] == nil {
				// A variant the architecture has no emitter of yet.
				continue
			}
			needJIT := slices.Contains(v.tags, "quickjs_jit") && jitTarget[ar.goarch]
			if needJIT && !hostJIT(ar.goarch) {
				unread = append(unread, ar.file(v))
				jitUnread = true
				continue
			}
			// The helper is built for the host where it can be, whose
			// layout serves every target of its word size: one read serves
			// them all.
			key := helperArch(ar.goarch) + "|" + strings.Join(v.tags, ",")
			l := layouts[key]
			if l == nil {
				if l, err = readLayout(ar.goarch, needJIT, v.tags); err != nil {
					return nil, nil, err
				}
				layouts[key] = l
			}
			reading = read[slices.Contains(v.tags, "quickjs_jit")]
			out, err := ar.build(l, func(w *variant) bool { return w == v })
			reading = nil
			if err != nil {
				return nil, nil, err
			}
			if v == plain {
				base = out
				files = append(files, out.Files[0])
				continue
			}
			if !bytes.Equal(out.Files[0].Data, base.Files[0].Data) {
				return nil, nil, fmt.Errorf("nativegen: %s: a build with tags %q makes another %s than a build without", ar.goarch, v.tags, base.Files[0].Name)
			}
			files = append(files, out.Files[1:]...)
			if out.TypedCode != nil {
				typedCode[ar.goarch] = out.TypedCode
			}
			if v.typedOps {
				typedOwn[ar.goarch] = out.Dispatchers[1].Code
			}
		}
		if a, b := typedCode[ar.goarch], typedOwn[ar.goarch]; a != nil && b != nil && !bytes.Equal(a, b) {
			return nil, nil, fmt.Errorf("nativegen: %s: the typed variant's block a build with the JIT makes is not its own file's", ar.goarch)
		}
	}
	f, err := layoutCheck(layoutCheckFile, "(amd64 || arm64) && !"+layoutTag, read[false])
	if err != nil {
		return nil, nil, err
	}
	files = append(files, f)
	if jitUnread {
		unread = append(unread, layoutCheckJITFile)
	} else {
		read[true].noteWords()
		if f, err = layoutCheck(layoutCheckJITFile, jitBuild+" && !"+layoutTag, read[true]); err != nil {
			return nil, nil, err
		}
		files = append(files, f)
	}
	return files, unread, nil
}

// The layout checks' files: a build's without the JIT, which every build
// of amd64 and arm64 has, and the JIT's, of the handlers only its build
// has (layoutCheck).
const (
	layoutCheckFile    = "native_layoutcheck.go"
	layoutCheckJITFile = "native_layoutcheck_jit.go"
)
