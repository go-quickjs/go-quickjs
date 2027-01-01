package stdlib_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/stdlib"
)

// run evaluates source in a runtime with the given configuration and returns
// what it produced, having let the loop finish.
func run(t *testing.T, cfg stdlib.Config, src string, opts ...quickjs.Option) (string, string) {
	t.Helper()
	rt := quickjs.New(opts...)
	defer rt.Close()

	var out, errOut bytes.Buffer
	cfg.Stdout, cfg.Stderr = &out, &errOut
	loop := stdlib.NewLoop(rt)
	if cfg.Loop == nil {
		cfg.Loop = loop
	}
	if err := stdlib.Install(rt, cfg); err != nil {
		t.Fatal(err)
	}
	if err := requireWorkerThreads(rt); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(src); err != nil {
		t.Fatalf("%v", err)
	}
	// Generous on purpose: this bounds a hung test, and a slow machine under
	// load is not a hung test.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := cfg.Loop.Run(ctx); err != nil {
		t.Fatalf("loop: %v", err)
	}
	return strings.TrimRight(out.String(), "\n"), strings.TrimRight(errOut.String(), "\n")
}

func TestConsole(t *testing.T) {
	out, errOut := run(t, stdlib.Config{}, `
		console.log("plain")
		console.log("a", 1, true, null, undefined)
		console.log({a: 1, b: "two", c: [1, 2]})
		console.log([1, [2, [3, [4]]]])
		console.log(new Map([["k", 1]]), new Set([1, 2]))
		console.log(function named() {}, () => {}, class Thing {})
		console.log("%s is %d years", "Ada", 36.7)
		console.log("%o", {a: 1})
		console.error("to stderr")
		console.warn("also stderr")
		console.group("group")
		console.log("inside")
		console.groupEnd()
		console.log("outside")
		const cyclic = {name: "x"}
		cyclic.self = cyclic
		console.log(cyclic)
		console.log(new Date(0))
		console.log(/ab+c/gi)
		console.log(Symbol("s"), 10n)
		console.log(new Uint8Array([1, 2, 3]))
		console.count("c"); console.count("c")
	`)
	want := []string{
		"plain",
		"a 1 true null undefined",
		"{ a: 1, b: 'two', c: [ 1, 2 ] }",
		"[ 1, [ 2, [ 3, [ 4 ] ] ] ]",
		"Map(1) { 'k' => 1 } Set(2) { 1, 2 }",
		"[function: named] [function (anonymous)] [class: Thing]",
		"Ada is 36 years",
		"{ a: 1 }",
		"group",
		"  inside",
		"outside",
		"<ref> { name: 'x', self: [Circular] }",
		"1970-01-01T00:00:00.000Z",
		"/ab+c/gi",
		"Symbol(s) 10n",
		"Uint8Array(3) [ 1, 2, 3 ]",
		"c: 1",
		"c: 2",
	}
	lines := strings.Split(out, "\n")
	for i, w := range want {
		if i >= len(lines) {
			t.Fatalf("output ended after %d lines, want %q", len(lines), w)
		}
		// The cyclic line is the one place the exact wording is not pinned.
		if strings.Contains(w, "Circular") {
			if !strings.Contains(lines[i], "[Circular]") {
				t.Errorf("line %d = %q, want a circular marker", i, lines[i])
			}
			continue
		}
		if lines[i] != w {
			t.Errorf("line %d = %q, want %q", i, lines[i], w)
		}
	}
	if !strings.Contains(errOut, "to stderr") || !strings.Contains(errOut, "also stderr") {
		t.Errorf("stderr = %q", errOut)
	}
}

func TestTimers(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		const order = []
		setTimeout(() => { order.push("t20"); done() }, 20)
		setTimeout(() => order.push("t0"), 0)
		queueMicrotask(() => order.push("micro"))
		Promise.resolve().then(() => order.push("promise"))
		order.push("sync")
		function done() { console.log(order.join(",")) }
	`)
	if want := "sync,micro,promise,t0,t20"; out != want {
		t.Errorf("order = %q, want %q", out, want)
	}
}

// TestTimersDueTogetherRunInOrder pins that timers due at the same time run
// in the order they were armed, as the web's and node's do: the heap broke
// no ties, and Windows' clock, which moves in steps, makes many.
func TestTimersDueTogetherRunInOrder(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		const order = []
		for (let i = 0; i < 50; i++) setTimeout(() => order.push(i), 0)
		setTimeout(() => console.log(order.join(",")), 20)
	`)
	want := make([]string, 50)
	for i := range want {
		want[i] = strconv.Itoa(i)
	}
	if out != strings.Join(want, ",") {
		t.Errorf("order = %q", out)
	}
}

// TestTimerDelaysPastTheMaximum pins that a delay past 2**31-1 ms runs as
// soon as possible, as node runs it (TIMEOUT_MAX) and the web does: 2**31
// waited 24.8 days, and Infinity, made a Duration, never fired on arm64.
func TestTimerDelaysPastTheMaximum(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		const order = []
		setTimeout(() => { order.push("t50"); console.log(order.join(",")) }, 50)
		setTimeout(() => order.push("2**31"), 2 ** 31)
		setTimeout(() => order.push("Infinity"), Infinity)
		setTimeout(() => order.push("1e300"), 1e300)
		setTimeout(() => order.push("max"), 2 ** 31 - 1 - 2 ** 31 + 1)
		const i = setInterval(() => { order.push("interval"); clearInterval(i) }, Infinity)
	`)
	if want := "2**31,Infinity,1e300,max,interval,t50"; out != want {
		t.Errorf("order = %q, want %q", out, want)
	}
}

func TestIntervalAndClear(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		let n = 0
		const id = setInterval(() => {
			n++
			if (n === 3) { clearInterval(id); console.log("ran " + n) }
		}, 1)
		const never = setTimeout(() => console.log("never"), 5)
		clearTimeout(never)
	`)
	if want := "ran 3"; out != want {
		t.Errorf("out = %q, want %q", out, want)
	}
}

// A timer that throws stops the loop and reports, rather than being swallowed.
func TestTimerErrorReaches(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	loop := stdlib.NewLoop(rt)
	if err := stdlib.Install(rt, stdlib.Config{Loop: loop}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`setTimeout(() => { throw new Error("from a timer") }, 0)`); err != nil {
		t.Fatal(err)
	}
	err := loop.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "from a timer") {
		t.Fatalf("loop error = %v, want the timer's", err)
	}
}

func TestPath(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		import("path").then(({default: path}) => {
			console.log(path.join("a", "b", "../c"))
			console.log(path.basename("/a/b/c.txt"), path.basename("/a/b/c.txt", ".txt"))
			console.log(path.dirname("/a/b/c.txt"), path.extname("x.tar.gz"))
			console.log(path.isAbsolute("/a"), path.isAbsolute("a"))
			console.log(path.normalize("/a//b/../c/"))
			console.log(path.relative("/a/b", "/a/c/d"))
			console.log(path.resolve("/a", "b", "../c"))
		})
	`)
	want := strings.Join([]string{
		"a/c",
		"c.txt c",
		"/a/b .gz",
		"true false",
		"/a/c/",
		"../c/d",
		"/a/c",
	}, "\n")
	if out != want {
		t.Errorf("path output =\n%s\nwant\n%s", out, want)
	}
}

func TestFilesSync(t *testing.T) {
	dir := t.TempDir()
	out, _ := run(t, stdlib.Config{FS: &stdlib.FS{Root: dir}}, `
		import("fs").then(({default: fs}) => {
			fs.writeFileSync("/hello.txt", "hello")
			console.log(fs.readFileSync("/hello.txt", "utf8"))
			console.log(fs.existsSync("/hello.txt"), fs.existsSync("/nope.txt"))
			fs.appendFileSync("/hello.txt", " world")
			console.log(fs.readFileSync("/hello.txt", "utf8"))

			const bytes = fs.readFileSync("/hello.txt")
			console.log(bytes.constructor.name, bytes.length)

			fs.mkdirSync("/sub/deep", {recursive: true})
			fs.writeFileSync("/sub/deep/a.txt", "a")
			console.log(fs.readdirSync("/sub"))
			const st = fs.statSync("/sub")
			console.log(st.isDirectory(), st.isFile())
			console.log(fs.statSync("/hello.txt").size)

			fs.renameSync("/hello.txt", "/renamed.txt")
			console.log(fs.existsSync("/renamed.txt"))
			fs.copyFileSync("/renamed.txt", "/copy.txt")
			fs.rmSync("/copy.txt")
			console.log(fs.existsSync("/copy.txt"))
			fs.rmSync("/sub", {recursive: true})
			console.log(fs.readdirSync("/"))

			// A view's bytes, and none where its buffer is gone.
			const b = new Uint8Array([97, 98, 99, 100]).buffer, view = new DataView(b, 1, 2)
			fs.writeFileSync("/renamed.txt", view)
			console.log(fs.readFileSync("/renamed.txt", "utf8"))
			b.transfer()
			fs.writeFileSync("/renamed.txt", view)
			console.log(fs.statSync("/renamed.txt").size)
		})
	`)
	want := strings.Join([]string{
		"hello",
		"true false",
		"hello world",
		"Uint8Array 11",
		"[ 'deep' ]",
		"true false",
		"11",
		"true",
		"false",
		"[ 'renamed.txt' ]",
		"bc",
		"0",
	}, "\n")
	if out != want {
		t.Errorf("fs output =\n%s\nwant\n%s", out, want)
	}
}

func TestFilesPromises(t *testing.T) {
	dir := t.TempDir()
	out, _ := run(t, stdlib.Config{FS: &stdlib.FS{Root: dir}}, `
		;(async () => {
			const fs = (await import("fs/promises")).default
			await fs.writeFile("/a.txt", "from a promise")
			console.log(await fs.readFile("/a.txt", "utf8"))
			const st = await fs.stat("/a.txt")
			console.log(st.size, st.isFile())
			console.log(await fs.readdir("/"))
			await fs.rm("/a.txt")
			console.log((await fs.readdir("/")).length)
		})()
	`)
	want := "from a promise\n14 true\n[ 'a.txt' ]\n0"
	if out != want {
		t.Errorf("fs.promises output =\n%s\nwant\n%s", out, want)
	}
}

// A root is a boundary: a path that tries to leave it is refused, however it is
// spelled, and a link that points outside it does not lead outside it.
func TestFilesRootConfines(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(dir, "outside")
	inside := filepath.Join(dir, "inside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(inside, "link.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	out, _ := run(t, stdlib.Config{FS: &stdlib.FS{Root: inside}}, `
		import("fs").then(({default: fs}) => {
			for (const p of ["../outside/secret.txt", "/../outside/secret.txt",
			                 "/a/../../outside/secret.txt", "link.txt"]) {
				try { fs.readFileSync(p, "utf8"); console.log("READ " + p) }
				catch (e) { console.log("refused") }
			}
		})
	`)
	if want := "refused\nrefused\nrefused\nrefused"; out != want {
		t.Errorf("confinement =\n%s\nwant\n%s", out, want)
	}
}

// A path that does not exist yet -- what a write, a mkdir or a rename makes --
// is confined as one that exists is: a link above it that leads out of the
// root is refused, and so is a link that leads nowhere, which would make
// whatever it names (KI-83).
func TestFilesRootConfinesWrites(t *testing.T) {
	cases := []struct {
		name string
		js   string
		// made is the path, relative to the root's parent, that the
		// operation makes when it is allowed; empty when it is refused.
		made string
	}{
		{"write through link", `fs.writeFileSync("link/pwned.txt", "x")`, ""},
		{"mkdir through link", `fs.mkdirSync("link/newdir")`, ""},
		{"recursive mkdir through link", `fs.mkdirSync("link/newdir/deeper", {recursive: true})`, ""},
		{"write under a new dir through link", `fs.writeFileSync("link/newdir/file", "x")`, ""},
		{"rename through link", `fs.renameSync("inside.txt", "link/moved.txt")`, ""},
		{"copy through link", `fs.copyFileSync("inside.txt", "link/copied.txt")`, ""},
		{"append through link", `fs.appendFileSync("link/pwned.txt", "x")`, ""},
		{"write through a link to a link", `fs.writeFileSync("link2/pwned.txt", "x")`, ""},
		{"mkdir through a link to a link", `fs.mkdirSync("link2/newdir")`, ""},
		{"write a dangling link", `fs.writeFileSync("dangling", "x")`, ""},
		{"rename onto a dangling link", `fs.renameSync("inside.txt", "dangling/x")`, ""},
		{"read through link", `fs.readFileSync("link/secret.txt", "utf8")`, ""},
		{"write through a link to the root", `fs.writeFileSync("self/file.txt", "x")`, "root/file.txt"},
		{"mkdir through a link to the root", `fs.mkdirSync("self/newdir")`, "root/newdir"},
		{"rename through a link to the root", `fs.renameSync("inside.txt", "self/moved.txt")`, "root/moved.txt"},
		{"write a new file", `fs.writeFileSync("new/../plain.txt", "x")`, "root/plain.txt"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "root")
			outside := filepath.Join(dir, "outside")
			for _, d := range []string{root, outside} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range []string{filepath.Join(outside, "secret.txt"), filepath.Join(root, "inside.txt")} {
				if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			links := [][2]string{
				{outside, "link"},
				{filepath.Join(root, "link"), "link2"},
				{filepath.Join(outside, "missing"), "dangling"},
				{root, "self"},
			}
			for _, l := range links {
				if err := os.Symlink(l[0], filepath.Join(root, l[1])); err != nil {
					// Windows makes a link only with developer mode or
					// the privilege to; CI's Linux and macOS jobs run this.
					t.Skipf("this OS refuses to make a symbolic link: %v", err)
				}
			}

			out, _ := run(t, stdlib.Config{FS: &stdlib.FS{Root: root}}, `
				import("fs").then(({default: fs}) => {
					try { `+c.js+`; console.log("done") }
					catch (e) { console.log("refused: " + e.message) }
				})
			`)
			if c.made == "" {
				if !strings.HasPrefix(out, "refused: ") || !strings.Contains(out, "permitted root") && !strings.Contains(out, "cannot be followed") {
					t.Errorf("%s = %q, want it refused", c.js, out)
				}
			} else {
				if out != "done" {
					t.Errorf("%s = %q, want done", c.js, out)
				}
				if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(c.made))); err != nil {
					t.Errorf("%s made nothing at %s: %v", c.js, c.made, err)
				}
			}
			entries, err := os.ReadDir(outside)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name() != "secret.txt" {
				var names []string
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Errorf("%s changed the directory outside the root: %v", c.js, names)
			}
		})
	}
}

func TestFilesReadOnly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "r.txt"), []byte("readable"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _ := run(t, stdlib.Config{FS: &stdlib.FS{Root: dir, ReadOnly: true}}, `
		import("fs").then(({default: fs}) => {
			console.log(fs.readFileSync("/r.txt", "utf8"))
			try { fs.writeFileSync("/w.txt", "no"); console.log("wrote") }
			catch (e) { console.log("refused: " + e.message) }
		})
	`)
	if !strings.HasPrefix(out, "readable\nrefused: ") {
		t.Errorf("read-only output = %q", out)
	}
}

func TestProcess(t *testing.T) {
	out, _ := run(t, stdlib.Config{Process: &stdlib.Process{
		Args: []string{"qjs", "script.js", "--flag"},
		Env:  map[string]string{"HOME": "/home/x", "LANG": "C"},
		Cwd:  "/work",
	}}, `
		console.log(process.argv.slice(2).join())
		console.log(process.env.HOME, process.env.LANG, process.env.MISSING)
		console.log(process.cwd())
		console.log(typeof process.platform, typeof process.arch)
		process.stdout.write("written\n")
		const [s, ns] = process.hrtime()
		console.log(typeof s, typeof ns)
		try { process.exit(1) } catch (e) { console.log("cannot exit") }
	`)
	want := strings.Join([]string{
		"--flag",
		"/home/x C undefined",
		"/work",
		"string string",
		"written",
		"number number",
		"cannot exit",
	}, "\n")
	if out != want {
		t.Errorf("process output =\n%s\nwant\n%s", out, want)
	}
}

func TestOS(t *testing.T) {
	out, _ := run(t, stdlib.Config{OS: &stdlib.OSInfo{Hostname: "given"}}, `
		import("os").then(({default: os}) => {
			console.log(os.hostname(), os.homedir() === "", os.cpus() > 0)
			console.log(typeof os.platform(), JSON.stringify(os.EOL))
		})
	`)
	// os.EOL is the platform's, as Node's: "\r\n" on Windows.
	eol := `"\n"`
	if runtime.GOOS == "windows" {
		eol = `"\r\n"`
	}
	want := "given true true\nstring " + eol
	if out != want {
		t.Errorf("os output =\n%s\nwant\n%s", out, want)
	}
}

func TestURL(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		const u = new URL("https://user:pw@example.com:8443/a/b/../c?x=1&y=2#frag")
		console.log(u.protocol, u.hostname, u.port, u.pathname, u.search, u.hash)
		console.log(u.username, u.password, u.host, u.origin)
		console.log(u.href)
		console.log(String(new URL("https://example.com:443/x")))
		console.log(new URL("d", "https://example.com/a/b/c").href)
		console.log(new URL("/d", "https://example.com/a/b/c").href)
		console.log(new URL("?q=1", "https://example.com/a").href)
		console.log(new URL("#h", "https://example.com/a").href)
		const p = new URL("https://x.test/?a=1&a=2&b=3").searchParams
		console.log(p.getAll("a").join("|"), p.get("b"), p.has("c"))
		p.append("c", "hello world")
		console.log(p.toString())
		const withParams = new URL("https://x.test/p")
		withParams.searchParams.set("q", "a&b")
		console.log(withParams.href)
		console.log([...new URLSearchParams("a=1&b=2")].map(e => e.join(":")).join(","))
		try { new URL("not a url") } catch (e) { console.log(e.constructor.name) }
	`)
	want := strings.Join([]string{
		"https: example.com 8443 /a/c ?x=1&y=2 #frag",
		"user pw example.com:8443 https://example.com:8443",
		"https://user:pw@example.com:8443/a/c?x=1&y=2#frag",
		"https://example.com/x",
		"https://example.com/a/b/d",
		"https://example.com/d",
		"https://example.com/a?q=1",
		"https://example.com/a#h",
		"1|2 3 false",
		"a=1&a=2&b=3&c=hello+world",
		"https://x.test/p?q=a%26b",
		"a:1,b:2",
		"TypeError",
	}, "\n")
	if out != want {
		t.Errorf("URL output =\n%s\nwant\n%s", out, want)
	}
}

