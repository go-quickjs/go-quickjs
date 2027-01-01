//go:build quickjs_wasm

package wasmjs_test

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
	"github.com/go-quickjs/go-quickjs/stdlib"
	"github.com/go-quickjs/go-quickjs/wasm/wasmjs"
)

// bytesSetup makes a memory m of each kind, an instance that grows it, and what is asked for
// its bytes.
const bytesSetup = `
	var kind = %q, m = kind.startsWith("shared") ? new WebAssembly.Memory({initial: 1, maximum: 4, shared: true})
		: kind.startsWith("unbounded") ? new WebAssembly.Memory({initial: 1}) : new WebAssembly.Memory({initial: 1, maximum: 4});
	var of = () => kind.endsWith("typed array") ? new Uint8Array(m.buffer) : kind.endsWith("DataView") ? new DataView(m.buffer)
		: kind.endsWith("resizable") ? m.toResizableBuffer() : m.buffer;`

var bytesKinds = []string{
	"buffer", "typed array", "DataView", "resizable", "unbounded buffer",
	"shared buffer", "shared typed array", "shared DataView", "shared resizable",
}

// bytesEnds are what becomes of the value the bytes were asked of, and how many memories and
// values are held for afterwards.
var bytesEnds = []struct {
	name             string
	end              func(rt *quickjs.Runtime, v quickjs.Value)
	memories, values int
	readable         bool // the bytes are the host's yet
}{
	{"kept", func(rt *quickjs.Runtime, v quickjs.Value) {}, 1, 1, true},
	{"dropped by the script", func(rt *quickjs.Runtime, v quickjs.Value) { rt.Eval(`m = undefined`) }, 1, 1, true},
	{"grown", func(rt *quickjs.Runtime, v quickjs.Value) { rt.Eval(`m.grow(2); m = undefined`) }, 1, 1, true},
	{"grown, then released", func(rt *quickjs.Runtime, v quickjs.Value) { rt.Eval(`m.grow(2); m = undefined`); v.Release() }, 0, 0, false},
	{"released", func(rt *quickjs.Runtime, v quickjs.Value) { rt.Eval(`m = undefined`); v.Release() }, 0, 0, false},
	{"closed", func(rt *quickjs.Runtime, v quickjs.Value) { rt.Close() }, 0, 0, false},
	{"closed by its script", func(rt *quickjs.Runtime, v quickjs.Value) {
		rt.Set("close", func() { rt.Close() })
		rt.Eval(`close()`)
	}, 0, 0, false},
	{"released, then closed", func(rt *quickjs.Runtime, v quickjs.Value) { v.Release(); rt.Close() }, 0, 0, false},
	{"closed, then released", func(rt *quickjs.Runtime, v quickjs.Value) { rt.Close(); v.Release() }, 0, 0, false},
}

// TestBytesOfAMemory: the bytes that a host is given of a WebAssembly memory, of its buffer or
// a view of it, stay where they are, for the host to read and to write, until it releases the
// Value or closes the runtime: also once it has dropped the Value, and the script the memory or
// the buffer, which a growth takes away, or the host the runtime, unclosed.
func TestBytesOfAMemory(t *testing.T) {
	t.Parallel()
	for _, kind := range bytesKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			// A process of its own, whose memories and collections are its alone.
			cmd := exec.Command(os.Args[0], "-test.run=^TestBytesOfAMemorysKind$", "-test.count=1", "-test.v")
			cmd.Env = append(os.Environ(), "QUICKJS_TEST_BYTES="+kind)
			if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "all were read") {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
}

