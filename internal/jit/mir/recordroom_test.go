package mir

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// An exit that writes the frame itself lists its records in the context,
// which has room for abi.MaxRecords: code with one of more is refused
// (recordRoom), not made to write past them. An exit Go writes the frame
// of, by its description, lists none, and has any number of values. Every
// exit of the VM's code is described but one with a value where no
// description can say, which no program is known to make: here the
// descriptions are off (Options.TableExits).
func TestExitRecordRoom(t *testing.T) {
	t.Parallel()
	compile := func(arch string, n int, described bool) error {
		var b strings.Builder
		b.WriteString("function f(a, o) {")
		for i := range n {
			fmt.Fprintf(&b, "var v%d = (a + %d) | 0;", i, i)
		}
		b.WriteString("var s = o * 2;")
		for i := range n {
			fmt.Fprintf(&b, "s = (s + v%d) | 0;", i)
		}
		b.WriteString("return s }")
		opts := Settings()
		opts.TableExits = described
		compile := CompileAMD64In
		if arch == "arm64" {
			compile = CompileARM64In
		}
		code, err := compile(new(Workspace), callStateFunc(t, b.String()), abi.Encoding{ValueSize: 16, StoreRef: 1, CallGo: 1}, opts)
		if (code == nil) != (err != nil) {
			t.Fatalf("%s: %d values: code %v and error %v", arch, n, code, err)
		}
		return err
	}
	for _, arch := range []string{"amd64", "arm64"} {
		for _, n := range []int{300, 340} {
			if err := compile(arch, n, true); err != nil {
				t.Errorf("%s: %d values, described: %v", arch, n, err)
			}
		}
		if err := compile(arch, 300, false); err != nil {
			t.Errorf("%s: 300 values, written by the code: %v", arch, err)
		}
		if err := compile(arch, 340, false); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "more records than the context has room for") {
			t.Errorf("%s: 340 values, written by the code: %v, want a refusal for its records", arch, err)
		}
	}
}
