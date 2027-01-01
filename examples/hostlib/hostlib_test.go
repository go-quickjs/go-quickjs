package hostlib_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"example.com/hostlib"
	quickjs "github.com/go-quickjs/go-quickjs"
)

const program = `
	import {repeat, readFile} from "hostlib";
	console.log("repeat", [...repeat(new Uint8Array([1, 2]), 3)]);
	try { repeat("no bytes", 1) } catch (e) { console.log(e) }
	try { repeat(new Uint8Array(1), -1) } catch (e) { console.log(e) }
	const file = await readFile("a.txt");
	console.log(file instanceof Uint8Array, String.fromCharCode(...file));
	file[0] = 65;
	console.log("a move", file.buffer.transfer().byteLength, file.length);
	await readFile("b.txt").catch(e => console.log(e));
`

const answers = `repeat [1,2,1,2,1,2]
TypeError: repeat takes an ArrayBuffer or a view of one
RangeError: repeat cannot make -1 copies
true abc
a move 3 0
Error: no file b.txt
`

func read(_ context.Context, name string) ([]byte, error) {
	if name != "a.txt" {
		return nil, fmt.Errorf("no file %s", name)
	}
	return []byte("abc"), nil
}

// A program has the same answers in every kind of runtime.
func TestLibrary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		opts []quickjs.Option
	}{
		{"plain", nil},
		{"with a debugger", []quickjs.Option{quickjs.WithDebugger()}},
		{"with a memory limit", []quickjs.Option{quickjs.WithMemoryLimit(16 << 20)}},
		{"as Node", []quickjs.Option{quickjs.WithNodeQuirks()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New(tc.opts...)
			defer rt.Close()
			var out strings.Builder
			if err := hostlib.Install(rt, hostlib.Config{Out: &out, Read: read}); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.EvalModule("main.js", program); err != nil {
				t.Fatal(err)
			}
			if err := hostlib.Run(t.Context(), rt); err != nil {
				t.Fatal(err)
			}
			if out.String() != answers {
				t.Errorf("the program wrote\n%swant\n%s", out.String(), answers)
			}
		})
	}
}

// What a script asks for past its limit is refused before it is made, and ends
// the script, which cannot catch it. The runtime goes on.
func TestMemoryLimit(t *testing.T) {
	t.Parallel()
	rt := quickjs.New(quickjs.WithMemoryLimit(16 << 20))
	defer rt.Close()
	var out strings.Builder
	if err := hostlib.Install(rt, hostlib.Config{Out: &out}); err != nil {
		t.Fatal(err)
	}
	// 2 TB: made before it is asked for, it would end the process.
	_, err := rt.EvalModule("main.js", `
		import {repeat} from "hostlib";
		try { repeat(new Uint8Array(1 << 20), 1 << 21) } catch (e) { console.log("caught", e) }
		console.log("went on");`)
	if !errors.Is(err, quickjs.ErrMemoryLimit) || out.String() != "" {
		t.Fatalf("the script ended with %v and wrote %q, want ErrMemoryLimit and nothing", err, out.String())
	}
	if v, err := rt.Eval(`1 + 1`); err != nil || v.Int() != 2 {
		t.Fatalf("the next script gave %v, %v", v, err)
	}
}

func TestClosedRuntime(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	rt.Close()
	if err := hostlib.Install(rt, hostlib.Config{}); !errors.Is(err, quickjs.ErrClosed) {
		t.Fatalf("Install in a closed runtime gave %v, want ErrClosed", err)
	}
}