// TestBytesOfAMemorysKind is what TestBytesOfAMemory's children run, and nothing in any other
// process.
func TestBytesOfAMemorysKind(t *testing.T) {
	// Serial: forces collections (runtime.GC), in a process of its own.
	kind := os.Getenv("QUICKJS_TEST_BYTES")
	if kind == "" {
		t.Skip("a child of TestBytesOfAMemory's runs it")
	}
	type taken struct {
		how string
		b   []byte
		rt  *quickjs.Runtime
		vm  *vm.Runtime
	}
	var all []taken
	for i, e := range bytesEnds {
		rt := newRuntime(t)
		inner := hostaccess.VM(rt)
		if _, err := rt.Eval(fmt.Sprintf(bytesSetup, kind)); err != nil {
			t.Fatal(err)
		}
		v, err := rt.Eval(`of()`)
		if err != nil {
			t.Fatal(err)
		}
		b, ok := v.Bytes()
		if !ok || len(b) != 65536 {
			t.Fatalf("%s: %d bytes, %t", e.name, len(b), ok)
		}
		for at := range b {
			b[at] = byte(i + 1)
		}
		e.end(rt, v)
		if memories, values := inner.BytesHeld(); memories != e.memories || values != e.values {
			t.Errorf("%s: %d memories are held for %d values, want %d for %d", e.name, memories, values, e.memories, e.values)
		}
		if e.readable {
			all = append(all, taken{e.name, b, rt, inner})
		}
	}
	ofDropped := bytesOfADroppedRuntime(t, kind)
	for range 5 {
		runtime.GC()
		for _, k := range all {
			k.rt.GC()
		}
		time.Sleep(5 * time.Millisecond) // for the cleanups, which Go runs after a cycle
	}
	var others []*quickjs.Runtime // with memories made after those
	for range 4 {
		rt := newRuntime(t)
		if _, err := rt.Eval(fmt.Sprintf(bytesSetup, kind) + `new Uint8Array(m.buffer).fill(99)`); err != nil {
			t.Fatal(err)
		}
		others = append(others, rt)
	}
	for _, k := range all {
		want := k.b[0]
		for at := range k.b {
			if k.b[at] != want || want == 99 || want == 0 {
				t.Fatalf("%s: byte %d is %d, and the first %d", k.how, at, k.b[at], want)
			}
			k.b[at]++
		}
		k.rt.Close()
		if memories, values := k.vm.BytesHeld(); memories != 0 || values != 0 {
			t.Errorf("%s: %d memories are held for %d values once closed", k.how, memories, values)
		}
	}
	for at := range ofDropped {
		if ofDropped[at] != 98 {
			t.Fatalf("runtime dropped: byte %d is %d, want 98", at, ofDropped[at])
		}
	}
	runtime.KeepAlive(others)
	fmt.Println("all were read")
}

// bytesOfADroppedRuntime is the bytes of a memory whose runtime nobody closes and nobody has.
func bytesOfADroppedRuntime(t *testing.T, kind string) []byte {
	rt := quickjs.New()
	if err := wasmjs.Install(rt); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(fmt.Sprintf(bytesSetup, kind) + `new Uint8Array(m.buffer).fill(98)`); err != nil {
		t.Fatal(err)
	}
	v, err := rt.Eval(`of()`)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := v.Bytes()
	return b
}

// TestBytesAreHeldOnce: a memory is held once in a runtime, for as many Values as have asked
// for its bytes: each counts once, whichever copy of it asks and however often, and is taken
// off once. Another runtime holds a shared one for itself, and a runtime a memory that several
// instances have once.
func TestBytesAreHeldOnce(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t)
	inner := hostaccess.VM(rt)
	held := func(rt *vm.Runtime, when string, memories, values int) {
		t.Helper()
		if m, v := rt.BytesHeld(); m != memories || v != values {
			t.Errorf("%s: %d memories are held for %d values, want %d for %d", when, m, v, memories, values)
		}
	}
	value := func(rt *quickjs.Runtime, src string) quickjs.Value {
		t.Helper()
		v, err := rt.Eval(src)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	value(rt, `
		var m = new WebAssembly.Memory({initial: 1, maximum: 4}), other = new WebAssembly.Memory({initial: 1}),
			shared = new WebAssembly.Memory({initial: 1, maximum: 4, shared: true});
		var mod = new WebAssembly.Module(`+watBytes(t, `(module (import "m" "m" (memory 1 4)) (export "m" (memory 0)))`)+`);
		var one = new WebAssembly.Instance(mod, {m: {m}}), two = new WebAssembly.Instance(mod, {m: {m}})`)
	a, b := value(rt, `m.buffer`), value(rt, `m.buffer`)
	held(inner, "none was asked", 0, 0)
	copied := a
	a.Bytes()
	a.Bytes()
	copied.Bytes()
	held(inner, "one Value asked three times", 1, 1)
	b.Bytes()
	held(inner, "a second Value of the same buffer", 1, 2)
	byInstances := []quickjs.Value{value(rt, `one.exports.m.buffer`), value(rt, `new Uint8Array(two.exports.m.buffer, 8, 8)`)}
	for _, v := range byInstances {
		v.Bytes()
	}
	held(inner, "by two instances that import it", 1, 4)
	o := value(rt, `other.buffer`)
	o.Bytes()
	held(inner, "another memory", 2, 5)
	copied.Release()
	a.Release()
	copied.Release()
	held(inner, "one released three times", 2, 4)
	if _, ok := a.Bytes(); ok {
		t.Error("a released value has bytes")
	}
	held(inner, "a released one asked", 2, 4)
	value(rt, `m.grow(1)`)
	b.Bytes() // detached
	for _, v := range append(byInstances, b) {
		v.Release()
	}
	held(inner, "all of one released, the memory grown", 1, 1)
	again := value(rt, `m.buffer`)
	again.Bytes()
	held(inner, "asked anew", 2, 2)
	for _, src := range []string{`new ArrayBuffer(8)`, `new Uint8Array(8)`, `new SharedArrayBuffer(8)`, `({})`, `"text"`, `1`} {
		v := value(rt, src)
		v.Bytes()
		held(inner, src, 2, 2)
		v.Release()
	}

	s := value(rt, `shared.buffer`)
	s.Bytes()
	held(inner, "a shared one", 3, 3)
	worker := newRuntime(t)
	workerVM := hostaccess.VM(worker)
	message, err := rt.Serialize(value(rt, `shared`), nil)
	if err != nil {
		t.Fatal(err)
	}
	sent, err := worker.Deserialize(message, nil)
	if err != nil {
		t.Fatal(err)
	}
	buffer, err := sent.Get("buffer")
	if err != nil {
		t.Fatal(err)
	}
	bytes, _ := buffer.Bytes()
	held(workerVM, "the shared one in another runtime", 1, 1)
	rt.Close()
	held(inner, "closed", 0, 0)
	for range 3 {
		bytes[65535]++
	}
	held(workerVM, "the first runtime closed", 1, 1)
	worker.Close()
	held(workerVM, "the other closed", 0, 0)
}

