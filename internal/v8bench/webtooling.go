package v8bench

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
)

// The Web Tooling Benchmark (github.com/v8/web-tooling-benchmark, BSD-3),
// V8's suite of the tools a web developer's build runs: Babel, Prettier,
// TypeScript, acorn, terser, postcss and a dozen more, each on inputs of a
// few hundred kilobytes, run once each -- code that is warm and seldom
// hot. Its cli.js is a webpack bundle of the tools and their inputs, which
// no release publishes (its npm package has its sources alone), so -fetch
// builds it: the release's commit, its package-lock.json installed by
// npm ci of the Node release its .nvmrc names, whose npm reads that
// lockfile as written -- today's npm resolves it anew and gives another
// bundle -- and webpack. The bundle is the same on every machine (Windows
// and Linux built it alike), and its SHA-256 is pinned; the Node archive's
// is Node's own, from its SHASUMS256.txt.
var webtooling = struct {
	// commit is v0.5.3's, the last release.
	commit string
	// node is the Node release, its archives by GOOS/GOARCH.
	node     string
	archives map[string]pin
	// sum is cli.js's SHA-256.
	sum string
}{
	commit: "f685d5181fd2793bc564746a1ebff4f3da85b80f",
	node:   "v10.24.1",
	archives: map[string]pin{
		"windows/amd64": {"https://nodejs.org/dist/v10.24.1/node-v10.24.1-win-x64.zip",
			"ae0af1b5e0c131dd0df1b3e4713c36e5d7f652ab6ca273ce46d39d4df8522bb0"},
		"linux/amd64": {"https://nodejs.org/dist/v10.24.1/node-v10.24.1-linux-x64.tar.gz",
			"7a70083a73719a3c7846533923d5c4e955405c2b4ba1c1abd95ed21ae8b52775"},
		"linux/arm64": {"https://nodejs.org/dist/v10.24.1/node-v10.24.1-linux-arm64.tar.gz",
			"0ae4931d0ea779ecb237c1fc9f4a27271b0054b1efabc783863478913fe6caa6"},
		// Node 10 has no build for arm64 Macs: the x64 one runs under
		// Rosetta.
		"darwin/amd64": {"https://nodejs.org/dist/v10.24.1/node-v10.24.1-darwin-x64.tar.gz",
			"8088968a896e17c21b98187f8083291df9c88d0baa100a6cb9553e53c4fb17f8"},
		"darwin/arm64": {"https://nodejs.org/dist/v10.24.1/node-v10.24.1-darwin-x64.tar.gz",
			"8088968a896e17c21b98187f8083291df9c88d0baa100a6cb9553e53c4fb17f8"},
	},
	sum: "cb1b918ad191b6cfb7dfdc2be0416980b89dbb93bea191d701492cef70f9ed2a",
}

func init() {
	suites["webtooling"] = &suite{
		name:       "webtooling",
		files:      []string{"cli.js"},
		pins:       map[string]pin{"cli.js": {"", webtooling.sum}},
		webtooling: true,
	}
}

// webtoolingRun is the line of cli.js's entry that runs the suite, its
// Benchmark.js suite's run: the fixed mode puts the suite where it can
// run each benchmark itself in its place (webtoolingFixed).
const webtoolingRun = "\nsuite.run();\n"

// webtoolingFixed is cli.js with its suite kept in a global,
// __webtoolingSuite, rather than run by Benchmark.js, whose runs are as
// many as fit in its time, not a fixed number.
func webtoolingFixed(src string) (string, error) {
	if n := strings.Count(src, webtoolingRun); n != 1 {
		return "", fmt.Errorf("cli.js: %d lines that run the suite, want 1", n)
	}
	return strings.Replace(src, webtoolingRun, "\nglobalThis.__webtoolingSuite = suite;\n", 1), nil
}

// webtoolingQuiet is a console that prints the suite's errors alone: the
// tools' own warnings and the banner cli.js prints are not the runners'.
const webtoolingQuiet = `globalThis.console = { log() {}, info() {}, warn() {}, debug() {}, error(s) { print(String(s)); } };
`

// webtoolingNames is the suite's benchmarks' names, comma-separated.
const webtoolingNames = `Array.prototype.map.call(__webtoolingSuite, b => b.name).join()`

