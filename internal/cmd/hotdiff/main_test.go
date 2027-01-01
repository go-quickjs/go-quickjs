package main

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	out := []byte("TEXT example.com/internal/vm.(*Runtime).f(SB) f.go\n" +
		"  f.go:1\t0x1000\t\t48\t\tMOVQ 0x18(SP), CX\t\n" +
		"  f.go:2\t0x1004\t\t90\t\tNOPL\t\n" +
		"  f.go:3\t0x1005\t\t75\t\tJNE 0x100c\t\n" +
		"  f.go:4\t0x1007\t\t48\t\tLEAQ go:string.*+12(SB), AX\t\n" +
		"  f.go:5\t0x100b\t\t90\t\tNOPL 0(AX)(AX*1)\t\n" +
		"  f.go:6\t0x100c\t\tc3\t\tRET\t\n" +
		"  f.go:6\t0x100d\t\tcc\t\tINT $0x3\t\n")
	want := function{"MOVQ 0x18(SP), CX", "JNE @3", "LEAQ DATA(SB), AX", "RET"}
	bin := parse(out)
	if got := bin.funcs["example.com/internal/vm.(*Runtime).f"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("normalized %q, want %q", got, want)
	}
	if a := bin.addr["example.com/internal/vm.(*Runtime).f"]; a != 0x1000 {
		t.Fatalf("address %#x, want 0x1000", a)
	}
}

// A data address is taken out whichever way objdump writes it: as a symbol
// and an offset, or as the distance from the instruction, before or after
// it. What is not one -- a register's displacement, a constant -- stays.
func TestNormalizeDataAddresses(t *testing.T) {
	t.Parallel()
	parsed := func(lea, cmp, disp string) function {
		out := "TEXT example.com/internal/vm.f(SB) f.go\n" +
			"  f.go:1\t0x1000\t\t48\t\tLEAQ " + lea + ", AX\t\n" +
			"  f.go:2\t0x1007\t\t83\t\tCMPL " + cmp + ", $0x0\t\n" +
			"  f.go:3\t0x100e\t\t48\t\tLEAQ " + disp + "(DX), CX\t\n"
		return parse([]byte(out)).funcs["example.com/internal/vm.f"]
	}
	want := function{"LEAQ DATA(SB), AX", "CMPL DATA(SB), $0x0", "LEAQ 0x1d42f6d(DX), CX"}
	for _, data := range [][2]string{
		{"go:string.*+12(SB)", "runtime.writeBarrier+0(SB)"},
		{"0x1d42f6d(IP)", "0x1c1739f(IP)"},
		{"0x1d437ed(IP)", "-0x1c17(IP)"},
	} {
		if got := parsed(data[0], data[1], "0x1d42f6d"); !reflect.DeepEqual(got, want) {
			t.Errorf("%q normalized %q, want %q", data, got, want)
		}
	}
	if got := parsed("0x1d42f6d(IP)", "0x1c1739f(IP)", "0x1d42f75"); reflect.DeepEqual(got, want) {
		t.Errorf("a register's displacement changed is taken for the same: %q", got)
	}
}

func TestFindABI0(t *testing.T) {
	funcs := map[string]function{
		"example.com/internal/vm.nativeEnter.abi0":     {"RET"},
		"example.com/internal/vm.(*Runtime).nativeRun": {"NOP"},
	}
	if got := find(funcs, "internal/vm.nativeEnter"); !reflect.DeepEqual(got, function{"RET"}) {
		t.Fatalf("assembly function found as %q", got)
	}
	if got := find(funcs, "internal/vm.nativeExit"); got != nil {
		t.Fatalf("absent function found as %q", got)
	}
}

