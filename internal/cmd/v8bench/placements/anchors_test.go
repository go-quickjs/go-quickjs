package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The pads add nothing to the zeroed data, where the Go runtime's hot
// variables are, and to the initialized data before it a multiple of 64
// bytes and the placement's phase.
func TestPadsAddNoZeroedData(t *testing.T) {
	t.Parallel()
	for _, arch := range []string{"amd64", "arm64"} {
		for _, data := range []int{0, 32, 64} {
			t.Run(fmt.Sprintf("%s/%d", arch, data), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				args := []string{"build", "-o", "pads", "main.go"}
				for p := range nPads {
					name := fmt.Sprintf("pad%d.go", p)
					body := strings.Replace(string(padFile(p, 3, data)), "package vm", "package main", 1)
					if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
					args = append(args, name)
				}
				if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command("go", args...)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("build the pads: %v\n%s", err, output)
				}
				nm, err := exec.Command("go", "tool", "nm", "-size", filepath.Join(dir, "pads")).Output()
				if err != nil {
					t.Fatal(err)
				}
				size := 0
				for _, line := range strings.Split(string(nm), "\n") {
					var addr uint64
					var n int
					var kind, name string
					if _, err := fmt.Sscanf(line, "%x %d %s %s", &addr, &n, &kind, &name); err != nil || !strings.HasPrefix(name, "main.pad") {
						continue
					}
					switch kind {
					case "B", "b":
						t.Errorf("%s is %d bytes of zeroed data", name, n)
					case "D", "d":
						if name == "main.padData" {
							size = n
						}
					}
				}
				if size != padDataBase+data {
					t.Errorf("padData is %d bytes, want %d", size, padDataBase+data)
				}
			})
		}
	}
}

// lockText is a layout lock of two code anchors before the pads, between
// and after them, the assembly's, a generic function's and two variables.
const lockText = `# comment
toolchain go1.0
config linux/amd64 jit
anchor A  0x00100 @0x401100 example.com/before.f
anchor QQ 0x00200 @0x402200 github.com/go-quickjs/go-quickjs/internal/vm.mid[go.shape.struct {}]
anchor D  0x00e00 @0x404e00 github.com/go-quickjs/go-quickjs/internal/vm.last
anchor H  0x00a40 @0x405a40 github.com/go-quickjs/go-quickjs/internal/vm.regNativeHandlers.abi0
anchor DH 0x000 runtime.mheap_
anchor DW 0x010 runtime.writeBarrier
`

// placedBuild is nm's output of a build of lockText's anchors at placement
// n, the pads' init 96 bytes, with each symbol of moved that many bytes on.
func placedBuild(n int, moved map[string]int) string {
	const vm = "github.com/go-quickjs/go-quickjs/internal/vm."
	var b strings.Builder
	put := func(at int, kind, name string) {
		fmt.Fprintf(&b, "%x %s %s\n", at+moved[strings.TrimPrefix(name, vm)], kind, name)
	}
	put(0x401100, "T", "example.com/before.f")
	// The first pad and its init before mid, the others before last, and
	// the closures' before the assembly.
	put(0x402000, "T", vm+"init.7")
	at := 0x402000 + 96
	for i := range 3 {
		put(at, "T", fmt.Sprintf("%spadF%d_%d", vm, order[0], i))
		at += 32
	}
	put(0x402200+96+3*32, "T", vm+"mid[go.shape.struct {}]")
	at = 0x403000
	shift := 96 + 3*32
	for _, p := range order[1 : nPads-1] {
		for i := range 5 {
			put(at, "T", fmt.Sprintf("%spadF%d_%d", vm, p, i))
			at += 32
		}
		shift += 5 * 32
	}
	put(0x404e00+shift, "T", vm+"last")
	shift += 64 * ((n*37 + closurePad*11) % 32)
	if (0xa40+shift)/32%2 != design(n)[closurePad] {
		shift += 32
	}
	put(0x405a40+shift, "T", vm+"regNativeHandlers.abi0")
	put(0x500000+dataPhase(n), "B", "runtime.mheap_")
	put(0x500110+dataPhase(n), "B", "runtime.writeBarrier")
	b.WriteString("         U libc.symbol\n")
	return b.String()
}

// placed is placedBuild's layout.
func placed(t *testing.T, n int, moved map[string]int) layout {
	t.Helper()
	l, err := parseLayout([]byte(placedBuild(n, moved)))
	if err != nil {
		t.Fatal(err)
	}
	l.toolchain, l.config = "go1.0", "linux/amd64 jit"
	return l
}