// webtoolingScript runs the benchmark name's function n times, each run
// timed by now where timed says so: its runs' times, in milliseconds. Each
// run's answer goes to __wtRan, where webtoolingHashJS has been run: one
// call, whatever it does, so that the loop is the same code for the JIT
// with the answers checked as without, and goes the same ways.
func webtoolingScript(name string, n int, timed bool) string {
	if !timed {
		return fmt.Sprintf(`(() => {
			const b = Array.prototype.find.call(__webtoolingSuite, b => b.name === %q);
			for (let i = 0; i < %d; i++) { const r = b.fn(); if (globalThis.__wtRan) __wtRan(r); }
			return "";
		})()`, name, n)
	}
	return fmt.Sprintf(`(() => {
		const b = Array.prototype.find.call(__webtoolingSuite, b => b.name === %q);
		const t = [];
		for (let i = 0; i < %d; i++) {
			const t0 = now();
			const r = b.fn();
			t.push(now() - t0);
			if (globalThis.__wtRan) __wtRan(r);
		}
		return t.join(" ");
	})()`, name, n)
}

// runWebtooling loads the suite and runs each of its benchmarks n times,
// one run a call of its function -- the tool over all its inputs once --
// reporting each as it finishes, and returns the runtime it ran them in.
func runWebtooling(e Engine, s *suite, src map[string]string, n int, only string) Runtime {
	rt := newRuntime(e, src)
	fixed, err := webtoolingFixed(src["cli.js"])
	if err != nil {
		fail(err)
	}
	// The runtime keeps the text it runs, fixed, as an engine keeps a
	// script's source; the file as read, 30 MB that nothing reads again,
	// had stayed in src for the whole process, live in every heap figure
	// taken of the engine.
	delete(src, "cli.js")
	if err := rt.Run("console.js", webtoolingQuiet); err != nil {
		fail(err)
	}
	hashes, want := webtoolingHashing()
	if hashes != nil {
		defer hashes.Close()
		if err := rt.Run("hash.js", webtoolingHashJS); err != nil {
			fail(err)
		}
	}
	if err := rt.Run("cli.js", fixed); err != nil {
		fail(fmt.Errorf("cli.js: %w", err))
	}
	list, err := rt.EvalString(webtoolingNames)
	if err != nil {
		fail(err)
	}
	for _, name := range strings.Split(list, ",") {
		if only != "" && !strings.Contains(","+only+",", ","+name+",") {
			continue
		}
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		c0, t0 := processCPU(), clock()
		var err error
		var times string
		pprof.Do(context.Background(), pprof.Labels("bench", name), func(context.Context) {
			times, err = rt.EvalString(webtoolingScript(name, n, perRun))
		})
		d, c := clock()-t0, processCPU()-c0
		runtime.ReadMemStats(&m1)
		if err != nil {
			fail(fmt.Errorf("%s: %w", name, err))
		}
		report(name, d, c, &m0, &m1)
		if hashes != nil {
			h, err := rt.EvalString(`(() => { const s = __wtHashes.join(" "); __wtHashes.length = 0; return s })()`)
			if err != nil {
				fail(fmt.Errorf("%s: %w", name, err))
			}
			got := strings.Fields(h)
			if _, err := fmt.Fprintln(hashes, name, h); err != nil {
				fail(err)
			}
			if err := webtoolingCheckHashes(name, got, want); err != nil {
				fail(err)
			}
		}
		printRunsOf(name, times)
		if r, ok := rt.(Reporter); ok {
			r.Report(name)
		}
	}
	return rt
}

// webtoolingScore runs cli.js as it is, Benchmark.js timing each tool
// for as many runs as fit and printing their rates and the geometric mean,
// the suite's own score.
func webtoolingScore(e Engine, src map[string]string) Runtime {
	rt := newRuntime(e, src)
	if err := rt.Run("cli.js", src["cli.js"]); err != nil {
		fail(fmt.Errorf("cli.js: %w", err))
	}
	return rt
}

