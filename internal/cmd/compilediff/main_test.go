package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

const script = "var g = 1;\nfunction sum(n) {\n  let s = `a\\n${n}`;\n  return () => s + g + 1.5;\n}\nsum(2);\n"

func write(t *testing.T, name, text string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "root")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func show(t *testing.T, dir string, o options) string {
	t.Helper()
	var out strings.Builder
	o.file = "root/a.js"
	if o.modes == "" {
		o.modes = strings.Join(allModes, ",")
	}
	if err := showFile(&out, []string{dir}, o); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// TestOutputIsWhole pins that the output has every field of a function,
// the instructions' positions and the line table's answers, and that a
// rejected program's error is exact.
func TestOutputIsWhole(t *testing.T) {
	got := show(t, write(t, "a.js", script), options{modes: "script,debug"})
	v := reflect.TypeFor[bytecode.Function]()
	for i := range v.NumField() {
		name := v.Field(i).Name
		if name == "Code" || name == "Constants" {
			// Listed in their own forms.
			continue
		}
		if !strings.Contains(got, "\n"+name+": ") {
			t.Errorf("no field %s", name)
		}
	}
	r := reflect.TypeFor[bytecode.RegCode]()
	for i := range r.NumField() {
		if name := r.Field(i).Name; name != "Code" && !strings.Contains(got, "\nreg "+name+": ") {
			t.Errorf("no register code's field %s", name)
		}
	}
	for _, want := range []string{
		"=== root/a.js mode script variant 0\n", "=== root/a.js mode debug variant 0\n",
		"function main/0 sum\n", " debug r0", " @", "const ", "lines 0:0 1:1 2:1 3:1 ",
		"Debug: & {",
		// The register code of the arrow, compiled as its first call
		// would, an instruction a line.
		"\nReg: <nil>\nr    0 ", " get_upval ", "\nreg Lines: [",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	got = show(t, write(t, "a.js", "let a; let a;\n1 +\n"), options{modes: "script"})
	if want := `error *parser.Error &parser.Error{Msg:"unexpected end of input"`; !strings.Contains(got, want) {
		t.Errorf("no %q in\n%s", want, got)
	}
}

// TestRegOutputIsWhole pins that a difference in any field of a
// function's register code shows in the output, and so in a dump's hash.
func TestRegOutputIsWhole(t *testing.T) {
	m, err := modeOf("script")
	if err != nil {
		t.Fatal(err)
	}
	write := func(res result) string {
		var b strings.Builder
		d := writer{w: &b, seen: map[uintptr]int{}}
		d.result(res, script)
		return b.String()
	}
	res := compile("a.js", script, m)
	if res.fn == nil {
		t.Fatal(res.err)
	}
	sum := res.fn.Constants[0].Fn
	rc := sum.RegCompiled()
	if rc == nil {
		t.Fatal("sum has no register code")
	}
	base := write(res)
	v := reflect.ValueOf(rc).Elem()
	plant := func(name string, change func(f reflect.Value)) {
		f := v.FieldByName(name)
		saved := reflect.New(f.Type()).Elem()
		saved.Set(f)
		change(f)
		if write(res) == base {
			t.Errorf("a change of %s does not show", name)
		}
		f.Set(saved)
	}
	for i := range v.NumField() {
		name := v.Type().Field(i).Name
		if name == "kept" {
			continue // a sum of the others' sizes, made when a runtime asks for it
		}
		plant(name, func(f reflect.Value) {
			switch f.Kind() {
			case reflect.Slice:
				f.Set(reflect.Append(f, reflect.New(f.Type().Elem()).Elem()))
			case reflect.Int, reflect.Int32:
				f.SetInt(f.Int() + 1)
			case reflect.Uint8, reflect.Uint32:
				f.SetUint(f.Uint() + 1)
			case reflect.Bool:
				f.SetBool(!f.Bool())
			case reflect.Pointer:
				if f.IsNil() {
					f.Set(reflect.New(f.Type().Elem()))
				} else {
					f.SetZero()
				}
			default:
				t.Fatalf("no change planted in %s, a %v", name, f.Kind())
			}
		})
	}
	// An operand of an instruction, and an element of a table.
	plant("Code", func(f reflect.Value) {
		c := slices.Clone(rc.Code)
		c[len(c)-1] ^= 1 << 32
		f.Set(reflect.ValueOf(c))
	})
	plant("Lines", func(f reflect.Value) {
		c := slices.Clone(rc.Lines)
		c[0].Pos++
		f.Set(reflect.ValueOf(c))
	})
	if write(res) != base {
		t.Fatal("the output changed with nothing planted")
	}
	// A refusal shows by its reason, and so does a panic.
	refusals.Store(sum, "planted")
	if write(res) == base {
		t.Error("a refusal does not show")
	}
	res.regPanics = map[*bytecode.Function]string{sum: "planted"}
	if write(res) == base {
		t.Error("a panic does not show")
	}
}

// TestDumpIsStable pins that two runs agree, that a change of a constant
// shows, and that mutations are the same from run to run.
func TestDumpIsStable(t *testing.T) {
	dump := func(dir string) []byte {
		var out bytes.Buffer
		o := options{mutants: 5, mutmax: 1 << 20, modes: strings.Join(allModes, ",")}
		if err := dumpAll(&out, io.Discard, []string{dir}, o); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	dir := write(t, "a.js", script)
	a, b := dump(dir), dump(dir)
	if len(diffDumps(a, b)) != 0 {
		t.Errorf("two runs differ:\n%s\n%s", a, b)
	}
	c := dump(write(t, "a.js", strings.Replace(script, "1.5", "2.5", 1)))
	if d := diffDumps(a, c); len(d) != 1 || d[0] != "root/a.js" {
		t.Errorf("diffDumps = %v", d)
	}
	r, s := rand.New(rand.NewPCG(1, 2)), rand.New(rand.NewPCG(1, 2))
	if x, y := mutate(script, r), mutate(script, s); x != y {
		t.Errorf("mutations differ: %q, %q", x, y)
	}
}

// TestFirstDifference pins that a difference is reported by compile,
// function and line.
func TestFirstDifference(t *testing.T) {
	a := show(t, write(t, "a.js", script), options{modes: "script"})
	b := show(t, write(t, "a.js", strings.Replace(script, "1.5", "2.5", 1)), options{modes: "script"})
	got := firstDifference(a, b)
	for _, want := range []string{"in === root/a.js mode script variant 0\n", "in function main/0 sum\n", "base:   Text: ", "change: Text: "} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if got := firstDifference(a, a); got != "no difference\n" {
		t.Errorf("firstDifference(a, a) = %q", got)
	}
}

// TestNativeCompare pins what native takes for the same: code that differs
// in addresses alone, in amd64's words and arm64's movz and movk.
func TestNativeCompare(t *testing.T) {
	addr := func(v uint64) []byte { return binary.LittleEndian.AppendUint64([]byte{0x48, 0xb8}, v) }
	inst := func(vs ...uint32) []byte {
		var b []byte
		for _, v := range vs {
			b = binary.LittleEndian.AppendUint32(b, v)
		}
		return b
	}
	arm := func(vs ...uint32) nativeRecord {
		b := inst(vs...)
		return nativeRecord{Arch: "arm64", Bytes: b, Text: len(b)}
	}
	word := func(v uint64) []byte { return binary.LittleEndian.AppendUint64(nil, v) }
	// pool is amd64's code with its constants where they are now: 13
	// bytes of instructions, padded to 16, then the 8-byte words.
	pool := func(v uint64) nativeRecord {
		b := append([]byte{0x90}, addr(0xc000111111)...)
		b = append(b, 0x90, 0x90)
		b = append(append(b, 0x0f, 0x1f, 0), word(v)...)
		return nativeRecord{Bytes: b, Text: 13}
	}
	// armTable is arm64's code with a table of a word, its text padded
	// with a NOP to a multiple of 8 bytes.
	armTable := func(v uint64) nativeRecord {
		b := append(inst(0x91000421, 0xD503201F), word(v)...)
		return nativeRecord{Arch: "arm64", Bytes: b, Text: 8}
	}
	const movz, movk, high = 0xD2800000, 0xF2A00000, 0xF2C00000
	for _, tc := range []struct {
		name string
		p, q nativeRecord
		same bool
	}{
		{"address", nativeRecord{Bytes: addr(0xc000123456), Text: 10}, nativeRecord{Bytes: addr(0xc000654321), Text: 10}, true},
		{"constant", nativeRecord{Bytes: addr(7), Text: 10}, nativeRecord{Bytes: addr(8), Text: 10}, false},
		{"pool's address", pool(0xc000123456), pool(0xc000654321), true},
		{"pool's constant", pool(7), pool(8), false},
		{"unaligned pool's address", nativeRecord{Bytes: append([]byte{0x90, 0x90, 0x90}, word(0xc000123456)...), Text: 3},
			nativeRecord{Bytes: append([]byte{0x90, 0x90, 0x90}, word(0xc000654321)...), Text: 3}, true},
		{"arm64 table's address", armTable(0xc000123456), armTable(0xc000654321), true},
		{"arm64 table's constant", armTable(7), armTable(8), false},
		{"not a movabs", nativeRecord{Bytes: append([]byte{0x90, 0x90}, addr(0xc000123456)[2:]...), Text: 10},
			nativeRecord{Bytes: append([]byte{0x90, 0x90}, addr(0xc000654321)[2:]...), Text: 10}, false},
		{"length", nativeRecord{Bytes: []byte{1}}, nativeRecord{Bytes: []byte{1, 2}}, false},
		{"listing", nativeRecord{Listing: "v1 = 0x123456 + 1"}, nativeRecord{Listing: "v1 = 0x654321 + 2"}, false},
		{"listing's address", nativeRecord{Listing: "v1 = 0x123456"}, nativeRecord{Listing: "v1 = 0x654321"}, true},
		{"states", nativeRecord{States: "a"}, nativeRecord{States: "b"}, false},
		{"another compile", nativeRecord{Name: "f"}, nativeRecord{Name: "g"}, false},
		{"arm64 address", arm(movz|5<<5|1, movk|6<<5|1, high|1<<5|1), arm(movz|5<<5|1, high|1<<5|1, 0x91000421), false},
		{"arm64 address's halves", arm(movz|5<<5|1, movk|6<<5|1, high|1<<5|1), arm(movz|7<<5|1, movk|8<<5|1, high|1<<5|1), true},
		{"arm64 address's length", arm(0x14000004, movz|5<<5|1, movk|6<<5|1, high|1<<5|1, 0x91000421), arm(0x14000003, 0xD2A00000|6<<5|1, high|1<<5|1, 0x91000421), true},
		{"arm64 register", arm(movz | 5<<5 | 1), arm(movz | 5<<5 | 2), false},
		{"arm64 constant", arm(movz | 5<<5 | 1), arm(movz | 6<<5 | 1), false},
		{"a compare's constant", nativeRecord{Bytes: []byte{0x41, 0x81, 0xfb, 0x94, 0, 0, 0}, Text: 7}, nativeRecord{Bytes: []byte{0x41, 0x81, 0xfb, 0x9f, 0, 0, 0}, Text: 7}, false},
		{"arm64 compare's constant", arm(0x7102521F), arm(0x71027E1F), false},
		{"arm64 instruction", arm(0x91000421), arm(0x91000821), false},
		{"arm64 branch", arm(0x14000002, 0x91000421, 0x91000821), arm(0x14000001, 0x91000421, 0x91000821), false},
	} {
		if got := differs(&tc.p, &tc.q); (got == "") != tc.same {
			t.Errorf("%s: differs = %q", tc.name, got)
		}
	}
}