func TestTextCodec(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		const enc = new TextEncoder(), dec = new TextDecoder()
		console.log(Array.from(enc.encode("aé😀")).join())
		console.log(dec.decode(enc.encode("aé😀")))
		console.log(enc.encoding, dec.encoding)
		// An unpaired surrogate is not valid UTF-8, so it is replaced.
		console.log(Array.from(enc.encode("\uD800")).join())
		// Bad input decodes to the replacement character, or throws when fatal.
		console.log(dec.decode(new Uint8Array([0xff, 0x41])))
		try { new TextDecoder("utf-8", {fatal: true}).decode(new Uint8Array([0xff])) }
		catch (e) { console.log("fatal: " + e.constructor.name) }
		console.log(dec.decode(new Uint8Array([0xef, 0xbb, 0xbf, 0x41])))
	`)
	want := strings.Join([]string{
		"97,195,169,240,159,152,128",
		"aé😀",
		"utf-8 utf-8",
		"239,191,189",
		"�A",
		"fatal: TypeError",
		"A",
	}, "\n")
	if out != want {
		t.Errorf("text codec output =\n%s\nwant\n%s", out, want)
	}
}

// TestEncodeInto is encodeInto's answer and what it writes for each room up
// to past the whole: read counts the source's code units taken, a surrogate
// pair two and a lone surrogate, three bytes of U+FFFD, one; a character
// that does not fit whole is neither written nor read; and a destination
// that is no Uint8Array throws. Node gives the same.
func TestEncodeInto(t *testing.T) {
	t.Parallel()
	out, _ := run(t, stdlib.Config{}, `
		const enc = new TextEncoder()
		for (const s of ["", "aé€😀z", "\ud83d", "x\ude00", "\ud83dx", "\ude00\ud83d", "\ud83d\ud83d\ude00", "😀😀"]) {
			const rows = []
			for (let n = 0; n <= 12; n++) {
				const d = new Uint8Array(n + 2).fill(7), r = enc.encodeInto(s, d.subarray(1, n + 1))
				if (d[0] !== 7 || d.subarray(1 + r.written).some(b => b !== 7)) rows.push("stray")
				if (String(enc.encode(s).subarray(0, r.written)) !== String(d.subarray(1, 1 + r.written))) rows.push("bytes")
				rows.push(r.read + "/" + r.written)
			}
			console.log(rows.join(" "))
		}
		const gone = new Uint8Array(4)
		gone.buffer.transfer()
		console.log(JSON.stringify([enc.encodeInto("ab", gone), enc.encodeInto("aé", new Uint8Array(new SharedArrayBuffer(3)))]))
		for (const d of [undefined, [], new ArrayBuffer(4), new Uint16Array(4), new DataView(new ArrayBuffer(4)), Object.create(Uint8Array.prototype)]) {
			try { enc.encodeInto("a", d); console.log("taken") } catch (e) { console.log(e.name) }
		}

		// Another realm's array, one whose class says something else of itself
		// than what it is, and one after a script has changed what all say.
		class Other extends Uint8Array {
			get length() { return 1 }
			get byteLength() { return 0 }
			get byteOffset() { return 0 }
			get buffer() { return new ArrayBuffer(8) }
			get [Symbol.toStringTag]() { return "Int8Array" }
			fill() { throw new Error("filled") }
			set() { throw new Error("set") }
		}
		class Sham extends Uint16Array { get [Symbol.toStringTag]() { return "Uint8Array" } }
		const memory = new ArrayBuffer(8)
		import("node:vm").then(({runInNewContext}) => {
			const theirs = runInNewContext("new Uint8Array(4)")
			console.log(theirs instanceof Uint8Array, JSON.stringify(enc.encodeInto("abc", theirs)), String(theirs))
			console.log(JSON.stringify(enc.encodeInto("aé€", new Other(memory, 2, 5))), String(new Uint8Array(memory)))
			try { enc.encodeInto("a", new Sham(4)); console.log("taken") } catch (e) { console.log(e.name) }
			Object.defineProperty(Object.getPrototypeOf(Uint8Array.prototype), Symbol.toStringTag, {get: () => "Int8Array"})
			console.log(JSON.stringify(enc.encodeInto("ab", new Uint8Array(4))))
		})
	`)
	want := strings.Join([]string{
		"0/0 0/0 0/0 0/0 0/0 0/0 0/0 0/0 0/0 0/0 0/0 0/0 0/0",
		"0/0 1/1 1/1 2/3 2/3 2/3 3/6 3/6 3/6 3/6 5/10 6/11 6/11",
		"0/0 0/0 0/0 1/3 1/3 1/3 1/3 1/3 1/3 1/3 1/3 1/3 1/3",
		"0/0 1/1 1/1 1/1 2/4 2/4 2/4 2/4 2/4 2/4 2/4 2/4 2/4",
		"0/0 0/0 0/0 1/3 2/4 2/4 2/4 2/4 2/4 2/4 2/4 2/4 2/4",
		"0/0 0/0 0/0 1/3 1/3 1/3 2/6 2/6 2/6 2/6 2/6 2/6 2/6",
		"0/0 0/0 0/0 1/3 1/3 1/3 1/3 3/7 3/7 3/7 3/7 3/7 3/7",
		"0/0 0/0 0/0 0/0 2/4 2/4 2/4 2/4 4/8 4/8 4/8 4/8 4/8",
		`[{"read":0,"written":0},{"read":2,"written":3}]`,
		"TypeError", "TypeError", "TypeError", "TypeError", "TypeError", "TypeError",
		`false {"read":3,"written":3} 97,98,99,0`,
		`{"read":2,"written":3} 0,0,97,195,169,0,0,0`,
		"TypeError",
		`{"read":2,"written":2}`,
	}, "\n")
	if out != want {
		t.Errorf("encodeInto output =\n%s\nwant\n%s", out, want)
	}
}

// TestEncodeText holds encode and encodeInto to the bytes the standard's
// steps, written out in the script, give for texts of every kind of character,
// lone surrogates at every place, made whole and joined of halves; a text
// encoded over and over is charged to the runtime's memory limit, and an
// immutable buffer is not written.
func TestEncodeText(t *testing.T) {
	t.Parallel()
	out, errOut := run(t, stdlib.Config{}, `
		const enc = new TextEncoder()
		const steps = (s) => {
			const out = []
			for (let i = 0; i < s.length; i++) {
				let c = s.codePointAt(i)
				if (c > 0xffff) i++
				else if (c >= 0xd800 && c <= 0xdfff) c = 0xfffd
				if (c < 0x80) out.push(c)
				else if (c < 0x800) out.push(0xc0 | c >> 6, 0x80 | c & 63)
				else if (c < 0x10000) out.push(0xe0 | c >> 12, 0x80 | c >> 6 & 63, 0x80 | c & 63)
				else out.push(0xf0 | c >> 18, 0x80 | c >> 12 & 63, 0x80 | c >> 6 & 63, 0x80 | c & 63)
			}
			return out
		}
		const units = ["a", "\u007f", "\u0080", "\u07ff", "\u0800", "\ud7ff", "\ud800", "\udbff", "\udc00", "\udfff", "\ue000", "\ufffd", "\uffff"]
		let texts = 0, wrong = 0
		const check = (s) => {
			texts++
			const want = steps(s), got = enc.encode(s), room = new Uint8Array(want.length + 1).fill(1)
			const {read, written} = enc.encodeInto(s, room)
			if (String(got) !== String(want) || String(room) !== String([...want, 1]) || read !== s.length || written !== want.length) wrong++
		}
		for (const a of units) for (const b of units) for (const c of units) {
			check(a + b + c)
			check([a, b, c].join("x"))
		}
		let long = ""
		for (let i = 0; i < 20000; i++) long += units[i * 7 % 13]
		check(long)
		check(long.slice(7, 12345))
		console.log(texts, wrong)
		console.log(enc.encode().length, String(enc.encode(12)), String(enc.encode(undefined)), enc.encode("a") instanceof Uint8Array)
		if (ArrayBuffer.prototype.transferToImmutable) {
			const fixed = new Uint8Array(new ArrayBuffer(2).transferToImmutable())
			try { enc.encodeInto("ab", fixed) } catch (e) { console.log(e.name, String(fixed)) }
		}
	`)
	if want := "4396 0\n0 49,50  true\nTypeError 0,0"; out != want || errOut != "" {
		t.Errorf("got\n%s\n%s\nwant\n%s", out, errOut, want)
	}

	rt := quickjs.New(quickjs.WithMemoryLimit(32 << 20))
	defer rt.Close()
	if err := stdlib.WebAPIs(rt, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`const e = new TextEncoder(), s = "x".repeat(1 << 20), all = []; for (let i = 0; i < 100; i++) all.push(e.encode(s))`); !errors.Is(err, quickjs.ErrMemoryLimit) {
		t.Errorf("100 MB of encoded text under a limit of 32: %v, want %v", err, quickjs.ErrMemoryLimit)
	}
}

// TestTextDecoderChunks holds the decoder to Node's answers over chunks of
// bytes that begin, go on and break off characters, decoded whole and as
// streams, fatal and not, and with the byte order mark kept and not: a digest
// of them all.
func TestTextDecoderChunks(t *testing.T) {
	t.Parallel()
	out, errOut := run(t, stdlib.Config{}, `
		let seed = 7
		const rnd = n => (seed = (seed * 1103515245 + 12345) & 0x7fffffff, (seed >> 8) % n)
		const some = [0x41, 0x7f, 0x80, 0x8f, 0x90, 0x9f, 0xa0, 0xbf, 0xc0, 0xc2, 0xdf, 0xe0, 0xe2,
			0xed, 0xef, 0xf0, 0xf3, 0xf4, 0xf5, 0xff, 0xbb, 0xbf, 0xef]
		let sum = 0, texts = 0, thrown = 0
		const add = f => {
			let s
			try { s = f(); texts++ } catch (e) { s = e.name; thrown++ }
			for (let i = 0; i < s.length; i++) sum = (sum * 31 + s.charCodeAt(i) + 1) | 0
			sum = (sum * 31 + 7) | 0
		}
		for (let t = 0; t < 5000; t++) {
			const d = new TextDecoder("utf-8", {fatal: rnd(4) === 0, ignoreBOM: rnd(3) === 0})
			for (let c = rnd(6) + 1; c > 0; c--) {
				const b = new Uint8Array(rnd(9))
				for (let i = 0; i < b.length; i++) b[i] = some[rnd(some.length)]
				if (rnd(5) === 0 && b.length > 2) b.set([0xef, 0xbb, 0xbf])
				const stream = rnd(4) !== 0
				add(() => d.decode(b, {stream}))
			}
			add(() => d.decode())
		}
		console.log(texts, thrown, sum)
	`)
	if want := "18794 3703 1023705872"; out != want || errOut != "" {
		t.Errorf("got %q, %q, want %q", out, errOut, want)
	}
}

// TestTextDecoderReadsMemory pins what the decoder reads where the memory is
// the script's to change: the bytes as they are once its options are read,
// none of a buffer they detached, the bytes of shared memory, and a text that
// is its own from then on. The answers are Node's.
func TestTextDecoderReadsMemory(t *testing.T) {
	t.Parallel()
	out, errOut := run(t, stdlib.Config{}, `
		const bytes = (...x) => Uint8Array.from(x), d = new TextDecoder()
		const b = bytes(97, 98, 99)
		console.log(d.decode(b, {get stream() { b[1] = 0x78; return false }}))
		console.log(JSON.stringify(d.decode(b, {get stream() { b.buffer.transfer(); return false }})))
		const kept = bytes(100, 101), text = d.decode(kept)
		kept.fill(0x78)
		console.log(text, d.decode(new DataView(bytes(1, 102, 103, 1).buffer, 1, 2)))
		const shared = new Uint8Array(new SharedArrayBuffer(4))
		shared.set([0xc3, 0xa9, 0x61, 0xc3])
		for (const v of [shared, shared.buffer, new DataView(shared.buffer)]) console.log(JSON.stringify(d.decode(v)))
		console.log(JSON.stringify([d.decode(shared, {stream: true}), d.decode(bytes(0xa8))]))
		const long = new TextEncoder().encode("aé漢😀".repeat(10000))
		console.log(d.decode(long) === "aé漢😀".repeat(10000), d.decode(long.subarray(0, 9), {stream: true}), d.decode(long.subarray(9, 12)))
	`)
	want := "axc\n\"\"\nde fg\n\"éa\ufffd\"\n\"éa\ufffd\"\n\"éa\ufffd\"\n[\"éa\",\"è\"]\ntrue aé漢 😀a\ufffd"
	if out != want || errOut != "" {
		t.Errorf("got\n%s\n%s\nwant\n%s", out, errOut, want)
	}

	rt := quickjs.New(quickjs.WithMemoryLimit(32 << 20))
	defer rt.Close()
	if err := stdlib.WebAPIs(rt, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`const d = new TextDecoder(), b = new Uint8Array(1 << 20), all = []; for (let i = 0; i < 100; i++) all.push(d.decode(b))`); !errors.Is(err, quickjs.ErrMemoryLimit) {
		t.Errorf("100 MB of decoded text under a limit of 32: %v, want %v", err, quickjs.ErrMemoryLimit)
	}
}

// TestTextDecoderMaximalSubpart holds the decoder to the Encoding Standard's
// UTF-8 decoder, whose answers Node gives: each maximal start of a character
// that is not completed is one U+FFFD, the byte after E0, ED, F0 and F4 has a
// narrower range, and the byte that ends a bad sequence is read again (KI-91).
func TestTextDecoderMaximalSubpart(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		const hex = s => Array.from(s, c => c.codePointAt(0).toString(16)).join(" ")
		for (const bytes of [
			[0xed, 0xa0, 0x80], [0xe0, 0x80, 0x80], [0xf4, 0x90, 0x80, 0x80],
			[0xc0, 0x80], [0xf0, 0x80, 0x80, 0x80], [0xf5, 0x80],
			[0xf0, 0x9f, 0x98], [0xf0, 0x9f, 0x98, 0x41], [0xe2, 0x82, 0x41],
			[0xe0, 0xa0], [0xc2],
			[0xef, 0xbf, 0xbf], [0xf4, 0x8f, 0xbf, 0xbf],
			[0xef, 0xbb, 0xbf, 0xef, 0xbb, 0xbf, 0x41],
		]) console.log(hex(new TextDecoder().decode(new Uint8Array(bytes))))
		// A stream keeps a character's start for the next chunk, the byte
		// order mark's too, and the end replaces what was never completed.
		const d = new TextDecoder()
		console.log(JSON.stringify([[0xef], [0xbb], [0xbf, 0xf0], [0x9f],
			[0x98, 0x80, 0xf0, 0x9f], [0x41], [0xf0, 0x9f]].map(
				b => hex(d.decode(new Uint8Array(b), {stream: true}))).concat(hex(d.decode()))))
		// A whole decode after it starts anew.
		console.log(hex(d.decode(new Uint8Array([0xef, 0xbb, 0xbf, 0x41]))))
		try { new TextDecoder("utf-8", {fatal: true}).decode(new Uint8Array([0xf0, 0x9f, 0x98])) }
		catch (e) { console.log("fatal: " + e.constructor.name) }
	`)
	want := strings.Join([]string{
		"fffd fffd fffd",
		"fffd fffd fffd",
		"fffd fffd fffd fffd",
		"fffd fffd",
		"fffd fffd fffd fffd",
		"fffd fffd",
		"fffd",
		"fffd 41",
		"fffd 41",
		"fffd",
		"fffd",
		"ffff",
		"10ffff",
		"feff 41",
		`["","","","","1f600","fffd 41","","fffd"]`,
		"41",
		"fatal: TypeError",
	}, "\n")
	if out != want {
		t.Errorf("decoded =\n%s\nwant\n%s", out, want)
	}
}