// BuildWebtooling builds the Web Tooling Benchmark's cli.js into dir:
// Node's archive for this machine, checked against its pin, and the
// suite's sources at its commit, built there by npm ci, in dir's
// .webtooling, which is removed after; then cli.js checked against its
// pin. It needs git (one of the suite's dependencies is a repository of
// GitHub's), tar and the network. internal/cmd/v8bench/webtooling runs
// it: v8bench, whose layout the layout lock measures, links none of it,
// nor what it runs other programs with.
func BuildWebtooling(dir string) error {
	key := runtime.GOOS + "/" + runtime.GOARCH
	arch, ok := webtooling.archives[key]
	if !ok {
		return fmt.Errorf("webtooling: no Node %s for %s to build cli.js with: build it on another machine (-fetch) and copy it into -dir", webtooling.node, key)
	}
	if _, err := systemTar(); err != nil {
		return fmt.Errorf("webtooling: %w", err)
	}
	work := filepath.Join(dir, ".webtooling")
	if err := os.RemoveAll(work); err != nil {
		return err
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		return err
	}
	b, err := get(arch.url)
	if err != nil {
		return err
	}
	if sum := fmt.Sprintf("%x", sha256.Sum256(b)); sum != arch.sha256 {
		return fmt.Errorf("webtooling: %s: SHA-256 %s, want %s", arch.url, sum, arch.sha256)
	}
	node := filepath.Join(work, "node")
	if err := unpack(b, arch.url, node); err != nil {
		return err
	}
	srcURL := "https://codeload.github.com/v8/web-tooling-benchmark/tar.gz/" + webtooling.commit
	b, err = get(srcURL)
	if err != nil {
		return err
	}
	build := filepath.Join(work, "src")
	if err := unpack(b, srcURL, build); err != nil {
		return err
	}
	bin := node
	npm := filepath.Join(node, "npm.cmd")
	if runtime.GOOS != "windows" {
		bin = filepath.Join(node, "bin")
		npm = filepath.Join(bin, "npm")
	}
	cmd := exec.Command(npm, "ci", "--no-audit")
	cmd.Dir = build
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "NODE_OPTIONS=")
	logf, err := os.Create(filepath.Join(dir, "webtooling-build.log"))
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = logf, logf
	err = cmd.Run()
	logf.Close()
	if err != nil {
		return fmt.Errorf("webtooling: npm ci: %w (see %s)", err, filepath.Join(dir, "webtooling-build.log"))
	}
	cli, err := os.ReadFile(filepath.Join(build, "dist", "cli.js"))
	if err != nil {
		return err
	}
	if sum := fmt.Sprintf("%x", sha256.Sum256(cli)); sum != webtooling.sum {
		return fmt.Errorf("webtooling: the cli.js built is not the pinned one: SHA-256 %s, want %s (see %s)", sum, webtooling.sum, filepath.Join(dir, "webtooling-build.log"))
	}
	if err := os.WriteFile(filepath.Join(dir, "cli.js"), cli, 0o644); err != nil {
		return err
	}
	return os.RemoveAll(work)
}

// get fetches url's body.
func get(url string) ([]byte, error) {
	resp, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching %s: %s", url, resp.Status)
	}
	return b, nil
}

// unpack extracts a zip or gzipped tar archive into dir, the archive's one
// top directory left out, as Node's and GitHub's archives have one: by
// the system's tar, Windows' own, which reads zip archives too.
func unpack(b []byte, name, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(dir), "archive-*"+filepath.Ext(name))
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	defer os.Remove(f.Name())
	if err != nil {
		return err
	}
	tar, err := systemTar()
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	out, err := exec.Command(tar, "-x", "-f", f.Name(), "-C", dir, "--strip-components=1").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %s: %w: %s", name, tar, err, bytes.TrimSpace(out))
	}
	return nil
}

// systemTar is the system's tar, which unpack runs: Windows' own, not a
// tar earlier in PATH, as Git's, which reads no zip archive.
func systemTar() (string, error) {
	if runtime.GOOS == "windows" {
		tar := filepath.Join(os.Getenv("SystemRoot"), "System32", "tar.exe")
		if _, err := os.Stat(tar); err != nil {
			return "", fmt.Errorf("unpacking the archives needs Windows' tar, which Windows 10 1803 and later have: %w", err)
		}
		return tar, nil
	}
	tar, err := exec.LookPath("tar")
	if err != nil {
		return "", fmt.Errorf("unpacking the archives needs tar: %w", err)
	}
	return tar, nil
}