// TestBytesOfManyValues: a function of the host's that releases its argument leaves nothing held,
// and one that does not a memory, however often it is called.
func TestBytesOfManyValues(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t)
	inner, most := hostaccess.VM(rt), 0
	look := func() {
		memories, _ := inner.BytesHeld()
		most = max(most, memories)
	}
	rt.Set("reads", func(v quickjs.Value) int {
		defer v.Release()
		b, _ := v.Bytes()
		look()
		return len(b)
	})
	rt.Set("forgets", func(v quickjs.Value) int {
		b, _ := v.Bytes()
		look()
		return len(b)
	})
	calls := func(f string) {
		t.Helper()
		if got := eval(t, rt, `{ const m = new WebAssembly.Memory({initial: 1}); let n = 0;
			for (let i = 0; i < 10000; i++) n += `+f+`(new Uint8Array(m.buffer, i, 2)); out = n }`); got != "20000" {
			t.Errorf("%s: %s bytes", f, got)
		}
	}
	calls("reads")
	if memories, values := inner.BytesHeld(); memories != 0 || values != 0 || most != 1 {
		t.Errorf("released: %d memories are held for %d values, and %d at the most, want none and 1", memories, values, most)
	}
	calls("forgets")
	if memories, values := inner.BytesHeld(); memories != 1 || values != 10000 {
		t.Errorf("dropped: %d memories are held for %d values, want 1 for 10000", memories, values)
	}
}

// TestHeldBytesCount: a memory that is held for its bytes counts against the runtime's limit as
// one that a script has, also where no object of it is left; and one released does not.
func TestHeldBytesCount(t *testing.T) {
	t.Parallel()
	for _, releases := range []bool{false, true} {
		rt := newRuntime(t, quickjs.WithMemoryLimit(64<<20))
		rt.Set("read", func(v quickjs.Value) {
			if v.Bytes(); releases {
				v.Release()
			}
		})
		got, err := rt.Eval(`
			let n = 0;
			for (; n < 1000; n++) { read(new WebAssembly.Memory({initial: 16, maximum: 16}).buffer); for (let i = 0; i < 500; i++) n.toString(2) }
			n`)
		if releases && (err != nil || got.Int() != 1000) {
			t.Errorf("released: %v, %v, want 1000 memories made", got, err)
		}
		if memories, _ := hostaccess.VM(rt).BytesHeld(); !releases && (err == nil || memories > 64) {
			t.Errorf("not released: %v, %d memories of 1 MiB held under a limit of 64", err, memories)
		}
	}
}