func TestCryptoAndClone(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		;(async () => {
			const uuid = crypto.randomUUID()
			console.log(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(uuid))
			const a = crypto.getRandomValues(new Uint8Array(8))
			const b = crypto.getRandomValues(new Uint8Array(8))
			console.log(a.length, a.join() !== b.join())
			const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode("abc"))
			console.log(Array.from(new Uint8Array(digest)).slice(0, 4)
				.map(x => x.toString(16).padStart(2, "0")).join(""))

			const original = {n: 1, list: [1, 2], when: new Date(0), re: /x/g,
			                  map: new Map([["k", "v"]]), bytes: new Uint8Array([1, 2])}
			original.self = original
			const copy = structuredClone(original)
			console.log(copy.self === copy, copy.n, copy.list.join(), copy.when.getTime())
			console.log(copy.re.source, copy.map.get("k"), copy.bytes[1])
			console.log(copy.list !== original.list, copy.map !== original.map)
			try { structuredClone(() => {}) } catch (e) { console.log("no functions") }
		})()
	`)
	want := strings.Join([]string{
		"true",
		"8 true",
		"ba7816bf",
		"true 1 1,2 0",
		"x v 2",
		"true true",
		"no functions",
	}, "\n")
	if out != want {
		t.Errorf("crypto output =\n%s\nwant\n%s", out, want)
	}
}

func TestBase64(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		console.log(btoa("hello"), atob("aGVsbG8="))
		console.log(atob("aGVsbG8"))
		// Latin-1 is fine -- btoa works on bytes, and é is one.
		console.log(btoa("é"))
		try { btoa("中") } catch (e) { console.log("out of range") }
		try { atob("!!!") } catch (e) { console.log("bad input") }
	`)
	want := "aGVsbG8= hello\nhello\n6Q==\nout of range\nbad input"
	if out != want {
		t.Errorf("base64 output =\n%s\nwant\n%s", out, want)
	}
}

func TestAbortController(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		const c = new AbortController()
		console.log(c.signal.aborted)
		c.signal.addEventListener("abort", () => console.log("aborted:", c.signal.reason.message))
		c.abort(new Error("because"))
		console.log(c.signal.aborted)
		c.abort(new Error("again"))
		console.log(AbortSignal.abort().aborted)
	`)
	want := "false\naborted: because\ntrue\ntrue"
	if out != want {
		t.Errorf("abort output =\n%s\nwant\n%s", out, want)
	}
}

// Nothing is installed that was not asked for: a runtime given no filesystem
// has no way to reach one.
func TestNothingIsAmbient(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if err := stdlib.Install(rt, stdlib.Config{}); err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{
		`typeof process`,
		`typeof fetch`,
		`typeof setTimeout`,
	} {
		v, err := rt.Eval(src)
		if err != nil {
			t.Fatal(err)
		}
		if v.String() != "undefined" {
			t.Errorf("%s = %q, want undefined", src, v.String())
		}
	}
	if _, err := rt.EvalModule("main.js", `import "fs"`); err == nil {
		t.Error("importing fs should have failed")
	}
}

func TestFetch(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/text", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Kind", "text")
		io.WriteString(w, "hello from the server")
	})
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"n":1,"list":[1,2]}`)
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Method", r.Method)
		w.Header().Set("X-Custom", r.Header.Get("X-Custom"))
		w.Write(body)
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	out, _ := run(t, stdlib.Config{Fetch: &stdlib.Fetch{}}, `
		;(async () => {
			const base = "`+srv.URL+`"
			const res = await fetch(base + "/text")
			console.log(res.status, res.ok, res.headers.get("x-kind"))
			console.log(await res.text())
			console.log(res.bodyUsed)
			try { await res.text() } catch (e) { console.log("read once") }

			const data = await (await fetch(base + "/json")).json()
			console.log(data.n, data.list.join())

			const echoed = await fetch(base + "/echo", {
				method: "POST",
				headers: {"X-Custom": "sent"},
				body: "the body",
			})
			console.log(echoed.headers.get("x-method"), echoed.headers.get("x-custom"))
			console.log(await echoed.text())

			const missing = await fetch(base + "/missing")
			console.log(missing.status, missing.ok)

			try { await fetch("http://127.0.0.1:1/nothing") }
			catch (e) {
				// As Node has it: a TypeError, with what went wrong as its cause.
				console.log("failed to connect:", e instanceof TypeError, e.message,
					e.cause instanceof Error, Object.keys(e).length)
			}
		})()
	`)
	want := strings.Join([]string{
		"200 true text",
		"hello from the server",
		"true",
		"read once",
		"1 1,2",
		"POST sent",
		"the body",
		"404 false",
		"failed to connect: true fetch failed true 0",
	}, "\n")
	if out != want {
		t.Errorf("fetch output =\n%s\nwant\n%s", out, want)
	}
}

// A host that says where a script may go is obeyed before the request is made.
func TestFetchAllow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "reached")
	}))
	defer srv.Close()

	out, _ := run(t, stdlib.Config{Fetch: &stdlib.Fetch{
		Allow: func(req *http.Request) error {
			if req.URL.Path != "/allowed" {
				return errors.New("that host is not allowed")
			}
			return nil
		},
	}}, `
		;(async () => {
			console.log(await (await fetch("`+srv.URL+`/allowed")).text())
			try { await fetch("`+srv.URL+`/other") }
			catch (e) { console.log("refused: " + (e instanceof TypeError) + " " + /not allowed/.test(e.cause.message)) }
		})()
	`)
	if want := "reached\nrefused: true true"; out != want {
		t.Errorf("allow output =\n%s\nwant\n%s", out, want)
	}
}

// TestFetchAllowSeesRedirects pins that Allow is asked about every request a
// redirect leads to, with the redirect it follows: it saw only the first,
// so a request to an allowed address could be redirected to any other --
// localhost included.
func TestFetchAllowSeesRedirects(t *testing.T) {
	inside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "inside")
	}))
	defer inside.Close()
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, inside.URL+"/admin", http.StatusFound)
	}))
	defer outside.Close()

	var seen []string
	out, _ := run(t, stdlib.Config{Fetch: &stdlib.Fetch{
		Allow: func(req *http.Request) error {
			hop := req.URL.Path
			if req.Response != nil {
				hop += " after " + strconv.Itoa(req.Response.StatusCode) + " from " + req.Response.Request.URL.Path
			}
			seen = append(seen, hop)
			if req.URL.Path == "/admin" {
				return errors.New("not allowed")
			}
			return nil
		},
	}}, `
		;(async () => {
			try { console.log(await (await fetch("`+outside.URL+`/redirect")).text()) }
			catch (e) { console.log("refused: " + (e instanceof TypeError) + " " + /not allowed/.test(e.cause.message)) }
		})()
	`)
	if want := "refused: true true"; out != want {
		t.Errorf("output = %q, want %q", out, want)
	}
	if want := "/redirect|/admin after 302 from /redirect"; strings.Join(seen, "|") != want {
		t.Errorf("Allow saw %q, want %q", strings.Join(seen, "|"), want)
	}

	// Where Allow allows every hop, the redirect is followed.
	out, _ = run(t, stdlib.Config{Fetch: &stdlib.Fetch{
		Allow: func(req *http.Request) error { return nil },
	}}, `
		;(async () => { const r = await fetch("`+outside.URL+`/redirect"); console.log(await r.text(), r.redirected) })()
	`)
	if want := "inside true"; out != want {
		t.Errorf("followed: %q, want %q", out, want)
	}
}

// The request and response objects work on their own, which is what code that
// builds a request before sending it needs.
func TestFetchTypes(t *testing.T) {
	out, _ := run(t, stdlib.Config{Fetch: &stdlib.Fetch{}}, `
		;(async () => {
			const h = new Headers({"Content-Type": "text/plain"})
			h.append("x-a", "1")
			h.append("x-a", "2")
			console.log(h.get("x-a"), h.get("content-type"), h.has("x-b"))
			h.set("x-a", "3")
			console.log(h.get("x-a"), [...h.keys()].join())

			const req = new Request("https://example.com/p", {method: "post", body: "hi"})
			console.log(req.method, req.url, req.headers.get("content-type"))
			console.log(await req.text())

			const res = Response.json({ok: true}, {status: 201})
			console.log(res.status, res.headers.get("content-type"))
			console.log(JSON.stringify(await res.json()))

			try { new Request("https://x.test", {method: "GET", body: "no"}) }
			catch (e) { console.log("no body on GET") }
		})()
	`)
	want := strings.Join([]string{
		"1, 2 text/plain false",
		"3 content-type,x-a",
		"POST https://example.com/p text/plain;charset=UTF-8",
		"hi",
		"201 application/json",
		`{"ok":true}`,
		"no body on GET",
	}, "\n")
	if out != want {
		t.Errorf("types output =\n%s\nwant\n%s", out, want)
	}
}