// wtHashes and wtWant are -hashes and -want: the file each run's result
// hash is written to, a line a tool, and a file of such lines, of as many
// runs or more, each run's hash must equal the same run's of.
var wtHashes, wtWant string

// checkHashing is an error where -hashes or -want is given (asked) to a run of another suite
// or mode than hashes its results, or of no runs, which would write no hash and hold none to
// the reference.
func checkHashing(s *suite, mode string, n int, asked bool) error {
	if !asked || s.webtooling && mode == "fixed" && n > 0 {
		return nil
	}
	return fmt.Errorf("-hashes and -want are of -bench webtooling -mode fixed, with -n 1 or more: nothing else hashes its results")
}

// webtoolingHashing opens -hashes' file, or a discarded one where only
// -want is given, and reads -want's: nil and nil without either.
func webtoolingHashing() (io.WriteCloser, map[string][]string) {
	if wtHashes == "" && wtWant == "" {
		return nil, nil
	}
	var want map[string][]string
	if wtWant != "" {
		b, err := os.ReadFile(wtWant)
		if err != nil {
			fail(err)
		}
		want = webtoolingParseHashes(string(b))
	}
	if wtHashes == "" {
		return nopWriteCloser{io.Discard}, want
	}
	f, err := os.Create(wtHashes)
	if err != nil {
		fail(err)
	}
	return f, want
}

// nopWriteCloser is a Writer that closes as nothing.
type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// webtoolingParseHashes reads -hashes' lines: each tool's runs' hashes.
func webtoolingParseHashes(s string) map[string][]string {
	m := map[string][]string{}
	for _, line := range strings.Split(s, "\n") {
		if f := strings.Fields(line); len(f) > 0 {
			m[f[0]] = f[1:]
		}
	}
	return m
}

// webtoolingCheckHashes reports where a tool's runs' result hashes, got,
// differ from the reference's, want's line for it: each run's must equal
// the same run's of the reference, as babel's answer grows with each run
// in a runtime. A tool the reference has no line for fails too, and so
// does one of more runs than the reference holds. With no reference,
// nothing is checked.
func webtoolingCheckHashes(name string, got []string, want map[string][]string) error {
	if want == nil {
		return nil
	}
	w := want[name]
	if len(w) == 0 {
		return fmt.Errorf("%s: no reference hash in -want's file", name)
	}
	for i, h := range got {
		if i == len(w) {
			return fmt.Errorf("%s: -want's file holds %d of this process's %d runs: make it with -hashes and -n %d", name, len(w), len(got), len(got))
		}
		if h != w[i] {
			return fmt.Errorf("%s: run %d's result hash %s, the reference's %s", name, i+1, h, w[i])
		}
	}
	return nil
}

// webtoolingHashJS hashes what each run of a benchmark returns, for
// -hashes and -want: its primitives, arrays' elements and objects' own
// enumerable keys and values, in order, cycles by their first visit's
// number, FNV-1a over their text, and the count of values visited.
const webtoolingHashJS = `globalThis.__wtHashes = [];
globalThis.__wtRan = r => { __wtHashes.push(__wtHash(r)) };
globalThis.__wtHash = function (v) {
	let h = 2166136261, n = 0;
	const seen = new Map();
	const mix = s => { for (let i = 0; i < s.length; i++) { h ^= s.charCodeAt(i); h = Math.imul(h, 16777619) >>> 0 } };
	const walk = (x, d) => {
		if (++n > 20000000) return;
		const t = typeof x;
		if (x === null || t !== "object" && t !== "function") { mix(t + ":" + String(x) + ";"); return }
		if (t === "function") { mix("f;"); return }
		if (seen.has(x)) { mix("@" + seen.get(x) + ";"); return }
		seen.set(x, seen.size);
		if (d > 400) { mix("deep;"); return }
		if (Array.isArray(x)) { mix("[" + x.length); for (let i = 0; i < x.length; i++) walk(x[i], d + 1); mix("]"); return }
		const ks = Object.keys(x);
		mix("{" + ks.length);
		for (const k of ks) { mix(k + "="); let y; try { y = x[k] } catch (e) { y = "throws " + e } walk(y, d + 1) }
		mix("}");
	};
	walk(v, 0);
	return (h >>> 0).toString(16) + "/" + n;
};
`