// TestReleaseOfADetachedBuffer: a Value's memory is found and given back at its release whatever
// has become of the buffer since: detached by a growth or by the memory's next buffer, or
// offered to what would transfer it, which refuses it.
func TestReleaseOfADetachedBuffer(t *testing.T) {
	t.Parallel()
	growing := watBytes(t, `(module (memory (import "m" "m") 1 4) (func (export "grow") (drop (memory.grow (i32.const 1)))))`)
	for _, w := range []struct {
		way      string
		detaches bool
	}{
		{`m.grow(1)`, true},
		{`m.grow(0)`, true},
		{`new WebAssembly.Instance(new WebAssembly.Module(` + growing + `), {m: {m}}).exports.grow()`, true},
		{`m.toResizableBuffer()`, true},
		{`m.toResizableBuffer(); m.toFixedLengthBuffer(); m.grow(1)`, true},
		{`m.buffer.transfer()`, false},
		{`m.buffer.transfer(0)`, false},
		{`m.buffer.transferToFixedLength()`, false},
		{`m.buffer.transferToImmutable()`, false},
		{`structuredClone(m.buffer, {transfer: [m.buffer]})`, false},
		{`new MessageChannel().port1.postMessage(m.buffer, [m.buffer])`, false},
		{`transfer(m.buffer)`, false},
	} {
		rt := newRuntime(t)
		if err := stdlib.Install(rt, stdlib.Config{}); err != nil {
			t.Fatal(err)
		}
		rt.Set("transfer", func(v quickjs.Value) error {
			_, err := rt.Serialize(v, &quickjs.CloneOptions{Transfer: []quickjs.Value{v}})
			return err
		})
		if _, err := rt.Eval(`var m = new WebAssembly.Memory({initial: 1, maximum: 4}), was = m.buffer`); err != nil {
			t.Fatal(err)
		}
		var all []quickjs.Value
		for _, src := range []string{`was`, `new Uint8Array(was)`, `new DataView(was)`} {
			v, err := rt.Eval(src)
			if err != nil {
				t.Fatal(err)
			}
			v.Bytes()
			all = append(all, v)
		}
		want := "refused, detached false"
		if w.detaches {
			want = "done, detached true"
		}
		if got := eval(t, rt, `out = "done"; try { `+w.way+` } catch { out = "refused" } out += ", detached " + was.detached`); got != want {
			t.Errorf("%s: %s, want %s", w.way, got, want)
		}
		inner := hostaccess.VM(rt)
		for i, v := range all {
			if memories, values := inner.BytesHeld(); memories != 1 || values != 3-i {
				t.Errorf("%s: %d memories are held for %d values, want 1 for %d", w.way, memories, values, 3-i)
			}
			v.Release()
		}
		if memories, values := inner.BytesHeld(); memories != 0 || values != 0 {
			t.Errorf("%s: %d memories are held for %d values, all released", w.way, memories, values)
		}
	}
}

