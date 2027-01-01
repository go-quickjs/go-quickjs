//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package verify

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"golang.org/x/arch/arm64/arm64asm"
	"golang.org/x/arch/x86/x86asm"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
	"github.com/go-quickjs/go-quickjs/internal/jit/baseline"
)

// The process's routines for a typed array's element (baseline's
// layElemRoutines) go back to the site by one word of the context, its GoSite,
// which the calls of Go that save registers and the barriers' routines use too.
// It holds because a routine does nothing but its element: on every way it calls
// nothing, jumps nowhere but within the two and back by that word, reads nothing
// else of the context and writes nothing there, stores through the element's
// address alone, and writes no register but the ones it says. This holds the
// binaries' own code to that, both architectures', and the check to what it is
// to find: each such fault, planted.
func TestElemRoutinesKeepTheirWayBack(t *testing.T) {
	t.Parallel()
	for arch, bad := range map[string]func(code []byte) error{"amd64": elemRoutineAMD64, "arm64": elemRoutineARM64} {
		code, read, write := elemRoutines(t, arch)
		if read >= write || write >= len(code) {
			t.Fatalf("%s: the element's routines at %d and %d of %d bytes, not the last two", arch, read, write, len(code))
		}
		if err := bad(code[read:]); err != nil {
			t.Errorf("%s: %v", arch, err)
		}
	}

	site := abi.OffGoSite
	for name, plant := range map[string]func(a *amd64.Asm){
		"a store to the way back":         func(a *amd64.Asm) { a.Store(amd64.RDI, site, amd64.RAX) },
		"a store to the context":          func(a *amd64.Asm) { a.StoreImm(amd64.RDI, site+8, 0) },
		"a read of the context":           func(a *amd64.Asm) { a.Load(amd64.RAX, amd64.RDI, site+8) },
		"a store past the element":        func(a *amd64.Asm) { a.Store(amd64.RCX, 0, amd64.RAX) },
		"a jump through another word":     func(a *amd64.Asm) { a.JmpMem(amd64.RDI, site+8) },
		"a jump to a register's address":  func(a *amd64.Asm) { a.JmpReg(amd64.RAX) },
		"another register":                func(a *amd64.Asm) { a.MovImm(amd64.RDX, 1) },
		"another register of the doubles": func(a *amd64.Asm) { a.Cvtsi2sd(2, amd64.RAX, true) },
	} {
		var a amd64.Asm
		plant(&a)
		a.JmpMem(amd64.RDI, site)
		if b, err := a.Finish(); err != nil || elemRoutineAMD64(b) == nil {
			t.Errorf("amd64: %s goes unseen (%v)", name, err)
		}
	}
	back := func(a *arm64.Asm) {
		a.Load(16, 0, site)
		a.Br(16)
	}
	for name, plant := range map[string]func(a *arm64.Asm){
		"a store to the way back":         func(a *arm64.Asm) { a.Store(0, site, 15) },
		"a read of the context":           func(a *arm64.Asm) { a.Load(15, 0, site+8) },
		"a store past the element":        func(a *arm64.Asm) { a.Store(17, 0, 15) },
		"a jump to a register's address":  func(a *arm64.Asm) { a.Br(15) },
		"another register":                func(a *arm64.Asm) { a.MovImm(1, 1) },
		"another register of the doubles": func(a *arm64.Asm) { a.Scvtf(2, 15, true) },
	} {
		var a arm64.Asm
		plant(&a)
		back(&a)
		if b, err := a.Finish(); err != nil || elemRoutineARM64(b) == nil {
			t.Errorf("arm64: %s goes unseen (%v)", name, err)
		}
	}
	// A jump out of the routines, which has no label here, and a call.
	for _, b := range [][]byte{{0xE9, 0x00, 0x01, 0, 0}, {0xFF, 0xD0}} {
		if elemRoutineAMD64(b) == nil {
			t.Errorf("amd64: %x goes unseen", b)
		}
	}
	for _, w := range []uint32{0x14000040, 0xD63F01E0} {
		if elemRoutineARM64(binary.LittleEndian.AppendUint32(nil, w)) == nil {
			t.Errorf("arm64: %#x goes unseen", w)
		}
	}
}