// An abort stops the request rather than merely ignoring the answer.
func TestFetchAbort(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var cancelled atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
			cancelled.Store(true)
		case <-release:
			io.WriteString(w, "too late")
		}
	}))
	defer srv.Close()
	defer close(release)

	rt := quickjs.New()
	defer rt.Close()
	var out bytes.Buffer
	loop := stdlib.NewLoop(rt)
	if err := stdlib.Install(rt, stdlib.Config{
		Stdout: &out, Loop: loop, Fetch: &stdlib.Fetch{},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`
		const c = new AbortController()
		globalThis.abortIt = () => c.abort()
		fetch("` + srv.URL + `/slow", {signal: c.signal})
			.then(() => console.log("completed"))
			.catch(e => console.log("aborted"))
	`); err != nil {
		t.Fatal(err)
	}
	<-started
	if _, err := rt.Eval(`abortIt()`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := loop.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != "aborted" {
		t.Errorf("out = %q, want %q", got, "aborted")
	}
	// The server saw the request go away, which is the difference between
	// abandoning an answer and cancelling a request.
	deadline := time.Now().Add(2 * time.Second)
	for !cancelled.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !cancelled.Load() {
		t.Error("the server did not see the request cancelled")
	}
}

func TestEvents(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		;(async () => {
			const {EventEmitter, once} = await import("events")
			const e = new EventEmitter()
			e.on("greet", name => console.log("hello", name))
			e.emit("greet", "world")
			console.log(e.listenerCount("greet"), e.eventNames().join())

			let n = 0
			e.once("tick", () => n++)
			e.emit("tick"); e.emit("tick")
			console.log("once fired", n)

			const fn = () => console.log("never")
			e.on("gone", fn)
			e.off("gone", fn)
			console.log(e.emit("gone"))

			// An error with nobody listening is thrown rather than swallowed.
			try { e.emit("error", new Error("unheard")) } catch (err) { console.log(err.message) }

			const waiter = once(e, "later")
			e.emit("later", 1, 2)
			console.log((await waiter).join())
		})()
	`)
	want := strings.Join([]string{
		"hello world",
		"1 greet",
		"once fired 1",
		"false",
		"unheard",
		"1,2",
	}, "\n")
	if out != want {
		t.Errorf("events output =\n%s\nwant\n%s", out, want)
	}
}

func TestUtil(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		;(async () => {
			const util = (await import("util")).default
			console.log(util.format("%s has %d and %j", "x", 3.7, {a: 1}))
			console.log(util.inspect({a: [1, "two"]}))
			const doubled = util.promisify((n, cb) => cb(null, n * 2))
			console.log(await doubled(21))
			const failing = util.promisify((cb) => cb(new Error("no good")))
			try { await failing() } catch (e) { console.log(e.message) }
			console.log(util.types.isDate(new Date()), util.types.isRegExp(/x/),
			            util.types.isTypedArray(new Uint8Array(1)))
			console.log(util.isDeepStrictEqual([1, {a: 2}], [1, {a: 2}]),
			            util.isDeepStrictEqual([1], [2]))
		})()
	`)
	want := strings.Join([]string{
		`x has 3 and {"a":1}`,
		"{ a: [ 1, 'two' ] }",
		"42",
		"no good",
		"true true true",
		"true false",
	}, "\n")
	if out != want {
		t.Errorf("util output =\n%s\nwant\n%s", out, want)
	}
}

func TestAssert(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		;(async () => {
			const assert = (await import("assert")).default
			assert.ok(true)
			assert.equal(1, "1")
			assert.strictEqual("a", "a")
			assert.notStrictEqual(1, 2)
			assert.deepStrictEqual({a: [1, {b: 2}]}, {a: [1, {b: 2}]})
			assert.deepStrictEqual(new Map([["k", 1]]), new Map([["k", 1]]))
			assert.deepStrictEqual(new Set([1]), new Set([1]))
			assert.match("abc", /b/)
			assert.throws(() => { throw new TypeError("x") }, TypeError)
			assert.doesNotThrow(() => 1)
			await assert.rejects(Promise.reject(new Error("no")))
			console.log("all passed")

			for (const [name, fn] of [
				["ok", () => assert.ok(false)],
				["strictEqual", () => assert.strictEqual(1, 2)],
				["deepStrictEqual", () => assert.deepStrictEqual({a: 1}, {a: 2})],
				["strict types", () => assert.deepStrictEqual(1, "1")],
				["match", () => assert.match("abc", /z/)],
				["throws", () => assert.throws(() => 1)],
			]) {
				try { fn(); console.log("MISSED " + name) }
				catch (e) { console.log(name + ": " + e.name) }
			}
			try { assert.strictEqual(1, 2, "a message of my own") }
			catch (e) { console.log(e.message) }
		})()
	`)
	want := strings.Join([]string{
		"all passed",
		"ok: AssertionError",
		"strictEqual: AssertionError",
		"deepStrictEqual: AssertionError",
		"strict types: AssertionError",
		"match: AssertionError",
		"throws: AssertionError",
		"a message of my own",
	}, "\n")
	if out != want {
		t.Errorf("assert output =\n%s\nwant\n%s", out, want)
	}
}

func TestBuffer(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		const b = Buffer.from("héllo")
		console.log(b.length, b.toString(), b instanceof Uint8Array, Buffer.isBuffer(b))
		console.log(b.toString("hex"))
		console.log(Buffer.from("68c3a96c6c6f", "hex").toString())
		console.log(Buffer.from("hi").toString("base64"), Buffer.from("aGk=", "base64").toString())
		console.log(Buffer.concat([Buffer.from("a"), Buffer.from("b")]).toString())
		console.log(Buffer.alloc(3).join(), Buffer.alloc(2, 7).join())
		console.log(Buffer.byteLength("héllo"), Buffer.from("ab").equals(Buffer.from("ab")))
		console.log(JSON.stringify(Buffer.from([1, 2])))
		const target = Buffer.alloc(4)
		console.log(target.write("hi"), target.toString("latin1", 0, 2))
	`)
	want := strings.Join([]string{
		"6 héllo true true",
		"68c3a96c6c6f",
		"héllo",
		"aGk= hi",
		"ab",
		"0,0,0 7,7",
		"6 true",
		`{"type":"Buffer","data":[1,2]}`,
		"2 hi",
	}, "\n")
	if out != want {
		t.Errorf("buffer output =\n%s\nwant\n%s", out, want)
	}
}

func TestServe(t *testing.T) {
	out, errOut := run(t, stdlib.Config{
		Fetch: &stdlib.Fetch{},
		Serve: &stdlib.Serve{Allow: func(string) error { return nil }},
	}, `
		;(async () => {
			const server = serve({port: 0}, async (req) => {
				const {pathname, searchParams} = new URL(req.url)
				switch (pathname) {
					case "/hello": return new Response("hello " + searchParams.get("who"))
					case "/echo": return new Response(await req.text(), {status: 201})
					case "/json": return Response.json({ok: true})
					case "/headers": return new Response(req.headers.get("x-sent"), {
						headers: {"x-answered": "yes"},
					})
					case "/boom": throw new Error("the handler exploded")
				}
				return new Response("nope", {status: 404})
			})
			const base = server.url

			console.log(await (await fetch(base + "/hello?who=world")).text())

			const echoed = await fetch(base + "/echo", {method: "POST", body: "sent up"})
			console.log(echoed.status, await echoed.text())

			const json = await (await fetch(base + "/json")).json()
			console.log(json.ok)

			const headed = await fetch(base + "/headers", {headers: {"x-sent": "value"}})
			console.log(await headed.text(), headed.headers.get("x-answered"))

			console.log((await fetch(base + "/missing")).status)
			console.log((await fetch(base + "/boom")).status)

			server.close()
		})()
	`)
	want := strings.Join([]string{
		"hello world",
		"201 sent up",
		"true",
		"value yes",
		"404",
		"500",
	}, "\n")
	if out != want {
		t.Errorf("serve output =\n%s\nwant\n%s", out, want)
	}
	// The handler's failure is reported rather than swallowed.
	if !strings.Contains(errOut, "the handler exploded") {
		t.Errorf("stderr = %q, want the handler's error", errOut)
	}
}