// A build with an anchor off its target is refused at every placement, the
// anchor and its distance named, and one moved by the placement's pads and
// phase alone is not.
func TestAnchorsOffTargetRefused(t *testing.T) {
	t.Parallel()
	k, err := parseLock([]byte(lockText))
	if err != nil {
		t.Fatal(err)
	}
	for n := range 8 {
		if note, err := checkLock(k, placed(t, n, nil), "build", n); err != nil || note != "" {
			t.Errorf("placement %d, every anchor where it is to be: %q, %v", n, note, err)
		}
		for name, by := range map[string]int{
			"runtime.writeBarrier": 16, "runtime.mheap_": -16, "last": 32, "mid[go.shape.struct {}]": -64,
			"regNativeHandlers.abi0": 64, "example.com/before.f": 1024,
		} {
			_, err := checkLock(k, placed(t, n, map[string]int{name: by}), "build", n)
			if err == nil || strings.Count(err.Error(), "\n") != 1 || !strings.Contains(err.Error(), name+" is at ") || !strings.HasSuffix(err.Error(), fmt.Sprintf(": %+d", by)) {
				t.Errorf("placement %d, %s %+d bytes away: %v", n, name, by, err)
			}
		}
		l := placed(t, n, nil)
		delete(l.syms, "runtime.mheap_")
		if _, err := checkLock(k, l, "build", n); err == nil || !strings.Contains(err.Error(), "runtime.mheap_ is not in the build") {
			t.Errorf("placement %d, a build without an anchor: %v", n, err)
		}
	}
	// What the lock has no targets for is said, not refused.
	l := placed(t, 0, map[string]int{"last": 32})
	l.toolchain = "go1.1"
	if note, err := checkLock(k, l, "build", 0); err != nil || !strings.Contains(note, "no targets for linux/amd64 jit with go1.1") {
		t.Errorf("another toolchain's build: %q, %v", note, err)
	}
}

// The pads' own data is made 32 bytes more where the build of the pads with no
// function has every variable of the lock half a line off, by which the second
// build has them in place; where one is not off, or by another distance, the
// data stays as it is, for checkLock to name what is off.
func TestDataPadMadeUp(t *testing.T) {
	t.Parallel()
	k, err := parseLock([]byte(lockText))
	if err != nil {
		t.Fatal(err)
	}
	for n := range 8 {
		for _, c := range []struct{ heap, barrier, want int }{
			{0, 0, 0}, {32, 32, 32}, {-32, 32, 32}, {96, 32, 32}, {64, 0, 0}, {32, 0, 0}, {0, 32, 0}, {16, 16, 0}, {-16, -16, 0}, {48, 48, 0},
		} {
			moved := map[string]int{"runtime.mheap_": c.heap, "runtime.writeBarrier": c.barrier}
			got := dataShort(k, placed(t, n, moved), n)
			if got != c.want {
				t.Errorf("placement %d, the variables %d and %d bytes off: %d more, want %d", n, c.heap, c.barrier, got, c.want)
			}
			moved["runtime.mheap_"] += got
			moved["runtime.writeBarrier"] += got
			if _, err := checkLock(k, placed(t, n, moved), "build", n); (err == nil) != (c.want == 32 || c.heap%64 == 0 && c.barrier%64 == 0) {
				t.Errorf("placement %d, the variables %d and %d bytes off, with %d more: %v", n, c.heap, c.barrier, got, err)
			}
		}
		// Nothing is made up by a lock of another toolchain, nor without a
		// variable to go by.
		l := placed(t, n, map[string]int{"runtime.mheap_": 32, "runtime.writeBarrier": 32})
		l.toolchain = "go1.1"
		if got := dataShort(k, l, n); got != 0 {
			t.Errorf("placement %d, another toolchain: %d more, want none", n, got)
		}
		l.toolchain, l.config = "go1.0", "linux/amd64 plain"
		if got := dataShort(k, l, n); got != 0 {
			t.Errorf("placement %d, a configuration the lock has not: %d more, want none", n, got)
		}
	}
}

// Two builds with an anchor at different places are named so, a variable's
// modulo 64 and code's modulo 4,096, and an anchor one lacks is not.
func TestAnchorsApart(t *testing.T) {
	t.Parallel()
	k, err := parseLock([]byte(lockText))
	if err != nil {
		t.Fatal(err)
	}
	if got := apart(placed(t, 3, nil), placed(t, 3, map[string]int{"last": 4096, "runtime.mheap_": 64}), k.all()); len(got) != 0 {
		t.Errorf("builds alike modulo the spans: %q", got)
	}
	got := apart(placed(t, 0, nil), placed(t, 0, map[string]int{"last": 64, "runtime.writeBarrier": 16}), k.all())
	if len(got) != 2 || !strings.HasSuffix(got[0], "internal/vm.last is at 0x140 and 0x180 mod 4096: +64") || got[1] != "runtime.writeBarrier is at 0x10 and 0x20 mod 64: +16" {
		t.Errorf("two anchors apart: %q", got)
	}
	l := placed(t, 0, nil)
	delete(l.syms, "runtime.mheap_")
	if got := apart(placed(t, 0, nil), l, k.all()); len(got) != 0 {
		t.Errorf("an anchor one build lacks: %q", got)
	}
}

// The layout lock's own file is read whole: the Go runtime's five hot
// variables in each configuration, and package vm's code.
func TestLockFileRead(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", filepath.FromSlash(lockPath)))
	if err != nil {
		t.Fatal(err)
	}
	k, err := parseLock(b)
	if err != nil {
		t.Fatal(err)
	}
	if k.toolchain == "" || len(k.configs) != 8 {
		t.Errorf("toolchain %q, %d configurations, want 8", k.toolchain, len(k.configs))
	}
	for config, as := range k.configs {
		data, native := 0, false
		for _, a := range as {
			if a.data {
				data++
			}
			native = native || strings.HasSuffix(a.name, "/internal/vm."+targets[closurePad])
		}
		if data != 5 || !native {
			t.Errorf("%s: %d variables, want 5; the native handlers %v", config, data, native)
		}
	}
}
