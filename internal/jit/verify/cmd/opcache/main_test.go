package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A count is of the generated file's handlers, at the beginning of a line, or it
// is refused.
func TestPlaceRefused(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "handlers.s")
	if err := os.WriteFile(file, []byte("// regNativeHandlers is the register interpreter's native handlers, 4096\r\n// bytes of machine code:\r\n//\r\n//\t  448  get_prop\r\n//\t 1344  put_prop\r\n\r\nTEXT x\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	names, starts, size, _, err := readHandlers(file)
	if err != nil || fmt.Sprint(names, starts, size) != "[get_prop put_prop] [448 1344] 4096" {
		t.Fatalf("readHandlers: %v %v %d, %v", names, starts, size, err)
	}
	img := &image{funcs: []function{{0x401000, 64, "main.main"}, {0x402020, 4096, block}}}
	for _, c := range []struct {
		name  string
		img   *image
		place map[string]uint64
		want  string
	}{
		{"at a line", img, map[string]uint64{block: 0x140002040}, ""},
		{"within a line", img, map[string]uint64{block: 0x140002060}, "begin at 0x140002060, 32 bytes into a line"},
		{"no handlers in -at's", img, map[string]uint64{"main.main": 0x140001000}, "-at's build has no"},
		{"no handlers", &image{funcs: img.funcs[:1]}, map[string]uint64{block: 0x140002040}, "the program has no"},
		{"other handlers", &image{funcs: []function{{0x402040, 4160, block}}}, map[string]uint64{block: 0x140002040}, "4160 bytes and the generated file's 4096"},
	} {
		if err := checkPlace(c.img, c.place, size); (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// A benchmark no loop was seen of is named, and a count of no loop is an error,
// not one without a full set.
func TestNoLoopSeen(t *testing.T) {
	t.Parallel()
	hot := []entry{{line: 1, handler: 1, share: 1}}
	handlers, inGo, none := &loop{name: "handlers", entries: hot}, &loop{name: "go", entries: hot, goShare: 0.5}, &loop{name: "none"}
	for _, c := range []struct {
		name         string
		loops        []*loop
		native       bool
		keep, unseen int
		want         string
	}{
		{"all", []*loop{handlers, inGo}, false, 2, 0, ""},
		{"one unseen", []*loop{handlers, none}, false, 1, 1, ""},
		{"the handlers alone", []*loop{handlers, inGo, none}, true, 1, 1, ""},
		{"none seen", []*loop{none, none}, false, 0, 2, "no loop was seen"},
		{"none of the handlers alone", []*loop{inGo, none}, true, 0, 1, "no loop is of the native handlers alone"},
	} {
		keep, unseen, err := counted(c.loops, c.native, goMost)
		if len(keep) != c.keep || len(unseen) != c.unseen || (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %d loops, unseen %v, %v", c.name, len(keep), unseen, err)
		}
	}
}

// Lines before few handlers are looked for too, where no such lines empty the
// full set and all of them are drawn anew: one loop's entries are of one handler,
// which moves them together.
func TestPadsBeforeFewHandlers(t *testing.T) {
	t.Parallel()
	stays, apart := &loop{name: "stays"}, &loop{name: "apart"}
	for range fullSet {
		stays.entries = append(stays.entries, entry{line: 5, handler: 3, share: 0.1})
	}
	for i := range fullSet {
		apart.entries = append(apart.entries, entry{line: 9, handler: 2 + i/4, share: 0.1})
	}
	for most := 1; most <= 3; most++ {
		findPads([]*loop{stays, apart}, []string{"a", "b", "c", "d"}, most)
	}
}