// A server holds the loop open, so a program whose last act is to listen does
// not exit -- and closing it lets the loop finish.
func TestServeHoldsTheLoop(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	var out bytes.Buffer
	loop := stdlib.NewLoop(rt)
	if err := stdlib.Install(rt, stdlib.Config{
		Stdout: &out, Loop: loop,
		Serve: &stdlib.Serve{Allow: func(string) error { return nil }},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`
		const server = serve({port: 0}, () => new Response("x"))
		globalThis.stop = () => server.close()
		setTimeout(() => { console.log("still running"); stop() }, 20)
	`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := loop.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != "still running" {
		t.Errorf("out = %q", got)
	}
}

// Listening is refused unless the host allows it, and the refusal says so.
func TestServeNeedsPermission(t *testing.T) {
	out, _ := run(t, stdlib.Config{
		Serve: &stdlib.Serve{Allow: func(addr string) error {
			return errors.New("not on " + addr)
		}},
	}, `
		try { serve({port: 0}, () => new Response("x")) }
		catch (e) { console.log("refused:", e.message) }
	`)
	if !strings.HasPrefix(out, "refused: not on ") {
		t.Errorf("out = %q", out)
	}
}

func TestCommands(t *testing.T) {
	shell, shellArgs := "/bin/sh", `["-c", "echo out; echo err 1>&2; exit 3"]`
	fail, failArgs := "false", `[]`
	syncCommand := `cp.execFileSync("echo", ["from a program"])`
	asyncCommand := `cp.execFile("echo", ["awaited"])`
	if runtime.GOOS == "windows" {
		shell = "cmd.exe"
		shellArgs = `["/d", "/s", "/c", "echo out & echo err 1>&2 & exit /b 3"]`
		fail, failArgs = shell, `["/d", "/s", "/c", "exit /b 1"]`
		syncCommand = `cp.execFileSync("cmd.exe", ["/d", "/s", "/c", "echo from a program"])`
		asyncCommand = `cp.execFile("cmd.exe", ["/d", "/s", "/c", "echo awaited"])`
	}
	out, _ := run(t, stdlib.Config{Run: &stdlib.Run{
		Allow: func(name string, args []string) error {
			if name != "echo" && name != shell && name != fail && name != "cmd.exe" {
				return errors.New(name + " is not allowed")
			}
			return nil
		},
	}}, fmt.Sprintf(`
		;(async () => {
			const cp = (await import("child_process")).default
			console.log((%s).trim())

			const {stdout} = await %s
			console.log(stdout.trim())

			const res = cp.spawnSync(%q, %s)
			console.log(res.status, res.stdout.trim(), res.stderr.trim())

			try { cp.execFileSync(%q, %s) } catch (e) { console.log("failed:", e.message) }
			try { cp.execFileSync("rm", ["-rf", "/"]) } catch (e) { console.log(e.message) }
		})()
	`, syncCommand, asyncCommand, shell, shellArgs, fail, failArgs))
	want := strings.Join([]string{
		"from a program",
		"awaited",
		"3 out err",
		"failed: " + fail + " exited with 1",
		"rm is not allowed",
	}, "\n")
	if out != want {
		t.Errorf("child_process output =\n%s\nwant\n%s", out, want)
	}
}

// Without an Allow there is nothing a script may start, which is what a zero
// value means.
func TestCommandsRefusedByDefault(t *testing.T) {
	out, _ := run(t, stdlib.Config{Run: &stdlib.Run{}}, `
		import("child_process").then(({default: cp}) => {
			try { cp.execFileSync("echo", ["hi"]) } catch (e) { console.log(e.message) }
		})
	`)
	if want := "running programs is not allowed"; out != want {
		t.Errorf("out = %q, want %q", out, want)
	}
}

// A program is given the environment the host chose, not the one this process
// happens to have.
func TestCommandsEnvironment(t *testing.T) {
	t.Setenv("QJS_SECRET", "do not pass this on")
	shell, args := "/bin/sh", `["-c", "echo [$GIVEN][$QJS_SECRET]"]`
	if runtime.GOOS == "windows" {
		shell = "cmd.exe"
		args = `["/d", "/s", "/c", "echo [%GIVEN%][%QJS_SECRET%]"]`
	}
	out, _ := run(t, stdlib.Config{Run: &stdlib.Run{
		Env:   map[string]string{"GIVEN": "yes"},
		Allow: func(string, []string) error { return nil },
	}}, fmt.Sprintf(`
		import("child_process").then(({default: cp}) => {
			console.log(cp.execFileSync(%q, %s).trim())
		})
	`, shell, args))
	want := "[yes][]"
	if runtime.GOOS == "windows" {
		// cmd.exe preserves an expansion for an undefined variable literally;
		// the secret value is still absent from the child environment.
		want = "[yes][%QJS_SECRET%]"
	}
	if out != want {
		t.Errorf("out = %q, want %q", out, want)
	}
}

func TestProcessEvents(t *testing.T) {
	t.Parallel()
	out, _ := run(t, stdlib.Config{Process: &stdlib.Process{}}, `
		process.on("custom", (a, b) => console.log("heard", a, b))
		console.log(process.emit("custom", 1, 2))
		console.log(process.emit("nobody-listening"))
		process.on("unhandledRejection", (reason, promise) => console.log("rejected:", reason.message, promise === child))
		const child = Promise.reject(new Error("nobody caught me")).then(() => {})
	`)
	want := "heard 1 2\ntrue\nfalse\nrejected: nobody caught me true"
	if out != want {
		t.Errorf("process events output =\n%s\nwant\n%s", out, want)
	}
}

func TestCrypto(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		import("crypto").then((crypto) => {
			// The digests of "abc", which are written down in the standards.
			console.log(crypto.createHash("sha256").update("abc").digest("hex"))
			console.log(crypto.createHash("sha1").update("abc").digest("hex"))
			console.log(crypto.createHash("md5").update("abc").digest("hex"))
			console.log(crypto.createHash("sha3-256").update("abc").digest("hex"))
			console.log(crypto.createHash("SHA-256").update("abc").digest("base64"))

			// A hash fed in pieces is the hash of the whole.
			const whole = crypto.createHash("sha256").update("hello world").digest("hex")
			const parts = crypto.createHash("sha256").update("hello ").update("world").digest("hex")
			console.log(whole === parts)

			// RFC 2202's second HMAC-MD5 case, and the same key over bytes.
			console.log(crypto.createHmac("md5", "Jefe").update("what do ya want for nothing?").digest("hex"))
			console.log(crypto.createHmac("sha256", new Uint8Array([1,2,3])).update("x").digest().length)

			// RFC 6070's first PBKDF2 case.
			console.log(crypto.pbkdf2Sync("password", "salt", 1, 20, "sha1").toString("hex"))

			console.log(crypto.timingSafeEqual(new Uint8Array([1,2]), new Uint8Array([1,2])),
			            crypto.timingSafeEqual(new Uint8Array([1,2]), new Uint8Array([1,3])))
			console.log(crypto.randomBytes(8).length, crypto.getHashes().includes("sha512"))
		})
	`)
	want := strings.Join([]string{
		"ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
		"a9993e364706816aba3e25717850c26c9cd0d89d",
		"900150983cd24fb0d6963f7d28e17f72",
		"3a985da74fe225b2045c172d6bd390bd855f086e3e9d525b46bfe24511431532",
		"ungWv48Bz+pBQUDeXa4iI7ADYaOWF3qctBD/YfIAFa0=",
		"true",
		"750c783e6ab0b503eaa86e310a5db738",
		"32",
		"0c60c80f961f0e71f3a9b524af6012062fe037a6",
		"true false",
		"8 true",
	}, "\n")
	if out != want {
		t.Errorf("crypto output =\n%s\nwant\n%s", out, want)
	}
}

// Crypto takes the bytes of every kind of view, of either realm, at the view's
// own offset, and fills those and no others. The rows are Node's answers.
func TestCryptoBytes(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("testdata/crypto/bytes.js")
	if err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile("testdata/crypto/bytes.txt")
	if err != nil {
		t.Fatal(err)
	}
	out, errOut := run(t, stdlib.Config{}, string(src))
	if errOut != "" {
		t.Errorf("reported: %s", errOut)
	}
	got, want := strings.Split(out, "\n"), strings.Split(strings.TrimSpace(strings.ReplaceAll(string(text), "\r", "")), "\n")
	if len(got) != len(want) {
		t.Fatalf("%d rows, want %d:\n%s", len(got), len(want), out)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got  %s\nwant %s", got[i], want[i])
		}
	}
}

// A buffer that has been given away has no bytes to hash or to fill, and is
// refused rather than taken for some other text.
func TestCryptoOfADetachedBuffer(t *testing.T) {
	t.Parallel()
	out, _ := run(t, stdlib.Config{}, `
		;(async () => {
			const c = await import("node:crypto"), {subtle} = globalThis.crypto
			const key = await subtle.importKey("raw", new Uint8Array([1]), {name: "HMAC", hash: "SHA-256"}, true, ["sign"])
			const calls = {
				update: (v) => c.createHash("sha256").update(v), createHmac: (v) => c.createHmac("sha256", v),
				pbkdf2Sync: (v) => c.pbkdf2Sync(v, "s", 1, 8, "sha256"), hkdfSync: (v) => c.hkdfSync("sha256", v, "s", "i", 8),
				timingSafeEqual: (v) => c.timingSafeEqual(v, v), randomFillSync: (v) => c.randomFillSync(v),
				getRandomValues: (v) => globalThis.crypto.getRandomValues(v), digest: (v) => subtle.digest("SHA-256", v),
				importKey: (v) => subtle.importKey("raw", v, "HKDF", false, ["deriveBits"]), sign: (v) => subtle.sign("HMAC", key, v),
			}
			for (const name in calls) {
				const said = []
				for (const make of [(b) => b, (b) => new Uint8Array(b), (b) => new Uint16Array(b), (b) => new DataView(b)]) {
					const b = new ArrayBuffer(8), v = make(b)
					b.transfer()
					try { await calls[name](v); said.push("taken") } catch (e) { said.push(e.constructor.name) }
				}
				console.log(name, ...said)
			}
		})()
	`)
	var want []string
	for _, name := range []string{"update", "createHmac", "pbkdf2Sync", "hkdfSync", "timingSafeEqual", "randomFillSync",
		"getRandomValues", "digest", "importKey", "sign"} {
		want = append(want, name+strings.Repeat(" TypeError", 4))
	}
	if out != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", out, strings.Join(want, "\n"))
	}
}

// scriptingReader is a host's random source that breaks the rule of
// Config.Random: it runs a function, which runs script, before it answers with
// sevens, and keeps what it was handed.
type scriptingReader struct {
	before func() error
	kept   []byte
}

func (r *scriptingReader) Read(b []byte) (int, error) {
	if f := r.before; f != nil {
		r.before = nil
		if err := f(); err != nil {
			return 0, err
		}
	}
	r.kept = b
	for i := range b {
		b[i] = 7
	}
	return len(b), nil
}

// TestCryptoRandomReaderRunsScript has the host's random source run script
// that takes the memory being filled away, moves it, shrinks it, grows it or
// freezes it, and close the runtime, or fail: what is there once it is done is
// written, and where the view is not there any more, nothing is, wherever its
// bytes have gone.
//
// It is a guard against a host that breaks the rule, no promise to one: a
// random source must never run script or use the runtime in any other way
// (Config.Random).
func TestCryptoRandomReaderRunsScript(t *testing.T) {
	t.Parallel()
	fills := map[string]string{
		"randomFillSync":  `c.randomFillSync(v)`,
		"getRandomValues": `crypto.getRandomValues(v)`,
	}
	const gone, sevens = "TypeError the buffer is detached, or no longer holds the view", "7,7,7,7"
	for _, c := range []struct{ name, view, before, want, holds string }{
		{"nothing", `new Uint8Array(b, 1, 4)`, ``, "filled", "0," + sevens + ",0,0,0"},
		{"transfer", `new Uint8Array(b)`, `held = b.transfer()`, gone, "0,0,0,0,0,0,0,0"},
		{"transferToImmutable", `new Uint8Array(b)`, `held = b.transferToImmutable()`, gone, "0,0,0,0,0,0,0,0"},
		{"structuredClone", `new Uint8Array(b)`, `held = structuredClone(b, {transfer: [b]})`, gone, "0,0,0,0,0,0,0,0"},
		{"shrunk below the view", `new Uint8Array(b, 0, 4)`, `b.resize(2)`, gone, "0,0"},
		{"shrunk under the view", `new Uint8Array(b)`, `b.resize(2)`, "RangeError the view became too short as it was filled", "0,0"},
		{"shrunk beside the view", `new Uint8Array(b, 0, 4)`, `b.resize(4)`, "filled", sevens},
		{"shrunk and grown", `new Uint8Array(b, 0, 4)`, `b.resize(0); b.resize(5)`, "filled", sevens + ",0"},
		{"grown to other memory", `new Uint8Array(b, 0, 4)`, `b.resize(4096); held = b.slice(0, 8)`, "filled", ""},
		{"filled meanwhile", `new Uint8Array(b, 0, 4)`, `c.randomFillSync(new Uint8Array(b))`, "filled", sevens + "," + sevens},
		{"thrown", `new Uint8Array(b)`, `throw new EvalError("no entropy")`, "EvalError no entropy", "0,0,0,0,0,0,0,0"},
	} {
		for name, fill := range fills {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				rt := quickjs.New()
				defer rt.Close()
				random := &scriptingReader{}
				if err := stdlib.Install(rt, stdlib.Config{Random: random, Loop: stdlib.NewLoop(rt)}); err != nil {
					t.Fatal(err)
				}
				if _, err := rt.EvalModule("<setup>", `import * as c from "node:crypto"; globalThis.c = c`); err != nil {
					t.Fatal(err)
				}
				if _, err := rt.Eval(`const b = new ArrayBuffer(8, {maxByteLength: 8192}), v = ` + c.view + `; let held = b`); err != nil {
					t.Fatal(err)
				}
				random.before = func() error { _, err := rt.Eval(c.before); return err }
				got, err := rt.Eval(`(() => { try { return ` + fill + ` === v ? "filled" : "?" } catch (e) { return e.name + " " + e.message } })()`)
				if err != nil {
					t.Fatal(err)
				}
				if got.String() != c.want {
					t.Errorf("%s, want %s", got, c.want)
				}
				holds := c.holds
				if c.name == "grown to other memory" {
					got, err = rt.Eval(`String(new Uint8Array(b, 0, 8)) + " " + b.byteLength`)
					holds = sevens + ",0,0,0,0 4096"
				} else {
					got, err = rt.Eval(`String(new Uint8Array(held))`)
				}
				if err != nil || got.String() != holds {
					t.Errorf("the memory holds %s, %v, want %s", got, err, holds)
				}
				// What the reader was handed is no memory of the script's.
				for i := range random.kept {
					random.kept[i] = 9
				}
				if got, err = rt.Eval(`new Uint8Array(held).includes(9) || !b.detached && new Uint8Array(b).includes(9)`); err != nil || got.Bool() {
					t.Errorf("the reader still writes to the script's memory (%v)", err)
				}
			})
		}
	}
	for name, fill := range fills {
		t.Run("closed/"+name, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New()
			defer rt.Close()
			random := &scriptingReader{}
			if err := stdlib.Install(rt, stdlib.Config{Random: random, Loop: stdlib.NewLoop(rt)}); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.EvalModule("<setup>", `import * as c from "node:crypto"; globalThis.c = c`); err != nil {
				t.Fatal(err)
			}
			random.before = func() error { rt.Close(); return nil }
			if _, err := rt.Eval(`const v = new Uint8Array(8); ` + fill); err == nil {
				t.Error("no error of a runtime closed as it filled")
			}
		})
	}
}

// TestHostWritesNoImmutableBuffer pins that what the host writes into a script's
// memory, random bytes and encodeInto's text, refuses an immutable buffer, the
// host's read-only memory too, and that a random fill asks a size's valueOf
// before it looks at the memory.
func TestHostWritesNoImmutableBuffer(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if err := stdlib.Install(rt, stdlib.Config{Loop: stdlib.NewLoop(rt)}); err != nil {
		t.Fatal(err)
	}
	memory := make([]byte, 8)
	if err := rt.Set("host", rt.NewArrayBuffer(memory, quickjs.ShareMemoryReadOnly)); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.EvalModule("<setup>", `import * as c from "node:crypto"; globalThis.c = c`); err != nil {
		t.Fatal(err)
	}
	got, err := rt.Eval(`{
		const said = [], step = (f) => { try { f(); said.push("taken") } catch (e) { said.push(e.name) } }
		const kept = new ArrayBuffer(8).transferToImmutable()
		for (const b of [host, kept]) {
			step(() => crypto.getRandomValues(new Uint8Array(b)))
			step(() => c.randomFillSync(new Uint8Array(b)))
			step(() => c.randomFillSync(new DataView(b)))
			step(() => c.randomFillSync(b))
			step(() => new TextEncoder().encodeInto("a", new Uint8Array(b)))
		}
		const b = new ArrayBuffer(8, {maxByteLength: 8})
		step(() => c.randomFillSync(new Uint8Array(b), 0, {valueOf() { b.resize(2); return 8 }}))
		step(() => c.randomFillSync(new Uint8Array(b), 0, {valueOf() { throw new EvalError() }}))
		said.push(new Uint8Array(kept).some(x => x), new Uint8Array(b).some(x => x))
		said.join(" ")
	}`)
	want := strings.Repeat("TypeError ", 10) + "RangeError EvalError false false"
	if err != nil || got.String() != want {
		t.Errorf("got  %v, %v\nwant %s", got, err, want)
	}
	if !bytes.Equal(memory, make([]byte, 8)) {
		t.Errorf("the host's read-only memory was written: %v", memory)
	}
}

// The entropy is the host's, so a host that wants a program to run the same way
// twice can arrange it.
func TestCryptoUsesTheHostsRandomness(t *testing.T) {
	out, _ := run(t, stdlib.Config{Random: rand.New(rand.NewSource(1))}, `
		import("crypto").then((crypto) => {
			console.log(crypto.randomBytes(4).toString("hex"))
			console.log(crypto.randomInt(0, 100) < 100)
		})
	`)
	first, _, _ := strings.Cut(out, "\n")
	again, _ := run(t, stdlib.Config{Random: rand.New(rand.NewSource(1))}, `
		import("crypto").then((c) => console.log(c.randomBytes(4).toString("hex")))
	`)
	if first != strings.TrimSpace(again) {
		t.Errorf("the same source gave %q then %q", first, again)
	}
	if len(first) != 8 {
		t.Errorf("randomBytes(4) printed %q", first)
	}
}

// Deriving a key is slow on purpose, so the callback forms hand it back rather
// than pretending the work was free.
func TestCryptoAsyncForms(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		import("crypto").then((crypto) => {
			const {promisify} = {promisify: (fn) => (...a) =>
				new Promise((res, rej) => fn(...a, (e, v) => e ? rej(e) : res(v)))}
			promisify(crypto.pbkdf2)("password", "salt", 2, 20, "sha1")
				.then(key => console.log(key.toString("hex")))
			promisify(crypto.randomBytes)(4).then(b => console.log(b.length))
			promisify(crypto.hkdf)("sha256", "secret", "salt", "info", 16)
				.then(b => console.log(new Uint8Array(b).length))
		})
	`)
	want := "ea6c014dc72d6f8ccd1ed92ace1d41f0d8de8957\n4\n16"
	if out != want {
		t.Errorf("out =\n%s\nwant\n%s", out, want)
	}
}

// The web's subtle signs and derives with the same primitives, which is what a
// program written for a browser or a worker reaches for.
func TestSubtleCrypto(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		;(async () => {
			const enc = new TextEncoder()
			const key = await crypto.subtle.importKey(
				"raw", enc.encode("Jefe"), {name: "HMAC", hash: "SHA-256"}, true, ["sign", "verify"])

			const sig = await crypto.subtle.sign("HMAC", key, enc.encode("what do ya want for nothing?"))
			const hex = [...new Uint8Array(sig)].map(b => b.toString(16).padStart(2, "0")).join("")
			console.log(hex)
			console.log(await crypto.subtle.verify("HMAC", key, sig, enc.encode("what do ya want for nothing?")))
			console.log(await crypto.subtle.verify("HMAC", key, sig, enc.encode("something else")))

			// The key came back out the way it went in.
			const back = new Uint8Array(await crypto.subtle.exportKey("raw", key))
			console.log(new TextDecoder().decode(back))

			// RFC 6070 again, through the web's spelling of it.
			const base = await crypto.subtle.importKey(
				"raw", enc.encode("password"), "PBKDF2", false, ["deriveBits"])
			const bits = await crypto.subtle.deriveBits(
				{name: "PBKDF2", salt: enc.encode("salt"), iterations: 1, hash: "SHA-1"}, base, 160)
			console.log([...new Uint8Array(bits)].map(b => b.toString(16).padStart(2, "0")).join(""))

			// A key that may not leave is not handed over.
			try { await crypto.subtle.exportKey("raw", base) }
			catch (e) { console.log(e.constructor.name) }

			const derived = await crypto.subtle.deriveKey(
				{name: "HKDF", salt: enc.encode("salt"), info: enc.encode("info"), hash: "SHA-256"},
				await crypto.subtle.importKey("raw", enc.encode("secret"), "HKDF", false, ["deriveKey"]),
				{name: "HMAC", hash: "SHA-256", length: 256}, false, ["sign"])
			console.log((await crypto.subtle.sign("HMAC", derived, enc.encode("x"))).byteLength)

			// And the digest that was there before still is.
			console.log(new Uint8Array(await crypto.subtle.digest("SHA-256", enc.encode("abc")))[0])
		})()
	`)
	want := strings.Join([]string{
		"5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843",
		"true",
		"false",
		"Jefe",
		"0c60c80f961f0e71f3a9b524af6012062fe037a6",
		"TypeError",
		"32",
		"186",
	}, "\n")
	if out != want {
		t.Errorf("subtle output =\n%s\nwant\n%s", out, want)
	}
}

func TestStreams(t *testing.T) {
	out, errOut := run(t, stdlib.Config{}, `
		;(async () => {
			// A source that is pulled, read to the end.
			let pulls = 0
			const counted = new ReadableStream({
				pull(c) {
					pulls++
					if (pulls > 3) { c.close(); return }
					c.enqueue(pulls)
				},
			})
			const seen = []
			for await (const n of counted) seen.push(n)
			console.log(seen.join(","), pulls > 3)

			// A reader, by hand.
			const reader = ReadableStream.from(["a", "b"]).getReader()
			console.log((await reader.read()).value, (await reader.read()).value,
			            (await reader.read()).done)

			// A stream is locked while a reader holds it.
			const locked = ReadableStream.from([1])
			const r2 = locked.getReader()
			console.log(locked.locked)
			try { locked.getReader() } catch (e) { console.log(e.constructor.name) }
			r2.releaseLock()
			console.log(locked.locked)

			// Writing, with the sink seeing one chunk at a time in order.
			const written = []
			const sink = new WritableStream({
				write(chunk) {
					return new Promise(resolve => {
						// A slow sink still receives its chunks in order.
						setTimeout(() => { written.push(chunk); resolve() }, 0)
					})
				},
				close() { written.push("closed") },
			})
			const writer = sink.getWriter()
			writer.write("one"); writer.write("two")
			await writer.close()
			console.log(written.join(" "))

			// Through a transform and out the other side.
			const upper = new TransformStream({
				transform(chunk, c) { c.enqueue(chunk.toUpperCase()) },
				flush(c) { c.enqueue("!") },
			})
			const pieces = []
			await ReadableStream.from(["ab", "cd"])
				.pipeThrough(upper)
				.pipeTo(new WritableStream({write: (c) => { pieces.push(c) }}))
			console.log(pieces.join(""))

			// Text in, bytes out, and back again -- including a character split
			// across two chunks.
			const bytes = new TextEncoder().encode("héllo")
			const halves = ReadableStream.from([bytes.slice(0, 2), bytes.slice(2)])
			let text = ""
			for await (const s of halves.pipeThrough(new TextDecoderStream())) text += s
			console.log(text, text.length)

			// tee gives two streams that see the same chunks.
			const [a, b] = ReadableStream.from([1, 2, 3]).tee()
			const drain = async (s) => { const o = []; for await (const v of s) o.push(v); return o }
			console.log((await Promise.all([drain(a), drain(b)])).map(x => x.join("")).join(" "))

			// An error travels to whoever was reading.
			const broken = new ReadableStream({start(c) { c.error(new Error("the source failed")) }})
			try { await broken.getReader().read() } catch (e) { console.log(e.message) }

			// Cancelling tells the source.
			let told = null
			const cancellable = new ReadableStream({cancel(reason) { told = reason }})
			await cancellable.cancel("no longer wanted")
			console.log(told)
		})()
	`)
	want := strings.Join([]string{
		"1,2,3 true",
		"a b true",
		"true",
		"TypeError",
		"false",
		"one two closed",
		"ABCD!",
		"héllo 5",
		"123 123",
		"the source failed",
		"no longer wanted",
	}, "\n")
	if out != want {
		t.Errorf("streams output =\n%s\nwant\n%s\nstderr: %s", out, want, errOut)
	}
}

// TestStreamFailures runs testdata/streams/failures.js: what each promise of
// a stream's two sides settles with where start, transform, flush, cancel or
// a sink's method throws or rejects, where one side is cancelled or aborted,
// and through pipeTo and pipeThrough. The answers in failures.txt are
// Node's.
func TestStreamFailures(t *testing.T) {
	t.Parallel()
	streamRows(t, "failures")
}

// TestStreamLoops runs testdata/streams/iterate.js: what a loop over a
// stream comes to, and whether it lets go of the stream, where the stream
// ends or fails and where the loop breaks, throws or returns, by what the
// source's cancel does and with preventCancel. The answers in iterate.txt
// are Node's.
func TestStreamLoops(t *testing.T) {
	t.Parallel()
	streamRows(t, "iterate")
}

// TestStreamOverlaps runs testdata/streams/overlap.js: calls of a stream's
// iterator made one over another, among chunks, ends and turns, in 38 rows
// written out and 400 random ones. The answers in overlap.txt are the
// standard's steps', over Node's streams. The script says which sequences it
// leaves out, and why.
func TestStreamOverlaps(t *testing.T) {
	t.Parallel()
	streamRows(t, "overlap")
}

// TestStreamCodecs runs testdata/streams/codecs.js: text cut between the
// halves of a surrogate pair through a TextEncoderStream, what a
// TextDecoder and its stream take for bytes, and what a DecompressionStream
// makes of data that is whole, cut, followed by more, or none. The answers
// in codecs.txt are Node's.
func TestStreamCodecs(t *testing.T) {
	t.Parallel()
	streamRows(t, "codecs")
}

// TestViewsWithALengthOfTheirOwn holds that what takes a caller's bytes takes
// the view's, whatever a class of the caller's says its length is.
func TestViewsWithALengthOfTheirOwn(t *testing.T) {
	t.Parallel()
	const want = `abcd 97,98,99,100 4 ébc abcdabcd 4 abcd abcdabcd abcd abcdefgh`
	out, errOut := run(t, stdlib.Config{}, `
		async function views(n) {
			class View extends Uint8Array { get length() { return n } }
			const v = View.from([97, 98, 99, 100]), out = []
			const stream = (...chunks) => new ReadableStream({start(c) { for (const x of chunks) c.enqueue(x); c.close() }})
			out.push(new TextDecoder().decode(v))
			const into = new View(4)
			const {written} = new TextEncoder().encodeInto("abcdef", into)
			out.push([...into].join(), written)
			const d = new TextDecoder()
			out.push(d.decode(new Uint8Array([0xc3]), {stream: true}) + d.decode(View.from([0xa9, 98, 99])))
			out.push(await new Blob([v, v]).text(), new Blob([v]).size)
			out.push(await new Response(v).text(), await new Response(stream(v, v)).text())
			out.push(await new Response(stream(v).pipeThrough(new CompressionStream("deflate")).pipeThrough(new DecompressionStream("deflate"))).text())
			const packed = new Uint8Array(await new Response(stream(new TextEncoder().encode("abcdefgh")).pipeThrough(new CompressionStream("gzip"))).arrayBuffer())
			out.push(await new Response(stream(View.from(packed)).pipeThrough(new DecompressionStream("gzip"))).text())
			return out.join(" ")
		}
		views(2).then(s => { console.log(s); return views(9) }).then(s => console.log(s))
	`)
	if out != want+"\n"+want || errOut != "" {
		t.Errorf("got %q, errors %q\nwant %q twice", out, errOut, want)
	}
}

// TestNodesViewsWithALengthOfTheirOwn holds that Buffer, the console and util's
// comparison go by the elements a typed array has, whatever its class says its
// length is.
func TestNodesViewsWithALengthOfTheirOwn(t *testing.T) {
	t.Parallel()
	const want = `abcd abcd abcdabcd abcdabc true false true false
View(4) [ 97, 98, 99, 100 ]
3 true`
	out, errOut := run(t, stdlib.Config{}, `
		Promise.all([import("node:buffer"), import("node:util")]).then(([{Buffer}, {isDeepStrictEqual}]) => {
		for (const n of [2, 9]) {
			class View extends Uint8Array { get length() { return n } }
			class Words extends Uint16Array { get length() { return n } }
			const all = [97, 98, 99, 100], v = View.from(all), b = Buffer.from("abcd")
			console.log(String(Buffer.from(v)), String(Buffer.from(Words.from(all))), String(Buffer.concat([v, v])), String(Buffer.concat([v, v], 7)),
				b.equals(v), Buffer.from("ab").equals(v), isDeepStrictEqual(v, View.from(all)), isDeepStrictEqual(v, View.from([97, 98, 99, 101])))
			console.log(v)
			console.log(Buffer.from([1, 2, 3]).length, isDeepStrictEqual([1, 2], [1, 2]))
		}
		})
	`)
	if out != want+"\n"+want || errOut != "" {
		t.Errorf("got\n%s\nerrors %q\nwant twice\n%s", out, errOut, want)
	}
}

// TestResponseBody runs testdata/streams/body.js: whether a Response's body
// is used, and what it still gives, after it was read, or looked at, or its
// stream was read, looped over, cancelled, split, piped or let go of, and
// after a clone. The answers in body.txt are Node's.
func TestResponseBody(t *testing.T) {
	t.Parallel()
	streamRows(t, "body")
}

// TestBufferBytes runs testdata/streams/buffers.js: whether a Blob, a File, a
// body, a compression stream and zlib take the bytes of a buffer or a view, of
// this realm or of another, of shared memory, or detached. The answers in
// buffers.txt are Node's.
func TestBufferBytes(t *testing.T) {
	t.Parallel()
	streamRows(t, "buffers")
}

// TestBufferAsks runs testdata/streams/asks.js: what Buffer, util.types, the
// decoder and the deep comparisons make of a buffer or a view of this
// realm, of another, or of a class that overrides what it says of itself. The
// answers in asks.txt are Node's.
func TestBufferAsks(t *testing.T) {
	t.Parallel()
	streamRows(t, "asks")
}

// TestConsoleBuffers pins how the console prints a buffer and a view: the same
// whatever realm it is of.
func TestConsoleBuffers(t *testing.T) {
	t.Parallel()
	out, errOut := run(t, stdlib.Config{}, `
		import("node:vm").then(({runInNewContext}) => {
			for (const src of ["new ArrayBuffer(4)", "new SharedArrayBuffer(4)", "new DataView(new ArrayBuffer(4))", "new Uint16Array([1, 2])", "[new ArrayBuffer(2)]"]) {
				console.log((0, eval)(src), runInNewContext(src))
			}
		})
	`)
	want := strings.Join([]string{
		"ArrayBuffer { byteLength: 4 } ArrayBuffer { byteLength: 4 }",
		"SharedArrayBuffer { byteLength: 4 } SharedArrayBuffer { byteLength: 4 }",
		"DataView {} DataView {}",
		"Uint16Array(2) [ 1, 2 ] Uint16Array(2) [ 1, 2 ]",
		"[ ArrayBuffer { byteLength: 2 } ] [ ArrayBuffer { byteLength: 2 } ]",
	}, "\n")
	if out != want || errOut != "" {
		t.Errorf("console output =\n%s\nwant\n%s\n%s", out, want, errOut)
	}
}

// TestSymbolIsNoText runs testdata/streams/symbols.js: an interface that takes a
// string throws a TypeError of a symbol. The answers in symbols.txt are Node's,
// but for TextEncoderStream, which there takes one where the standard has none.
func TestSymbolIsNoText(t *testing.T) {
	t.Parallel()
	streamRows(t, "symbols")
	out, errOut := run(t, stdlib.Config{}, `
		const {readable, writable} = new TextEncoderStream()
		readable.getReader().read().catch(() => {})
		writable.getWriter().write(Symbol()).then(() => console.log("taken"), (e) => console.log(e.name))
	`)
	if out != "TypeError" || errOut != "" {
		t.Errorf("TextEncoderStream of a symbol: %q %q", out, errOut)
	}
}

// streamRows holds the rows the script name of testdata/streams prints to
// those beside it.
func streamRows(t *testing.T, name string, cfg ...stdlib.Config) {
	t.Helper()
	src, err := os.ReadFile("testdata/streams/" + name + ".js")
	if err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile("testdata/streams/" + name + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	out, errOut := run(t, append(cfg, stdlib.Config{})[0], string(src))
	if errOut != "" {
		t.Errorf("reported: %s", errOut)
	}
	got, want := strings.Split(out, "\n"), strings.Split(strings.TrimSpace(strings.ReplaceAll(string(text), "\r", "")), "\n")
	if len(got) != len(want) {
		t.Fatalf("%d rows, want %d:\n%s", len(got), len(want), out)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got  %s\nwant %s", got[i], want[i])
		}
	}
}

// TestStreamOptionReads runs testdata/streams/reads.js: which members of a
// source, a sink, a transformer and a strategy a constructor reads, how often
// and in what order. The answers in reads.txt are Node's.
func TestStreamOptionReads(t *testing.T) {
	t.Parallel()
	streamRows(t, "reads")
}

// TestStreamPipeWrites runs testdata/streams/pipes.js: that a pipe writes a
// chunk outside the source's enqueue, and what a reader and a writer are made
// of. The answers in pipes.txt are Node's.
func TestStreamPipeWrites(t *testing.T) {
	t.Parallel()
	streamRows(t, "pipes")
}

// TestStreamEnds runs testdata/streams/ends.js: how a stream's failure, end and
// cancel reach whoever waits for them. The answers in ends.txt are Node's.
func TestStreamEnds(t *testing.T) {
	t.Parallel()
	streamRows(t, "ends")
}

// A slow consumer holds a fast producer back, which is the point of a stream
// rather than an array.
func TestStreamsBackpressure(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		;(async () => {
			let made = 0
			const source = new ReadableStream({
				pull(c) { c.enqueue(++made) },
			}, {highWaterMark: 2})

			// Nothing has been asked for yet beyond the mark.
			await new Promise(r => setTimeout(r, 0))
			console.log(made <= 3, made > 0)

			const reader = source.getReader()
			await reader.read()
			await reader.read()
			console.log(made <= 5)

			// A writable stream reports how much room is left.
			const w = new WritableStream({write: () => new Promise(() => {})}, {highWaterMark: 2})
			const writer = w.getWriter()
			console.log(writer.desiredSize)
			writer.write("a")
			console.log(writer.desiredSize)
			writer.write("b")
			console.log(writer.desiredSize)

			// ready is only settled when there is room again.
			let free = false
			writer.ready.then(() => { free = true })
			await new Promise(r => setTimeout(r, 0))
			console.log("room:", free)
		})()
	`)
	want := "true true\ntrue\n2\n1\n0\nroom: false"
	if out != want {
		t.Errorf("backpressure output =\n%s\nwant\n%s", out, want)
	}
}

