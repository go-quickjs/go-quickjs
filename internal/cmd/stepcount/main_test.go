package main

import (
	"strings"
	"testing"
)

const symbols = `  401000 T example.com/m/vm.run
  401100 t example.com/m/vm.(*loop).run
  401200 T example.com/m/vm.rerun
  501000 D example.com/m/vm.table
         U puts
  401300 T example.com/m/vm.only[go.shape.int,go.shape.string]
  401400 T example.com/m/heap.only[go.shape.int, go.shape.string]
`

func TestFind(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ at, addr, err string }{
		{at: "vm.run", addr: "0x401000"},
		{at: "(*loop).run", addr: "0x401100"},
		{at: "example.com/m/vm.rerun", addr: "0x401200"},
		{at: "rerun", addr: "0x401200"},
		{at: "heap.only[go.shape.int, go.shape.string]", addr: "0x401400"},
		{at: "run", err: `"run" names 2 functions: example.com/m/vm.run, example.com/m/vm.(*loop).run`},
		{at: "table", err: `no function's symbol ends in "table" (one the compiler inlined everywhere has none)`},
	} {
		addr, err := find([]byte(symbols), c.at)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if addr != c.addr || got != c.err {
			t.Errorf("find(%q) = %q, %q; want %q, %q", c.at, addr, got, c.addr, c.err)
		}
	}
}

func TestTable(t *testing.T) {
	t.Parallel()
	a, err := parse([]byte("100 4 vm.run\n50 2 vm.get[int, string]\n10 1 vm.gone\n"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := parse([]byte("100 4 vm.run\n25 2 vm.get[int, string]\n5 1 vm.new\n"))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	printTable(&out, []string{"/tmp/a", "/tmp/b"}, []*count{a, b}, 5, 3)
	want := `instructions a turn (counted, not timed), and 64-byte lines of code
     a  lines     b  lines  change   function
  32.0      7  26.0      7    -6.0   (all)
  10.0      2   5.0      2    -5.0   vm.get[int, string]
   2.0      1   0.0      0    -2.0   vm.gone
   0.0      0   1.0      1    +1.0   vm.new
and 1 more functions (-top 0 prints all)
`
	if out.String() != want {
		t.Errorf("the table is\n%swant\n%s", out.String(), want)
	}
	if _, err := parse([]byte("no count here")); err == nil {
		t.Error("a line without a count was read")
	}
}