// elemRoutines is the code of arch's baseline routines as the binary holds it
// (internal/vm/baselineroutines, whichever architecture this is), and where the
// element's read and write begin in it.
func elemRoutines(t *testing.T, arch string) (code []byte, read, write int) {
	t.Helper()
	dir := filepath.Join("..", "..", "vm", "baselineroutines", "baseline_routines_"+arch)
	src, err := os.ReadFile(dir + ".s")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`(BYTE|WORD) \$0x([0-9a-f]+)`).FindAllSubmatch(src, -1) {
		v, err := strconv.ParseUint(string(m[2]), 16, 32)
		if err != nil {
			t.Fatal(err)
		}
		if string(m[1]) == "BYTE" {
			code = append(code, byte(v))
		} else {
			code = binary.LittleEndian.AppendUint32(code, uint32(v))
		}
	}
	src, err = os.ReadFile(dir + ".go")
	if err != nil {
		t.Fatal(err)
	}
	var off []int
	if list := regexp.MustCompile(`(?s)var off = [^{]*\{(.*?)\}`).FindSubmatch(src); list != nil {
		for _, m := range regexp.MustCompile(`\d+`).FindAll(list[1], -1) {
			v, _ := strconv.Atoi(string(m))
			off = append(off, v)
		}
	}
	if len(off) != baseline.NumRoutines {
		t.Fatalf("%s: %d routines read of %d", arch, len(off), baseline.NumRoutines)
	}
	if arch == "arm64" {
		// The earlier routines' constants come after the last instruction, a
		// way back.
		code = code[:bytes.LastIndex(code, []byte{0x00, 0x02, 0x1F, 0xD6})+4]
	}
	return code, off[baseline.TypedElemRead], off[baseline.TypedElemWrite]
}

// elemRoutineAMD64 says what code, an element's routines on amd64, does that
// they are not to.
func elemRoutineAMD64(code []byte) error {
	for at := 0; at < len(code); {
		in, err := x86asm.Decode(code[at:], 64)
		if err != nil {
			return fmt.Errorf("at %d: %v", at, err)
		}
		next := at + in.Len
		said := func(what string) error { return fmt.Errorf("at %d: %v: %s", at, in, what) }
		switch in.Op {
		case x86asm.CALL, x86asm.LCALL, x86asm.RET, x86asm.SYSCALL, x86asm.INT:
			return said("leaves the routine")
		}
		if to, ok := in.Args[0].(x86asm.Rel); ok {
			if to := next + int(to); to < 0 || to >= len(code) {
				return said("jumps out of the routines")
			}
			at = next
			continue
		}
		if in.Op == x86asm.JMP {
			if !ctxMem(in, 0, abi.OffGoSite) {
				return said("goes back by no way of the site's")
			}
			at = next
			continue
		}
		for i, arg := range in.Args {
			m, ok := arg.(x86asm.Mem)
			switch {
			case !ok:
			case m.Base == x86asm.RDI:
				return said("touches the context")
			case i == 0 && in.Op != x86asm.CMP && in.Op != x86asm.TEST && (m.Base != x86asm.R11 || m.Index != 0):
				return said("stores past the element")
			}
		}
		if r, ok := in.Args[0].(x86asm.Reg); ok && !slices.Contains([]x86asm.Reg{
			x86asm.RAX, x86asm.EAX, x86asm.RCX, x86asm.ECX, x86asm.R11, x86asm.R11L, x86asm.X0, x86asm.X1}, r) {
			return said("writes a register that is the site's")
		}
		at = next
	}
	return nil
}

// elemRoutineARM64 is elemRoutineAMD64 on arm64.
func elemRoutineARM64(code []byte) error {
	way := fmt.Sprintf("LDR X16, [X0,#%d]", abi.OffGoSite)
	back := false // the instruction before loaded the way back
	for at := 0; at < len(code); at += 4 {
		in, err := arm64asm.Decode(code[at:])
		if err != nil {
			return fmt.Errorf("at %d: %v", at, err)
		}
		said := func(what string) error { return fmt.Errorf("at %d: %v: %s", at, in, what) }
		loaded := in.String() == way
		switch in.Op {
		case arm64asm.BL, arm64asm.BLR, arm64asm.RET, arm64asm.SVC, arm64asm.BRK:
			return said("leaves the routine")
		case arm64asm.BR:
			if !back || in.Args[0] != arm64asm.X16 {
				return said("goes back by no way of the site's")
			}
			back = false
			continue
		}
		back = loaded
		jump := false
		for _, arg := range in.Args {
			switch arg := arg.(type) {
			case arm64asm.PCRel:
				if to := at + int(arg); to < 0 || to >= len(code) {
					return said("jumps out of the routines")
				}
				jump = true
			case arm64asm.MemImmediate:
				if base := arm64asm.Reg(arg.Base); base == arm64asm.X0 && !loaded {
					return said("touches the context")
				} else if slices.Contains([]arm64asm.Op{arm64asm.STR, arm64asm.STRB, arm64asm.STRH, arm64asm.STUR}, in.Op) && base != arm64asm.X16 {
					return said("stores past the element")
				}
			case arm64asm.MemExtend:
				return said("touches memory by an index")
			}
		}
		if jump {
			continue
		}
		dst := fmt.Sprint(in.Args[0])
		if !regexp.MustCompile(`^([XW](15|16|17|26)|[XW]ZR|[DS][01])$`).MatchString(dst) {
			return said("writes a register that is the site's")
		}
	}
	return nil
}