// A body is bytes or a stream of them, and the two are the same body seen from
// different ends.
func TestStreamingBodies(t *testing.T) {
	out, errOut := run(t, stdlib.Config{
		Fetch: &stdlib.Fetch{},
		Serve: &stdlib.Serve{Allow: func(string) error { return nil }},
	}, `
		;(async () => {
			// A response built from a stream.
			const made = new Response(ReadableStream.from([
				new TextEncoder().encode("one "),
				new TextEncoder().encode("two"),
			]))
			console.log(await made.text())

			// And read the other way, a chunk at a time.
			const chunks = []
			for await (const c of new Response("hello").body) chunks.push(c.length)
			console.log(chunks.join(","))

			// A body with nothing in it is null, not an empty stream.
			console.log(new Response(null).body === null)

			// Reading a body twice is an error whichever way it is read.
			const once = new Response("x")
			await once.text()
			try { await once.text() } catch (e) { console.log(e.constructor.name) }

			// A clone of an unread stream body gives both halves.
			const original = new Response(ReadableStream.from([new Uint8Array([104, 105])]))
			const copy = original.clone()
			console.log(await original.text(), await copy.text())

			// Over the network: a handler that answers with a stream, read back
			// through fetch as a stream.
			const server = serve({port: 0}, async (request) => {
				const sent = await request.text()
				return new Response(ReadableStream.from(
					[...sent].map(ch => new TextEncoder().encode(ch.toUpperCase()))))
			})
			const res = await fetch(server.url, {method: "POST", body: "abc"})
			let got = ""
			for await (const chunk of res.body) got += new TextDecoder().decode(chunk)
			console.log(got)

			// A request body given as a stream is gathered before it is sent.
			const echo = await fetch(server.url, {
				method: "POST",
				body: ReadableStream.from([new TextEncoder().encode("de")]),
			})
			console.log(await echo.text())
			server.close()
		})()
	`)
	want := strings.Join([]string{
		"one two",
		"5",
		"true",
		"TypeError",
		"hi hi",
		"ABC",
		"DE",
	}, "\n")
	if out != want {
		t.Errorf("streaming bodies =\n%s\nwant\n%s\nstderr: %s", out, want, errOut)
	}
}

