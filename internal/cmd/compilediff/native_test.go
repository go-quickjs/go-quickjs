package main

import (
	"encoding/binary"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// TestA64SameLayout pins when two arm64 codes' descriptions are compared:
// where their items are as long one by one. Loads of addresses of
// different lengths can add up to the same code length and still put
// every later instruction elsewhere, and so every offset a description
// has.
func TestA64SameLayout(t *testing.T) {
	code := func(words ...uint32) []byte {
		b := make([]byte, 4*len(words))
		for i, w := range words {
			binary.LittleEndian.PutUint32(b[4*i:], w)
		}
		return b
	}
	const (
		movz0 = 0xD2800000 | 1<<5 // movz x0, #1
		movk0 = 0xF2A00000 | 2<<5 // movk x0, #2, lsl 16
		movz1 = 0xD2800001 | 3<<5 // movz x1, #3
		movk1 = 0xF2A00001 | 4<<5 // movk x1, #4, lsl 16
	)
	short := code(movz0, movz1, movk1) // a load of one move, one of two
	long := code(movz0, movk0, movz1)
	if !a64SameLayout(short, short, len(short), len(short)) {
		t.Error("a code's layout differs from its own")
	}
	if a64SameLayout(short, long, len(short), len(long)) {
		t.Error("loads of one and two moves, and of two and one, are one layout")
	}
}

func TestARM64NativeListing(t *testing.T) {
	a := nativeRecord{Arch: "arm64", Listing: "v0 = ptr aux=0xc000123400"}
	b := nativeRecord{Arch: "arm64", Listing: "v0 = ptr aux=0xc000567800"}
	if why := differs(&a, &b); why != "" {
		t.Fatalf("only an address differs: %s", why)
	}
	b.Listing = "v0 = ptr aux=1"
	if why := differs(&a, &b); why == "" {
		t.Fatal("a different listing compares equal")
	}
}

// renumber makes two compiles that number the same values apart compare
// as the same, the values in the same order of their IDs, and no others:
// not code whose instruction differs, nor values numbered in another
// order, nor a mark naming a value the listing does not.
func TestNativeRenumber(t *testing.T) {
	record := func(listing, marks string) nativeRecord {
		return nativeRecord{Arch: "amd64", Text: 4, Bytes: []byte{1, 2, 3, 4}, Listing: listing, Marks: []byte(marks)}
	}
	kept := record("b0\n  v3 = load tagged\n  v7 = add v3 v3\n  return v7\n", `[{"Off":0,"Tag":"v3 load"},{"Off":2,"Tag":"v7 add"}]`)
	dense := record("b0\n  v0 = load tagged\n  v1 = add v0 v0\n  return v1\n", `[{"Off":0,"Tag":"v0 load"},{"Off":2,"Tag":"v1 add"}]`)
	for _, tc := range []struct {
		name string
		q    nativeRecord
		same bool
	}{
		{"numbered densely", dense, true},
		{"another instruction", record("b0\n  v0 = load tagged\n  v1 = sub v0 v0\n  return v1\n", `[{"Off":0,"Tag":"v0 load"},{"Off":2,"Tag":"v1 sub"}]`), false},
		{"another order", record("b0\n  v1 = load tagged\n  v0 = add v1 v1\n  return v0\n", `[{"Off":0,"Tag":"v1 load"},{"Off":2,"Tag":"v0 add"}]`), false},
		{"a mark of no listed value", record("b0\n  v0 = load tagged\n  v1 = add v0 v0\n  return v1\n", `[{"Off":0,"Tag":"v0 load"},{"Off":2,"Tag":"v9 add"}]`), false},
	} {
		p, q := kept, tc.q
		if why := differs(&p, &q); why == "" {
			t.Errorf("%s: the same before renumbering", tc.name)
		}
		renumber(&p)
		renumber(&q)
		if why := differs(&p, &q); (why == "") != tc.same {
			t.Errorf("%s: renumbered, %q; want the same %v", tc.name, why, tc.same)
		}
	}
}

// TestNativeStatics has two builds' code compare the same where they load
// one of the binary's statics from its address in each, which linux/amd64
// puts below 1<<32 -- a mov of a 32-bit immediate on amd64, a load of two
// moves on arm64 -- and apart where a constant of that range differs by
// more than two builds' placements of one static do.
func TestNativeStatics(t *testing.T) {
	t.Parallel()
	// mov r11d, imm32; test byte ptr [r11], 0xff
	amd64 := func(imm uint32) []byte {
		b := []byte{0x41, 0xBB, 0, 0, 0, 0, 0x41, 0xF6, 0x03, 0xFF}
		binary.LittleEndian.PutUint32(b[2:], imm)
		return b
	}
	if why := differsAMD64(amd64(0x02d6c250), amd64(0x02d6c290), 10, noIDs); why != "" {
		t.Errorf("a static's address in two builds: %s", why)
	}
	if why := differsAMD64(amd64(0x811c9dc5), amd64(0x01000193), 10, noIDs); why == "" {
		t.Error("two constants far apart compare the same")
	}
	// jae +0x44 and jae +0x48; mov ecx, imm32 -- the jump's offset no
	// REX -- and cmp rcx, imm32; jz.
	for _, form := range [][]byte{{0x73, 0x44, 0xB9}, {0x73, 0x48, 0xB9}, {0x90, 0x48, 0x81, 0xF9}} {
		code := func(imm uint32) []byte {
			b := append(append([]byte{}, form...), 0, 0, 0, 0, 0x0F, 0x84, 0, 0, 0, 0)
			binary.LittleEndian.PutUint32(b[len(form):], imm)
			return b
		}
		n := len(form) + 10
		if why := differsAMD64(code(0x02d7fa60), code(0x02d7faa0), n, noIDs); why != "" {
			t.Errorf("% x: a static's address in two builds: %s", form, why)
		}
		if why := differsAMD64(code(0x811c9dc5), code(0x01000193), n, noIDs); why == "" {
			t.Errorf("% x: two constants far apart compare the same", form)
		}
	}
	arm64 := func(imm uint32) []byte {
		b := make([]byte, 8)
		binary.LittleEndian.PutUint32(b, 0xD2800000|(imm&0xFFFF)<<5)         // movz x0, #lo
		binary.LittleEndian.PutUint32(b[4:], 0xF2A00000|(imm>>16&0xFFFF)<<5) // movk x0, #hi, lsl 16
		return b
	}
	if why := differsARM64(arm64(0x02d7fa60), arm64(0x02d7faa0), 8, 8, noIDs); why != "" {
		t.Errorf("a static's address in two builds: %s", why)
	}
	if why := differsARM64(arm64(0x811c9dc5), arm64(0x01000193), 8, 8, noIDs); why == "" {
		t.Error("two constants far apart compare the same")
	}
}

// TestNativeCallMarkers has two builds' code compare the same where only
// the code's id in a call marker differs (abi.CallMarker), and apart where
// the marker names another call, on each architecture.
func TestNativeCallMarkers(t *testing.T) {
	t.Parallel()
	for _, arch := range []string{"amd64", "arm64"} {
		code := func(id, index uint32) []byte {
			var b []byte
			if arch == "arm64" {
				b = binary.LittleEndian.AppendUint32(b, 0x14000003) // b over the marker
			} else {
				b = append(b, 0x90, 0x90, 0xEB, 0x08) // jmp over the marker
			}
			b = binary.LittleEndian.AppendUint64(b, abi.CallMarker(id, index))
			if arch == "arm64" {
				b = binary.LittleEndian.AppendUint32(b, 0xd503201f)
			} else {
				b = append(b, 0x90, 0x90, 0x90, 0x90)
			}
			return b
		}
		rec := func(id, index uint32) *nativeRecord {
			b := code(id, index)
			return &nativeRecord{Name: "f", Arch: map[string]string{"arm64": "arm64"}[arch], Text: len(b), Bytes: b, Data: []int{4}}
		}
		if why := differs(rec(3, 1), rec(9, 1)); why != "" {
			t.Errorf("%s: the code's id alone: %s", arch, why)
		}
		if why := differs(rec(3, 1), rec(3, 2)); why == "" {
			t.Errorf("%s: markers of two calls compare the same", arch)
		}
	}
}

// noIDs is the code ids' test of records that name none.
var noIDs = selfIDs(0, 0)

// TestNativeSelfIDs has two runs' code compare the same where only the
// code's id differs as it stores it in the context (mir.Code's Self) --
// an immediate of amd64's store, a movabs of its kept form, a load on
// arm64 -- which two runs that compiled in different orders number apart,
// and apart where the immediate is not the ids the records name.
func TestNativeSelfIDs(t *testing.T) {
	t.Parallel()
	// mov qword ptr [rdi+0xd0], imm32; ret
	store := func(id uint32) []byte {
		return binary.LittleEndian.AppendUint32([]byte{0x48, 0xC7, 0x87, 0xD0, 0, 0, 0}, id)
	}
	// movabs rbx, imm64; mov [rdi+0xd0], rbx
	kept := func(id uint64) []byte {
		b := binary.LittleEndian.AppendUint64([]byte{0x48, 0xBB}, id|abi.CodeKept)
		return append(b, 0x48, 0x89, 0x9F, 0xD0, 0, 0, 0)
	}
	rec := func(arch string, self uint64, b []byte) *nativeRecord {
		return &nativeRecord{Name: "f", Arch: arch, Text: len(b), Bytes: b, Self: self}
	}
	for _, c := range []struct {
		name string
		a, b []byte
	}{{"store", append(store(0x203), 0xC3), append(store(0x202), 0xC3)}, {"kept", kept(0x203), kept(0x202)}} {
		if why := differs(rec("", 0x203, c.a), rec("", 0x202, c.b)); why != "" {
			t.Errorf("amd64 %s: the code's id alone: %s", c.name, why)
		}
		if why := differs(rec("", 0, c.a), rec("", 0, c.b)); why == "" {
			t.Errorf("amd64 %s: records that name no id compare the same", c.name)
		}
		if why := differs(rec("", 0x204, c.a), rec("", 0x202, c.b)); why == "" {
			t.Errorf("amd64 %s: an immediate that is not the ids compares the same", c.name)
		}
	}
	// movz x27, #id; str x27, [x0, #0xd0]
	a64 := func(id uint32) []byte {
		b := binary.LittleEndian.AppendUint32(nil, 0xD280001B|(id&0xFFFF)<<5)
		return binary.LittleEndian.AppendUint32(b, 0xF900681B)
	}
	if why := differs(rec("arm64", 0x203, a64(0x203)), rec("arm64", 0x202, a64(0x202))); why != "" {
		t.Errorf("arm64: the code's id alone: %s", why)
	}
	if why := differs(rec("arm64", 0x204, a64(0x203)), rec("arm64", 0x202, a64(0x202))); why == "" {
		t.Error("arm64: a load that is not the ids compares the same")
	}
}

// TestNativeARM64MarkersMoved has two runs' arm64 code compare the same
// where an address loaded before a call marker takes another number of
// moves in each -- its marker at another offset, the same item -- or an
// alignment another number of no-ops, and apart where an instruction more
// puts the marker past another item.
func TestNativeARM64MarkersMoved(t *testing.T) {
	t.Parallel()
	code := func(addr uint64, extra, align bool) ([]byte, int) {
		var b []byte
		b = binary.LittleEndian.AppendUint32(b, 0xD2800000|uint32(addr&0xFFFF)<<5) // movz x0, #addr
		for h := 1; h < 4; h++ {
			if v := addr >> (16 * h) & 0xFFFF; v != 0 {
				b = binary.LittleEndian.AppendUint32(b, 0xF2800000|uint32(h)<<21|uint32(v)<<5) // movk x0
			}
		}
		if extra {
			b = binary.LittleEndian.AppendUint32(b, 0x91000400) // add x0, x0, #1
		}
		if align {
			b = binary.LittleEndian.AppendUint32(b, 0xd503201f)
		}
		b = binary.LittleEndian.AppendUint32(b, 0x14000003) // b over the marker
		at := len(b)
		b = binary.LittleEndian.AppendUint64(b, abi.CallMarker(7, 1))
		return binary.LittleEndian.AppendUint32(b, 0xd503201f), at
	}
	rec := func(addr uint64, extra, align bool) *nativeRecord {
		b, at := code(addr, extra, align)
		return &nativeRecord{Name: "f", Arch: "arm64", Text: len(b), Bytes: b, Data: []int{at}}
	}
	// Two heap addresses, of three halfwords and of two.
	if why := differs(rec(0x7f12_3456_0000, false, false), rec(0x00c0_0000_1000, false, false)); why != "" {
		t.Errorf("a marker moved by an address's load: %s", why)
	}
	if why := differs(rec(0x7f12_3456_0000, false, false), rec(0x00c0_0000_1000, false, true)); why != "" {
		t.Errorf("a marker moved by an alignment's no-op: %s", why)
	}
	if why := differs(rec(0x7f12_3456_0000, false, false), rec(0x00c0_0000_1000, true, false)); why == "" {
		t.Error("a marker past an instruction more compares the same")
	}
}

// TestNativeHeapValues: a value of the engine's heap that the code loads differs
// between two runs by where it lies there, and is compared as an address is, by
// its kind alone; a value that is none is compared.
func TestNativeHeapValues(t *testing.T) {
	t.Parallel()
	amd64 := func(v uint64) []byte {
		b := []byte{0x48, 0xB8, 0, 0, 0, 0, 0, 0, 0, 0, 0xC3}
		binary.LittleEndian.PutUint64(b[2:], v)
		return b
	}
	arm64 := func(v uint64) []byte {
		b := make([]byte, 16)
		for i := range uint32(4) {
			op := uint32(0xD2800000) // movz x0
			if i != 0 {
				op = 0xF2800000 // movk x0, lsl 16*i
			}
			binary.LittleEndian.PutUint32(b[i*4:], op|i<<21|uint32(v>>(16*i)&0xFFFF)<<5)
		}
		return b
	}
	for _, tc := range []struct {
		u, v uint64
		same bool
	}{
		{heap.TagObject | 0x086e5065, heap.TagObject | 0x086e4b98, true},
		{heap.TagObject | 0x086e5065, heap.TagString | 0x086e4b98, false},
		{heap.TagObject | 0x086e5065, 0x3ff0000000000001, false},
		{0x3ff0000000000001, 0x3ff0000000000002, false},
	} {
		if why := differsAMD64(amd64(tc.u), amd64(tc.v), 11, noIDs); why == "" != tc.same {
			t.Errorf("amd64: %#x and %#x: %q, want them the same: %v", tc.u, tc.v, why, tc.same)
		}
		if why := differsARM64(arm64(tc.u), arm64(tc.v), 16, 16, noIDs); why == "" != tc.same {
			t.Errorf("arm64: %#x and %#x: %q, want them the same: %v", tc.u, tc.v, why, tc.same)
		}
	}
}
