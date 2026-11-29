package main

import (
	"encoding/binary"
	"testing"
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