func TestCompression(t *testing.T) {
	out, errOut := run(t, stdlib.Config{}, `
		;(async () => {
			const zlib = (await import("zlib")).default
			const text = "the same sentence, over and over. ".repeat(50)

			// Every framing survives the round trip, and is smaller than what
			// went in.
			for (const [pack, unpack] of [["gzipSync", "gunzipSync"],
			                              ["deflateSync", "inflateSync"],
			                              ["deflateRawSync", "inflateRawSync"]]) {
				const packed = zlib[pack](text)
				const back = zlib[unpack](packed).toString()
				console.log(pack, back === text, packed.length < text.length)
			}

			// gzip's magic number, so it really is the format it says.
			const gz = zlib.gzipSync("x")
			console.log(gz[0] === 0x1f && gz[1] === 0x8b)

			// unzip takes either framing.
			console.log(zlib.unzipSync(zlib.gzipSync("a")).toString(),
			            zlib.unzipSync(zlib.deflateSync("b")).toString())

			// Through the streams, where the data is compressed as it goes.
			const gather = async (stream) => {
				const chunks = []
				let total = 0
				for await (const c of stream) { chunks.push(c); total += c.length }
				const out = new Uint8Array(total)
				let at = 0
				for (const c of chunks) { out.set(c, at); at += c.length }
				return out
			}
			const source = ReadableStream.from(
				[..."abcdefghij"].map(c => new TextEncoder().encode(c.repeat(100))))
			const packed = await gather(source.pipeThrough(new CompressionStream("gzip")))
			const unpacked = new TextDecoder().decode(await gather(
				ReadableStream.from([packed]).pipeThrough(new DecompressionStream("gzip"))))
			console.log(packed.length < 1000, unpacked.length, unpacked.slice(0, 3))

			// Something that is not compressed data says so rather than
			// producing nonsense.
			try { zlib.gunzipSync(new Uint8Array([1, 2, 3])) }
			catch (e) { console.log("refused:", e.constructor.name) }

			// And the callback form node code is written against.
			zlib.gzip("cb", (err, packed) =>
				zlib.gunzip(packed, (err2, back) => console.log("callback:", back.toString())))
		})()
	`)
	want := strings.Join([]string{
		"gzipSync true true",
		"deflateSync true true",
		"deflateRawSync true true",
		"true",
		"a b",
		"true 1000 aaa",
		"refused: Error",
		"callback: cb",
	}, "\n")
	if out != want {
		t.Errorf("compression output =\n%s\nwant\n%s\nstderr: %s", out, want, errOut)
	}
}

func TestExtraModules(t *testing.T) {
	out, errOut := run(t, stdlib.Config{}, `
		;(async () => {
			const qs = (await import("querystring")).default
			// A key that appears twice becomes an array, which is where this
			// differs from URLSearchParams.
			const parsed = qs.parse("a=1&b=two&a=3&empty")
			console.log(parsed.a.join("+"), parsed.b, JSON.stringify(parsed.empty))
			console.log(qs.stringify({name: "a b", tags: ["x", "y"]}))
			console.log(qs.parse(qs.stringify({q: "a+b&c=d"})).q)

			const {StringDecoder} = await import("string_decoder")
			const d = new StringDecoder("utf8")
			const bytes = new TextEncoder().encode("héllo")
			// A character split across two writes is not two replacements.
			console.log(d.write(bytes.slice(0, 2)) + d.write(bytes.slice(2)))

			const url = (await import("url")).default
			console.log(url.fileURLToPath("file:///tmp/a%20b.txt"))
			console.log(url.pathToFileURL("/tmp/a b.txt").href)
			console.log(url.resolve("https://example.com/a/b", "../c"))
		})()
	`)
	want := strings.Join([]string{
		"1+3 two \"\"",
		"name=a+b&tags=x&tags=y",
		"a+b&c=d",
		"héllo",
		"/tmp/a b.txt",
		"file:///tmp/a%20b.txt",
		"https://example.com/c",
	}, "\n")
	if out != want {
		t.Errorf("extras output =\n%s\nwant\n%s\nstderr: %s", out, want, errOut)
	}
}

// The timer modules are only there when there is a loop to run them on.
func TestTimerModules(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	var outBuf bytes.Buffer
	loop := stdlib.NewLoop(rt)
	if err := stdlib.Install(rt, stdlib.Config{Stdout: &outBuf, Loop: loop}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`
		;(async () => {
			const {setTimeout: delay, setInterval: every, scheduler} =
				await import("timers/promises")
			const started = Date.now()
			console.log(await delay(5, "waited"))
			console.log(Date.now() - started >= 4)

			let ticks = 0
			for await (const _ of every(1)) { if (++ticks === 3) break }
			console.log("ticks:", ticks)

			await scheduler.yield()
			console.log("yielded")

			// An abort stops the wait rather than leaving it pending.
			const ac = new AbortController()
			const waiting = delay(10_000, null, {signal: ac.signal})
			ac.abort()
			try { await waiting } catch (e) { console.log("aborted") }

			const timers = (await import("timers")).default
			timers.setImmediate(() => console.log("immediate"))
		})()
	`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := loop.Run(ctx); err != nil {
		t.Fatal(err)
	}
	want := "waited\ntrue\nticks: 3\nyielded\naborted\nimmediate"
	if got := strings.TrimSpace(outBuf.String()); got != want {
		t.Errorf("timers output =\n%s\nwant\n%s", got, want)
	}
}

// Without a loop there is nothing to run a timer on, so the modules that are
// only timers are not there to import.
func TestTimerModulesNeedALoop(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	var out bytes.Buffer
	if err := stdlib.Install(rt, stdlib.Config{Stdout: &out}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`
		import("timers/promises").then(
			() => console.log("IMPORTED"),
			(e) => console.log("not installed"))
	`); err != nil {
		t.Fatal(err)
	}
	rt.RunJobs()
	if got := strings.TrimSpace(out.String()); got != "not installed" {
		t.Errorf("out = %q", got)
	}
	// What is not a timer is still there.
	if _, err := rt.Eval(`import("querystring")`); err != nil {
		t.Errorf("querystring without a loop: %v", err)
	}
}

// Work that has been posted is run even if the goroutine that posted it
// finished first: a loop that decided the program was over in that moment
// would drop the answer a promise was waiting for.
func TestLoopKeepsPostedWork(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	loop := stdlib.NewLoop(rt)

	ran := make(chan struct{})
	loop.Begin()
	go func() {
		loop.Post(func() { close(ran) })
		loop.Done()
	}()
	// The goroutine is given time to post and finish, so the loop starts with
	// nothing outstanding but a full queue.
	time.Sleep(20 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := loop.Run(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ran:
	default:
		t.Error("the posted work was dropped")
	}
}

// A response is read as it arrives rather than gathered first, so a body larger
// than anything the runtime would hold still goes through a chunk at a time.
// A response cut off part way is read to a TypeError, as Node words it:
// "terminated", with what went wrong as its cause.
func TestFetchBodyCutOff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-length", "100")
		w.Write([]byte("0123456789"))
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	defer srv.Close()

	out, errOut := run(t, stdlib.Config{Fetch: &stdlib.Fetch{}}, `
		;(async () => {
			const res = await fetch("`+srv.URL+`")
			try { await res.text(); console.log("read it all") }
			catch (e) {
				console.log(e instanceof TypeError, e.message, e.cause instanceof Error, Object.keys(e).length)
			}
		})()
	`)
	if want := "true terminated true 0"; out != want {
		t.Errorf("cut-off body = %q, want %q\nstderr: %s", out, want, errOut)
	}
}

func TestFetchStreamsTheResponse(t *testing.T) {
	const chunks, size = 40, 8 << 10
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/octet-stream")
		flusher, _ := w.(http.Flusher)
		piece := bytes.Repeat([]byte("x"), size)
		for i := 0; i < chunks; i++ {
			w.Write(piece)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	out, errOut := run(t, stdlib.Config{Fetch: &stdlib.Fetch{}}, `
		;(async () => {
			const res = await fetch("`+srv.URL+`")
			let total = 0, pieces = 0
			for await (const chunk of res.body) { total += chunk.length; pieces++ }
			console.log(total, pieces > 1, res.bodyUsed)

			// A body nobody wants is cancelled rather than read.
			const dropped = await fetch("`+srv.URL+`")
			await dropped.body.cancel()
			console.log("cancelled")

			// And the whole of one still comes back whole.
			console.log((await (await fetch("`+srv.URL+`")).arrayBuffer()).byteLength)
		})()
	`)
	want := strings.Join([]string{
		"327680 true true",
		"cancelled",
		"327680",
	}, "\n")
	if out != want {
		t.Errorf("streamed response =\n%s\nwant\n%s\nstderr: %s", out, want, errOut)
	}
}

// What a script may read is bounded whether it arrives whole or in pieces.
func TestFetchBodyLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte("y"), 100<<10))
	}))
	defer srv.Close()

	out, _ := run(t, stdlib.Config{Fetch: &stdlib.Fetch{MaxBodyBytes: 1024}}, `
		fetch("`+srv.URL+`").then(r => r.text()).then(t => console.log(t.length))
	`)
	if out != "1024" {
		t.Errorf("out = %q, want the body cut off at the limit", out)
	}
}

// A handler that answers with a stream is answering as it goes: the client sees
// the first piece before the handler has produced the second. If the answer
// were gathered first this deadlocks, which is the point of the test.
func TestServeStreamsTheAnswer(t *testing.T) {
	out, errOut := run(t, stdlib.Config{
		Fetch: &stdlib.Fetch{},
		Serve: &stdlib.Serve{Allow: func(string) error { return nil }},
	}, `
		;(async () => {
			const enc = new TextEncoder(), dec = new TextDecoder()
			let clientHasRead
			const read = new Promise(resolve => { clientHasRead = resolve })

			const server = serve({port: 0}, () => new Response(new ReadableStream({
				async start(controller) {
					controller.enqueue(enc.encode("first "))
					// Nothing more is made until the client has taken that.
					await read
					controller.enqueue(enc.encode("second"))
					controller.close()
				},
			}), {headers: {"content-type": "text/plain"}}))

			const res = await fetch(server.url)
			console.log(res.headers.get("content-type"))
			const reader = res.body.getReader()
			const a = await reader.read()
			clientHasRead()
			const b = await reader.read()
			const c = await reader.read()
			console.log(dec.decode(a.value) + dec.decode(b.value), c.done)

			// A handler that fails part way through breaks the connection, so
			// that the client can tell a short answer from a whole one.
			let clientHasSome
			const some = new Promise(resolve => { clientHasSome = resolve })
			const broken = serve({port: 0}, () => new Response(new ReadableStream({
				async start(controller) {
					controller.enqueue(enc.encode("partial"))
					await some
					controller.error(new Error("the source gave up"))
				},
			})))
			const half = await fetch(broken.url)
			const halfReader = half.body.getReader()
			console.log("received:", dec.decode((await halfReader.read()).value))
			clientHasSome()
			try {
				const more = await halfReader.read()
				console.log("ended tidily:", more.done)
			} catch (e) {
				console.log("cut off")
			}

			server.close()
			broken.close()
		})()
	`)
	want := strings.Join([]string{
		"text/plain",
		"first second true",
		"received: partial",
		"cut off",
	}, "\n")
	if out != want {
		t.Errorf("streamed answer =\n%s\nwant\n%s\nstderr: %s", out, want, errOut)
	}
}

// A file is read and written a piece at a time, so serving something larger
// than memory is a pipe rather than a copy.
func TestFileStreams(t *testing.T) {
	dir := t.TempDir()
	big := strings.Repeat("a line of text that is repeated\n", 5000)
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}

	out, errOut := run(t, stdlib.Config{
		FS:    &stdlib.FS{Root: dir},
		Fetch: &stdlib.Fetch{},
		Serve: &stdlib.Serve{Allow: func(string) error { return nil }},
	}, `
		;(async () => {
			const fs = (await import("fs")).default

			// Read in pieces: more than one, and the whole of it.
			let pieces = 0, total = 0
			for await (const chunk of fs.createReadStream("/big.txt")) {
				pieces++
				total += chunk.length
			}
			console.log(pieces > 1, total)

			// A range of it, which is what a partial request needs.
			// end is the last byte wanted, not the one after it.
			const head = fs.createReadStream("/big.txt", {start: 2, end: 5})
			const reader = head.getReader()
			console.log(new TextDecoder().decode((await reader.read()).value))

			// Written the same way, through a pipe.
			await fs.createReadStream("/big.txt")
				.pipeThrough(new CompressionStream("gzip"))
				.pipeTo(fs.createWriteStream("/big.txt.gz"))
			const packed = fs.readFileSync("/big.txt.gz")
			console.log(packed.length < total, packed[0] === 0x1f)

			// And back, which shows the file was closed and complete.
			const zlib = (await import("zlib")).default
			console.log(zlib.gunzipSync(packed).length === total)

			// Serving a file is the stream handed straight to a Response.
			const server = serve({port: 0}, () =>
				new Response(fs.createReadStream("/big.txt"),
					{headers: {"content-type": "text/plain"}}))
			const res = await fetch(server.url)
			console.log((await res.text()).length)
			server.close()

			// A file that is not there fails rather than producing nothing.
			try {
				for await (const _ of fs.createReadStream("/missing.txt")) { /* nothing */ }
			} catch (e) { console.log("missing:", e.constructor.name) }
		})()
	`)
	want := strings.Join([]string{
		"true 160000",
		"line",
		"true true",
		"true",
		"160000",
		"missing: Error",
	}, "\n")
	if out != want {
		t.Errorf("file streams =\n%s\nwant\n%s\nstderr: %s", out, want, errOut)
	}
}