// TestStdlibHoldsNoMemory: what reads the bytes of an argument in package stdlib lets go of the
// memory they are in before it returns.
func TestStdlibHoldsNoMemory(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t)
	inner, most := hostaccess.VM(rt), 0
	if err := stdlib.Install(rt, stdlib.Config{FS: &stdlib.FS{Root: t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
	rt.Set("look", func() {
		memories, _ := inner.BytesHeld()
		most = max(most, memories)
	})
	if _, err := rt.EvalModule("main.js", `
		import fs from "fs"; import zlib from "zlib"; import nodeCrypto from "crypto";
		globalThis.out = 0;
		for (let i = 0; i < 200; i++) {
			const bytes = new Uint8Array(new WebAssembly.Memory({initial: 1, maximum: 1}).buffer, 0, 64).fill(97);
			const text = new TextDecoder().decode(bytes);
			const sum = new Uint8Array(await crypto.subtle.digest("SHA-256", bytes)).length;
			fs.writeFileSync("f", bytes);
			const back = zlib.gunzipSync(zlib.gzipSync(bytes)).length;
			const hex = nodeCrypto.createHmac("sha256", bytes).update(bytes).digest("hex").length;
			const keys = nodeCrypto.pbkdf2Sync(bytes, bytes, 1, 8, "sha256").length + nodeCrypto.hkdfSync("sha256", bytes, bytes, bytes, 8).byteLength;
			const blob = structuredClone(new Blob([bytes, bytes])).size;
			fs.appendFileSync("f", bytes);
			await fs.promises.appendFile("f", bytes);
			const packer = new CompressionStream("gzip"), w = packer.writable.getWriter();
			w.write(bytes);
			w.close();
			const packed = (await new Response(packer.readable.pipeThrough(new DecompressionStream("gzip"))).arrayBuffer()).byteLength;
			out += text.length + sum + fs.readFileSync("f").length + back + hex + keys + blob + packed;
			look();
		}`); err != nil {
		t.Fatal(err)
	}
	if got := eval(t, rt, ``); got != fmt.Sprint(200*(64+32+3*64+64+64+16+128+64)) {
		t.Errorf("200 memories: %s", got)
	}
	if memories, _ := inner.BytesHeld(); memories != 0 || most != 0 {
		t.Errorf("stdlib: %d memories are held, %d at the most between, want none", memories, most)
	}
}

// TestBytesOfAScope: the memories whose bytes the values of a scope have asked for are held,
// each once for all of them, until the scope ends, and no longer.
func TestBytesOfAScope(t *testing.T) {
	t.Parallel()
	type host struct {
		rt      *quickjs.Runtime
		s       *quickjs.Scope
		a, b    quickjs.Value
		expects func(when string, memories, values int)
	}
	eval := func(t *testing.T, rt *quickjs.Runtime, src string) quickjs.Value {
		t.Helper()
		v, err := rt.Eval(src)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	bytes := func(t *testing.T, v quickjs.Value, err error) {
		t.Helper()
		if b, ok := v.Bytes(); err != nil || !ok || len(b) != 65536 {
			t.Errorf("%d bytes, %t, %v", len(b), ok, err)
		}
	}
	for _, c := range []struct {
		name string
		run  func(t *testing.T, h host)
	}{
		{"of the one value it was lent", func(t *testing.T, h host) {
			bytes(t, h.s.Value(h.a), nil)
			h.expects("asked", 1, 1)
			h.s.Close()
		}},
		{"which the host released", func(t *testing.T, h host) {
			in := h.s.Value(h.a)
			bytes(t, h.a, nil)
			bytes(t, in, nil)
			h.expects("asked of both", 1, 2)
			h.a.Release()
			h.expects("its own released", 1, 1)
			bytes(t, in, nil)
			h.s.Close()
		}},
		{"of many values of two memories", func(t *testing.T, h host) {
			list := h.s.Value(eval(t, h.rt, `[a, new Uint8Array(a), b, new DataView(b), new Uint8Array(4)]`))
			for range 3 {
				for i := range 4 {
					v, err := list.Index(i)
					bytes(t, v, err)
				}
			}
			own, _ := list.Index(4)
			if b, ok := own.Bytes(); !ok || len(b) != 4 {
				t.Errorf("of its own buffer: %d, %t", len(b), ok)
			}
			h.expects("asked", 2, 2)
			bytes(t, h.b, nil)
			other := h.rt.NewScope()
			bytes(t, other.Value(h.b), nil)
			h.expects("asked by a Value and another scope", 2, 4)
			h.s.Close()
			h.expects("the first ended", 1, 2)
			other.Close()
			h.expects("the other ended", 1, 1)
			h.b.Release()
		}},
		{"of one taken out of it", func(t *testing.T, h host) {
			in := h.s.Value(h.a)
			bytes(t, in, nil)
			kept := in.Keep()
			bytes(t, kept, nil)
			h.expects("asked of both", 1, 2)
			h.s.Close()
			h.expects("the scope ended", 1, 1)
			bytes(t, kept, nil)
			kept.Release()
		}},
		{"of a function's", func(t *testing.T, h host) {
			h.rt.Set("f", func(s *quickjs.Scope, v, w quickjs.Value) {
				bytes(t, v, nil)
				bytes(t, w, nil)
				h.expects("in the function", 2, 2)
			})
			eval(t, h.rt, `f(a, b)`)
			h.s.Close()
		}},
		{"of a closed runtime", func(t *testing.T, h host) {
			bytes(t, h.s.Value(h.a), nil)
			h.rt.Close()
			h.expects("closed", 0, 0)
			h.s.Close()
		}},
		{"of a runtime closed by its script", func(t *testing.T, h host) {
			bytes(t, h.s.Value(h.a), nil)
			h.rt.Set("close", func() { h.rt.Close(); h.s.Close() })
			h.rt.Eval(`close()`)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rt := newRuntime(t)
			inner := hostaccess.VM(rt)
			h := host{rt: rt, s: rt.NewScope(), expects: func(when string, memories, values int) {
				t.Helper()
				if m, n := inner.BytesHeld(); m != memories || n != values {
					t.Errorf("%s: %d memories are held for %d, want %d for %d", when, m, n, memories, values)
				}
			}}
			h.a = eval(t, rt, `var a = new WebAssembly.Memory({initial: 1, maximum: 4}).buffer; a`)
			h.b = eval(t, rt, `var b = new WebAssembly.Memory({initial: 1, maximum: 4, shared: true}).buffer; b`)
			c.run(t, h)
			h.expects("at the end", 0, 0)
		})
	}
}