// -parity passes a hot function within its slack at the same offset, and
// fails one placed elsewhere modulo 4 KB, or a hook's slow function past
// its slack.
func TestParityCheck(t *testing.T) {
	fn := func(n int) function {
		f := make(function, n)
		for i := range f {
			f[i] = "NOP"
		}
		return f
	}
	base := &binary{funcs: map[string]function{}, addr: map[string]uint64{}}
	head := &binary{funcs: map[string]function{}, addr: map[string]uint64{}}
	sym := func(name string) string { return "example.com/" + name }
	for i, name := range slices.Concat(hot, parityPlaced, paritySlow) {
		base.funcs[sym(name)], head.funcs[sym(name)] = fn(10), fn(10)
		base.addr[sym(name)] = 0x401000 + uint64(i)*0x40
		head.addr[sym(name)] = 0x801000 + uint64(i)*0x40
	}
	head.funcs[sym("internal/vm.rhCallW")] = fn(10 + parityHotSlack["internal/vm.rhCallW"])
	if lines, failed := parityCheck(base, head, 96); failed {
		t.Fatalf("failed within the slack:\n%s", strings.Join(lines, "\n"))
	}
	head.addr[sym("internal/vm.(*Runtime).runReg")] += 0x20
	if _, failed := parityCheck(base, head, 96); !failed {
		t.Fatal("passed runReg 32 bytes on")
	}
	head.addr[sym("internal/vm.(*Runtime).runReg")] -= 0x20
	base.funcs[sym("internal/vm.rsSub")], head.funcs[sym("internal/vm.rsSub")] = fn(100), fn(197)
	if _, failed := parityCheck(base, head, 96); !failed {
		t.Fatal("passed a slow function 97 instructions longer")
	}
}

// A name that neither build has is a comparison not made, and fails: of the hot set,
// all but what a build may be without, and each of -funcs; and each place -parity
// compares.
func TestInNeitherBuildFails(t *testing.T) {
	t.Parallel()
	build := func(names ...string) *binary {
		b := &binary{funcs: map[string]function{}, addr: map[string]uint64{}}
		for i, n := range names {
			b.funcs["example.com/"+n], b.addr["example.com/"+n] = function{"RET"}, 0x1000+uint64(i)*64
		}
		return b
	}
	without := func(names []string, left ...string) []string {
		return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(left, n) })
	}
	const loop, drive, feedback = "internal/vm.(*Runtime).runReg", "internal/vm.(*Runtime).nativeDrive", "internal/vm.regNativeFeedbackHandlers"
	for _, c := range []struct {
		name   string
		has    []string
		names  []string
		hotSet bool
		failed bool
	}{
		{"all", hot, hot, true, false},
		{"no JIT", without(hot, feedback), hot, true, false},
		{"no native handlers", without(hot, append(nativeHot, feedback)...), hot, true, false},
		{"the loop's name changed", without(hot, loop), hot, true, true},
		{"one of the native dispatcher's changed", without(hot, drive), hot, true, true},
		{"a stripped build", nil, hot, true, true},
		{"-funcs", hot, []string{loop}, false, false},
		{"-funcs of no such function", hot, []string{loop, "internal/vm.runRge"}, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var out strings.Builder
			if failed := compare(&out, build(c.has...), build(c.has...), c.names, c.hotSet); failed != c.failed {
				t.Errorf("failed: %v, want %v\n%s", failed, c.failed, &out)
			}
		})
	}
	whole := slices.Concat(hot, parityPlaced, paritySlow)
	for _, n := range []string{loop, parityPlaced[0], paritySlow[0]} {
		if lines, failed := parityCheck(build(without(whole, n)...), build(without(whole, n)...), 96); !failed {
			t.Errorf("-parity passed with %s in neither build:\n%s", n, strings.Join(lines, "\n"))
		}
	}
}

// A generic function's symbol has a space where its type argument has one.
func TestParseNamesWithSpaces(t *testing.T) {
	t.Parallel()
	bin := parse([]byte("TEXT example.com/internal/vm.f(SB) f.go\n" +
		"  f.go:1\t0x1000\t\tc3\tRET\n" +
		"TEXT example.com/internal/vm.g[go.shape.struct {}](SB) g.go\n" +
		"  g.go:1\t0x1040\t\t90\tINCQ AX\n" +
		"  g.go:2\t0x1041\t\tc3\tRET\n"))
	if got := find(bin.funcs, "internal/vm.g[go.shape.struct {}]"); len(got) != 2 {
		t.Errorf("g is %q", got)
	}
	if got := find(bin.funcs, "internal/vm.f"); len(got) != 1 {
		t.Errorf("f is %q, with g's instructions", got)
	}
}