// A form is how the web posts data, so a runtime that serves has to be able to
// send one and read one.
func TestFormDataAndBlobs(t *testing.T) {
	out, errOut := run(t, stdlib.Config{
		Fetch: &stdlib.Fetch{},
		Serve: &stdlib.Serve{Allow: func(string) error { return nil }},
	}, `
		;(async () => {
			// A blob is bytes with a type, built out of pieces.
			const blob = new Blob(["abc", new Uint8Array([100, 101])], {type: "Text/Plain"})
			console.log(blob.size, blob.type, await blob.text(), await blob.slice(1, 3).text())

			// A file is a blob with a name.
			const file = new File(["contents"], "note.txt", {type: "text/plain"})
			console.log(file.name, file.size, file instanceof Blob)

			// A form keeps its order and allows a name twice.
			const form = new FormData()
			form.append("tag", "one")
			form.append("tag", "two")
			form.append("note", file)
			console.log([...form.keys()].join(), form.getAll("tag").join())
			form.set("tag", "only")
			console.log(form.getAll("tag").join(), form.has("missing"))

			// A server that reads what a form posted, file and all. Both the
			// ways a form is sent arrive as the same thing.
			const server = serve({port: 0}, async (request) => {
				const type = request.headers.get("content-type") || ""
				// A body that is not a form is answered with what it said it
				// was, which is how the blob below is checked.
				if (!/form/.test(type)) return new Response(type)
				const posted = await request.formData()
				const sent = posted.get("note")
				return Response.json({
					tag: posted.get("tag"),
					name: sent instanceof File ? sent.name : "(text)",
					type: sent instanceof File ? sent.type : typeof sent,
					body: sent instanceof File ? await sent.text() : sent,
				})
			})
			const answer = await (await fetch(server.url, {method: "POST", body: form})).json()
			console.log(answer.tag, answer.name, answer.type, answer.body)

			const encoded = await (await fetch(server.url, {
				method: "POST",
				body: new URLSearchParams({tag: "encoded", note: "plain text"}),
			})).json()
			console.log(encoded.tag, encoded.name, encoded.type, encoded.body)

			// A blob body says what it is without being told.
			const typed = await fetch(server.url, {
				method: "POST",
				body: new Blob(["x"], {type: "text/csv"}),
			})
			console.log(await typed.text())
			server.close()
		})()
	`)
	want := strings.Join([]string{
		"5 text/plain abcde bc",
		"note.txt 8 true",
		"tag,tag,note one,two",
		"only false",
		"only note.txt text/plain contents",
		"encoded (text) string plain text",
		"text/csv",
	}, "\n")
	if out != want {
		t.Errorf("form data =\n%s\nwant\n%s\nstderr: %s", out, want, errOut)
	}
}

// A socket is a conversation: the runtime opens one, answers one, and both
// ends see what the other said in the order it was said.
func TestWebSockets(t *testing.T) {
	out, errOut := run(t, stdlib.Config{
		Serve:   &stdlib.Serve{Allow: func(string) error { return nil }},
		Sockets: &stdlib.WebSockets{Allow: func(*url.URL) error { return nil }},
	}, `
		;(async () => {
			const server = serve({port: 0}, (request) => {
				if (new URL(request.url).pathname !== "/chat") {
					return new Response("not here", {status: 404})
				}
				const {socket, response} = upgradeWebSocket(request)
				socket.onopen = () => socket.send("welcome")
				socket.onmessage = (e) => {
					if (typeof e.data !== "string") {
						socket.send(new Uint8Array([...new Uint8Array(e.data)].reverse()))
						return
					}
					if (e.data === "bye") { socket.close(4001, "as you asked"); return }
					socket.send("you said: " + e.data)
				}
				socket.onclose = (e) => console.log("the server saw", e.code)
				return response
			})

			const said = []
			const ws = new WebSocket(server.url.replace("http", "ws") + "/chat")
			ws.addEventListener("open", () => {
				console.log("open", ws.readyState === WebSocket.OPEN)
				ws.send("hello")
				ws.send(new Uint8Array([1, 2, 3]))
			})
			ws.addEventListener("message", (e) => {
				said.push(typeof e.data === "string"
					? e.data : [...new Uint8Array(e.data)].join("-"))
				if (said.length === 3) ws.send("bye")
			})
			await new Promise(resolve => ws.addEventListener("close", (e) => {
				console.log("closed", e.code, JSON.stringify(e.reason), e.wasClean)
				console.log(said.join(" | "))
				resolve()
			}))
			server.close()
		})()
	`)
	want := strings.Join([]string{
		"open true",
		"the server saw 4001",
		"closed 4001 \"as you asked\" true",
		"welcome | you said: hello | 3-2-1",
	}, "\n")
	if out != want {
		t.Errorf("sockets =\n%s\nwant\n%s\nstderr: %s", out, want, errOut)
	}
}

// Opening a socket is network access, and is refused like the rest of it.
func TestWebSocketsNeedPermission(t *testing.T) {
	out, _ := run(t, stdlib.Config{
		Sockets: &stdlib.WebSockets{Allow: func(target *url.URL) error {
			return errors.New("not to " + target.Host)
		}},
	}, `
		try { new WebSocket("ws://example.com/feed") }
		catch (e) { console.log(e.message) }
		try { new WebSocket("http://example.com/feed") }
		catch (e) { console.log(e.message) }
	`)
	want := "not to example.com\na socket needs a ws: or wss: URL, not http:"
	if out != want {
		t.Errorf("out =\n%s\nwant\n%s", out, want)
	}
}

// A socket that cannot be opened says so through the events, since by then the
// constructor has long returned.
func TestWebSocketFailsToOpen(t *testing.T) {
	out, _ := run(t, stdlib.Config{
		Sockets: &stdlib.WebSockets{Allow: func(*url.URL) error { return nil }},
	}, `
		const ws = new WebSocket("ws://127.0.0.1:1/nothing")
		ws.onerror = () => console.log("error event")
		ws.onclose = (e) => console.log("closed", e.code, e.wasClean, ws.readyState)
	`)
	want := "error event\nclosed 1006 false 3"
	if out != want {
		t.Errorf("out = %q, want %q", out, want)
	}
}

// A request that did not ask for a socket cannot be turned into one.
func TestWebSocketUpgradeNeedsAnAsk(t *testing.T) {
	out, _ := run(t, stdlib.Config{
		Fetch:   &stdlib.Fetch{},
		Serve:   &stdlib.Serve{Allow: func(string) error { return nil }},
		Sockets: &stdlib.WebSockets{Allow: func(*url.URL) error { return nil }},
	}, `
		;(async () => {
			const server = serve({port: 0}, (request) => {
				try {
					const {response} = upgradeWebSocket(request)
					return response
				} catch (e) {
					return new Response(e.message, {status: 400})
				}
			})
			const res = await fetch(server.url)
			console.log(res.status, await res.text())
			server.close()
		})()
	`)
	if want := "400 this request did not ask for a socket"; out != want {
		t.Errorf("out = %q, want %q", out, want)
	}
}

// Opening things and closing them again should leave nothing behind: a
// goroutine that outlives what it was reading is a leak, and a program that
// serves for a long time makes one of those per request.
func TestNothingIsLeftBehind(t *testing.T) {
	before := runtime.NumGoroutine()

	for i := 0; i < 3; i++ {
		out, errOut := run(t, stdlib.Config{
			Fetch:   &stdlib.Fetch{},
			Serve:   &stdlib.Serve{Allow: func(string) error { return nil }},
			Sockets: &stdlib.WebSockets{Allow: func(*url.URL) error { return nil }},
		}, `
			;(async () => {
				const server = serve({port: 0}, (request) => {
					const {pathname} = new URL(request.url)
					if (pathname === "/ws") {
						const {socket, response} = upgradeWebSocket(request)
						socket.onmessage = (e) => { socket.send(e.data); socket.close() }
						return response
					}
					return new Response("x".repeat(1000))
				})

				// A few requests, read and unread.
				for (let i = 0; i < 5; i++) await (await fetch(server.url)).text()
				for (let i = 0; i < 5; i++) await (await fetch(server.url)).body.cancel()

				// And a few sockets, opened and closed.
				for (let i = 0; i < 3; i++) {
					await new Promise((resolve) => {
						const ws = new WebSocket(server.url.replace("http", "ws") + "/ws")
						ws.onopen = () => ws.send("ping")
						ws.onclose = resolve
					})
				}
				server.close()
				console.log("done")
			})()
		`)
		if out != "done" {
			t.Fatalf("out = %q, stderr: %s", out, errOut)
		}
	}

	// Goroutines end when they are told to, not instantly.
	var after int
	for i := 0; i < 50; i++ {
		runtime.GC()
		time.Sleep(20 * time.Millisecond)
		if after = runtime.NumGoroutine(); after <= before+4 {
			return
		}
	}
	t.Errorf("goroutines: %d before, %d after", before, after)
}

// URLPattern is how a handler decides what a request is for without writing a
// regular expression for every route.
func TestURLPattern(t *testing.T) {
	out, errOut := run(t, stdlib.Config{}, `
		const show = (v) => console.log(JSON.stringify(v))

		// A named segment, which stops at the separator.
		const book = new URLPattern({pathname: "/books/:id"})
		console.log(book.test("https://example.com/books/123"),
		            book.test("https://example.com/books/123/pages"),
		            book.test("https://example.com/books"))
		show(book.exec("https://example.com/books/123").pathname.groups)

		// What the pattern does not mention matches anything.
		console.log(book.test("http://anywhere.else:8080/books/9"))

		// A wildcard, and a matcher of your own.
		show(new URLPattern({pathname: "/files/*"}).exec("https://x/files/a/b.txt").pathname.groups)
		const versioned = new URLPattern({pathname: "/v:version(\\d+)/items/:id?"})
		console.log(versioned.test("https://x/v2/items"), versioned.test("https://x/vtwo/items"))
		show(versioned.exec("https://x/v2/items/7").pathname.groups)

		// One or more segments, and zero or more.
		show(new URLPattern({pathname: "/files/:rest+"}).exec("https://x/files/a/b/c").pathname.groups)
		const maybe = new URLPattern({pathname: "/x/:a*"})
		console.log(maybe.test("https://x/x"), JSON.stringify(maybe.exec("https://x/x/1/2").pathname.groups))

		// Other parts of a URL, and a whole URL as a pattern.
		const sub = new URLPattern({hostname: ":sub.example.com"})
		console.log(sub.test("https://api.example.com/"), sub.test("https://example.com/"))
		const whole = new URLPattern("https://x.com/search?q=:term")
		console.log(whole.test("https://x.com/search?q=cats"),
		            whole.test("https://y.com/search?q=cats"))
		show(whole.exec("https://x.com/search?q=cats").search.groups)

		// A pattern against a base, and something that is not a URL at all.
		const based = new URLPattern("/posts/:slug", "https://blog.example")
		console.log(based.test("https://blog.example/posts/hello"),
		            based.test("https://other.example/posts/hello"),
		            based.exec("nonsense") === null)

		// How a handler uses it.
		const routes = [
			[new URLPattern({pathname: "/"}), () => "home"],
			[new URLPattern({pathname: "/users/:id"}), (g) => "user " + g.id],
		]
		const route = (url) => {
			for (const [pattern, handler] of routes) {
				const found = pattern.exec(url)
				if (found) return handler(found.pathname.groups)
			}
			return "not found"
		}
		console.log(route("https://x/"), "|", route("https://x/users/7"), "|", route("https://x/nope"))
	`)
	want := strings.Join([]string{
		"true false false",
		`{"id":"123"}`,
		"true",
		`{"0":"a/b.txt"}`,
		"true false",
		`{"version":"2","id":"7"}`,
		`{"rest":"a/b/c"}`,
		`true {"a":"1/2"}`,
		"true false",
		"true false",
		`{"term":"cats"}`,
		"true false true",
		"home | user 7 | not found",
	}, "\n")
	if out != want {
		t.Errorf("URLPattern =\n%s\nwant\n%s\nstderr: %s", out, want, errOut)
	}
}

func TestIntlLeavesAnExistingOneAlone(t *testing.T) {
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval(`globalThis.Intl = {mine: true}`); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := stdlib.Install(rt, stdlib.Config{Stdout: &out}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Eval(`console.log(Intl.mine === true, Intl.NumberFormat === undefined)`); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != "true true" {
		t.Errorf("out = %q", got)
	}
}

// TestLoopRunsWaitAsync pins that the settling of an Atomics.waitAsync is
// run by the loop -- and that, as in node, a wait nothing else is keeping the
// program alive for does not keep it alive.
func TestLoopRunsWaitAsync(t *testing.T) {
	out, _ := run(t, stdlib.Config{}, `
		const i = new Int32Array(new SharedArrayBuffer(4));
		Atomics.waitAsync(i, 0, 0, 10).value.then(v => console.log("first", v));
		setTimeout(() => console.log("timer"), 200);
		Atomics.waitAsync(i, 0, 0, 60000).value.then(v => console.log("never", v));
	`)
	if out != "first timed-out\ntimer" {
		t.Errorf("output = %q", out)
	}
}

// TestNodeModulesAreOneModule pins that a module of node's installed under
// its name and its node: name is one module: the same default, and a named
// export the default's property of the same name. Each name was its own
// module, with objects and functions of its own.
func TestNodeModulesAreOneModule(t *testing.T) {
	out, _ := run(t, stdlib.Config{
		FS:      &stdlib.FS{Root: t.TempDir()},
		Process: &stdlib.Process{},
		OS:      &stdlib.OSInfo{},
		Run:     &stdlib.Run{},
		Serve:   &stdlib.Serve{},
	}, `
		(async () => {
			const out = [];
			for (const [name, key] of [["fs", "readFileSync"], ["fs/promises", "readFile"], ["path", "join"], ["path/posix", "join"], ["path/win32", "join"],
				["os", "platform"], ["child_process", "execSync"], ["http", "serve"], ["process", null]]) {
				const a = await import(name), b = await import("node:" + name);
				const same = a.default === b.default && (key === null || (a[key] === b[key] && a[key] === a.default[key]));
				out.push(name + " " + same);
			}
			console.log(out.join(" "));
		})();
	`)
	if want := "fs true fs/promises true path true path/posix true path/win32 true os true child_process true http true process true"; out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}

// TestLoopWaitsKeepNoTimers pins that a loop with a timer pending keeps
// nothing for each time it wakes for something else (KI-95): each wait's
// timer was stopped by a Stop deferred in Run's loop, which held it, some
// 600 bytes, until Run returned, so that a server's loop woken by its
// host's work grew without bound.
func TestLoopWaitsKeepNoTimers(t *testing.T) {
	for _, until := range []bool{false, true} {
		name := "Run"
		if until {
			name = "RunUntil"
		}
		t.Run(name, func(t *testing.T) {
			rt := quickjs.New()
			defer rt.Close()
			loop := stdlib.NewLoop(rt)
			if err := stdlib.Install(rt, stdlib.Config{Loop: loop}); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.Eval(`setTimeout(() => {}, 3600e3)`); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			ended := make(chan error, 1)
			go func() {
				if until {
					ended <- loop.RunUntil(ctx, make(chan struct{}))
				} else {
					ended <- loop.Run(ctx)
				}
			}()
			ran := make(chan struct{})
			wake := func(n int) {
				for i := 0; i < n; i++ {
					loop.Post(func() { ran <- struct{}{} })
					<-ran
				}
			}
			live := func() uint64 {
				runtime.GC()
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms) // Go's alone: a timer is, and no script runs
				return ms.HeapAlloc
			}
			wake(1000)
			before := live()
			const wakes = 50000
			wake(wakes)
			after := live()
			cancel()
			if err := <-ended; !errors.Is(err, context.Canceled) {
				t.Fatalf("loop: %v, want context.Canceled", err)
			}
			// Kept timers held 600 bytes a wake-up, 30 MB here; what is
			// left is the collector's noise.
			if after > before && after-before > 4<<20 {
				t.Errorf("the live heap grew by %d bytes over %d wake-ups", after-before, wakes)
			}
		})
	}
}
