// Command qjs runs JavaScript.
//
// It is the engine with a command line around it: a script or a module from a
// file, an expression from the command line, or a prompt to type at.
//
//	qjs script.js arg1 arg2      run a file
//	qjs -e 'console.log(1 + 1)'  run an expression
//	qjs                          read from a prompt
//	cat script.js | qjs -        run what arrives on standard input
//
// # What a script may do
//
// Nothing outside the process, unless it is allowed to. The engine has no
// ambient authority -- no filesystem, no network, no environment -- so the
// command line is where a capability is handed over:
//
//	qjs --allow-read=. script.js        read files under the current directory
//	qjs --allow-net=api.example.com ... reach one host
//	qjs -A script.js                    everything, for code you trust
//
// A script that tries to do something it was not allowed to gets an ordinary
// exception, which says which flag would have allowed it.
package main

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	osexec "os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	// The time zone database, so that a script can format a date in any zone
	// on any machine, including one that keeps no zone files of its own.
	_ "time/tzdata"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/inspector"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/stdlib"
	"github.com/go-quickjs/go-quickjs/wasm/wasmjs"
)

// version is what --version reports. It is set from the build's own
// information when the binary was built from a module.
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// options is the command line, parsed.
type options struct {
	eval        string
	hasEval     bool
	module      bool
	script      bool
	interactive bool
	check       bool
	file        string
	args        []string

	allowRead  []string
	allowWrite bool
	allowNet   []string
	allowEnv   bool
	allowRun   bool
	// runnable names the programs --allow-run was given, empty for all of them.
	runnable []string

	memoryLimit int64
	stackSize   int
	timeout     time.Duration
	nodeQuirks  bool
	noCodegen   bool
	// randomSeed is --random-seed's, 0 for none, as node's.
	randomSeed int64

	// inspect is where --inspect and its kin listen, empty for none; wait
	// holds the program until a debugger says to run it, and brk then stops
	// it at its first statement.
	inspect     string
	inspectWait bool
	inspectBrk  bool

	// sourceMaps is --enable-source-maps.
	sourceMaps bool
	jit        bool
	// jitSync is --no-jit-background: the JIT's compiles made on the
	// runtime's goroutine, which waits for each.
	jitSync bool
	// noBaseline is --no-baseline: the JIT's optimizing tier alone, the
	// baseline tier off (WithJITBaseline(false)), as Node's --no-sparkplug.
	noBaseline bool
	// noGCYield is --no-gc-yield: the runtime never waits while the
	// collector marks (WithGCYield(false)), where by default it waits at
	// GOMAXPROCS 1 unless its waits find another goroutine wanting the P.
	noGCYield bool
}

func run(argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	// The program's workers write from goroutines of their own, and so does
	// qjs, reporting what went wrong: every write to either takes one lock.
	stdout, stderr = &lockedWriter{w: stdout}, &lockedWriter{w: stderr}
	opts, err := parseArgs(argv, stdout)
	if err != nil {
		fmt.Fprintln(stderr, "qjs:", err)
		fmt.Fprintln(stderr, "try 'qjs --help'")
		return 2
	}
	if opts == nil {
		// --help or --version, which have already been printed.
		return 0
	}
	if opts.jit && !jit.Supported() {
		// The script still runs, in the interpreter.
		fmt.Fprintln(stderr, "qjs: --jit has no effect: this build has no native tier (build with -tags quickjs_jit on linux/amd64, windows/amd64, darwin/arm64 or linux/arm64)")
	}

	rt, err := newRuntime(opts)
	if err != nil {
		fmt.Fprintln(stderr, "qjs:", err)
		return 1
	}
	defer rt.Close()

	loop := stdlib.NewLoop(rt)
	defer loop.Close()

	// A rejection nothing took is a failure of the program, as it is in node:
	// it is reported where it happened and the exit code says so, rather than
	// disappearing -- unless the script listens for process's
	// "unhandledRejection", which takes it.
	rejected := false
	unhandled := func(reason quickjs.Value) {
		rejected = true
		fmt.Fprintln(stderr, "uncaught (in promise)", describe(rt, reason))
	}
	if err := install(rt, loop, opts, stdin, stdout, stderr, unhandled); err != nil {
		fmt.Fprintln(stderr, "qjs:", err)
		return 1
	}

	ctx := context.Background()
	if opts.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.timeout)
		defer cancel()
	}

	if opts.inspect != "" {
		target, closeServer, err := startInspector(rt, opts, stderr)
		if err != nil {
			fmt.Fprintln(stderr, "qjs:", err)
			return 1
		}
		defer closeServer()
		if opts.inspectWait {
			if err := target.WaitForDebugger(ctx, opts.inspectBrk); err != nil {
				fmt.Fprintln(stderr, "qjs:", err)
				return 1
			}
			fmt.Fprintln(stderr, "Debugger attached.")
		}
	}

	switch {
	case opts.check:
		return check(rt, opts, stderr)
	case opts.hasEval:
		if code := evaluate(rt, loop, ctx, opts, "<cmdline>", opts.eval, stderr); code != 0 {
			return code
		}
	case opts.file == "-":
		src, err := io.ReadAll(stdin)
		if err != nil {
			fmt.Fprintln(stderr, "qjs:", err)
			return 1
		}
		if code := evaluate(rt, loop, ctx, opts, "<stdin>", string(src), stderr); code != 0 {
			return code
		}
	case opts.file != "":
		src, err := os.ReadFile(opts.file)
		if err != nil {
			fmt.Fprintln(stderr, "qjs:", err)
			return 1
		}
		name, err := filepath.Abs(opts.file)
		if err != nil {
			name = opts.file
		}
		if code := evaluate(rt, loop, ctx, opts, name, string(src), stderr); code != 0 {
			return code
		}
	default:
		opts.interactive = true
	}

	if opts.interactive {
		if m, ok := modulesOf.Load(rt); ok {
			if err := m.(*nodeModules).evalGlobals("<repl>"); err != nil {
				fmt.Fprintln(stderr, "qjs:", err)
				return 1
			}
		}
		return repl(rt, loop, ctx, stdin, stdout, stderr)
	}
	if rejected {
		return 1
	}
	// A program that set process.exitCode ends with it, as in node.
	if code, ok := stdlib.ExitCode(rt); ok {
		return code
	}
	return 0
}

// newRuntime makes a runtime as the options say, able to import and require
// files, as node does: the program's, and each of its workers'.
func newRuntime(opts *options) (*quickjs.Runtime, error) {
	rtOpts := []quickjs.Option{}
	if opts.jit {
		rtOpts = append(rtOpts, quickjs.WithJIT())
		if opts.jitSync {
			// The command line compiles as WithJIT does by default, in
			// the background where GOMAXPROCS is more than 1, unless told
			// to wait for each compile.
			rtOpts = append(rtOpts, quickjs.WithJITBackground(false))
		}
		if opts.noBaseline {
			rtOpts = append(rtOpts, quickjs.WithJITBaseline(false))
		}
	}
	if opts.noGCYield {
		rtOpts = append(rtOpts, quickjs.WithGCYield(false))
	}
	if opts.memoryLimit > 0 {
		rtOpts = append(rtOpts, quickjs.WithMemoryLimit(opts.memoryLimit))
	}
	if opts.stackSize > 0 {
		rtOpts = append(rtOpts, quickjs.WithStackSize(opts.stackSize))
	}
	if opts.nodeQuirks {
		rtOpts = append(rtOpts, quickjs.WithNodeQuirks())
	}
	if opts.noCodegen {
		rtOpts = append(rtOpts, quickjs.WithoutCodeGeneration())
	}
	if opts.randomSeed != 0 {
		rtOpts = append(rtOpts, quickjs.WithRandomSeed(opts.randomSeed))
	}
	if opts.inspect != "" {
		rtOpts = append(rtOpts, quickjs.WithDebugger())
	}
	if opts.sourceMaps {
		rtOpts = append(rtOpts, quickjs.WithSourceMaps(quickjs.ReadSourceMap))
	}
	rt := quickjs.New(rtOpts...)
	// WebAssembly, in a build with the quickjs_wasm tag; without it there is
	// none. A module's link errors name it by its URL, as import.meta.url
	// does.
	if err := wasmjs.Install(rt, wasmjs.WithModuleURL(moduleURL)); err != nil && !errors.Is(err, wasmjs.ErrNotBuilt) { // gcroot: only its message is read
		rt.Close()
		return nil, err
	}
	if _, err := installModules(rt); err != nil {
		rt.Close()
		return nil, err
	}
	return rt, nil
}

// loadWorker reads a worker's code, as node does: a path relative to the
// working directory, a file URL, or a data URL, which is a module.
func loadWorker(specifier string) (string, string, bool, error) {
	if strings.HasPrefix(specifier, "data:") {
		src, err := decodeDataURL(specifier)
		return src, specifier, true, err
	}
	path, err := localPath(specifier, cwd())
	if err != nil {
		return "", "", false, err
	}
	src, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", false, fmt.Errorf("Cannot find module '%s'", path)
	}
	if err != nil {
		return "", "", false, err
	}
	if moduleByName(path, string(src)) {
		return string(src), path, true, nil
	}
	// A CommonJS file runs as node runs one: through require, which the
	// worker's runtime is given when it is installed.
	quoted, _ := json.Marshal(path)
	return "globalThis[Symbol.for(\"qjs.runMain\")](" + string(quoted) + ")", path, false, nil
}

// lockedWriter is a writer written to by one goroutine at a time.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// decodeDataURL is the text a data URL holds, as the Fetch standard reads
// one: the payload is percent-decoded, leaving a % that begins no escape as
// it is; a ";base64" in any case says the rest is base64, which is read
// forgivingly -- white space skipped, and the padding optional.
func decodeDataURL(spec string) (string, error) {
	meta, payload, ok := strings.Cut(strings.TrimPrefix(spec, "data:"), ",")
	if !ok {
		return "", fmt.Errorf("the data URL %q has no data", spec)
	}
	body := percentDecode(payload)
	meta = strings.TrimRight(meta, " \t\n\f\r")
	if len(meta) >= 7 && strings.EqualFold(meta[len(meta)-7:], ";base64") {
		b, err := forgivingBase64(body)
		if err != nil {
			return "", fmt.Errorf("the data URL %q is not base64", spec)
		}
		return string(b), nil
	}
	return body, nil
}

// percentDecode decodes %XX escapes, and leaves a % that begins none as it
// is, as the URL standard's percent-decode does.
func percentDecode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			v, _ := strconv.ParseUint(s[i+1:i+3], 16, 8)
			b.WriteByte(byte(v))
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

// forgivingBase64 is the Infra standard's forgiving-base64 decode: ASCII
// white space is dropped, and the padding may be left off.
func forgivingBase64(s string) ([]byte, error) {
	s = strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\n' || r == '\f' || r == '\r' {
			return -1
		}
		return r
	}, s)
	if len(s)%4 == 0 {
		s = strings.TrimSuffix(s, "=")
		s = strings.TrimSuffix(s, "=")
	}
	if len(s)%4 == 1 {
		return nil, errors.New("invalid base64")
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// localPath is the absolute path a specifier names: a file URL, or a path,
// which is relative to base.
func localPath(specifier, base string) (string, error) {
	path := specifier
	if strings.HasPrefix(specifier, "file:") {
		var err error
		if path, err = fileURLPath(specifier, filepath.Separator == '\\'); err != nil {
			return "", err
		}
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	return filepath.Abs(path)
}

// fileURLPath is the path a file URL names, as node's fileURLToPath reads it
// on Windows or elsewhere: the host localhost, in any case, is no host; any
// other is a UNC server on Windows and refused elsewhere; a drive letter is
// one only on Windows; and an encoded separator is refused, as it would name
// another path.
func fileURLPath(specifier string, windows bool) (string, error) {
	u, err := url.Parse(specifier)
	if err != nil {
		return "", err
	}
	path := u.Path
	escaped := strings.ToLower(u.EscapedPath())
	if u.Opaque != "" {
		// file:C:/x is file:///C:/x, as the URL standard parses it.
		escaped = strings.ToLower(u.Opaque)
		if path, err = url.PathUnescape(u.Opaque); err != nil {
			return "", err
		}
		path = "/" + path
	}
	if strings.Contains(escaped, "%2f") || windows && strings.Contains(escaped, "%5c") {
		return "", fmt.Errorf("the file URL %q has an encoded path separator", specifier)
	}
	host := u.Host
	if strings.EqualFold(host, "localhost") {
		host = ""
	}
	switch {
	case host != "" && windows:
		return `\\` + host + strings.ReplaceAll(path, "/", `\`), nil
	case host != "":
		return "", fmt.Errorf(`the file URL %q has a host, which must be "localhost" or empty`, specifier)
	case windows && len(path) >= 3 && path[0] == '/' && path[2] == ':':
		// file:///C:/x names C:/x.
		return strings.ReplaceAll(path[1:], "/", `\`), nil
	case windows:
		// A path on Windows is on a drive or a server.
		return "", fmt.Errorf("the file URL %q must be absolute", specifier)
	}
	return path, nil
}

// fileURL writes an absolute native path as a file URL. Drive-letter paths
// need an extra leading slash, while a UNC server becomes the URL host.
// moduleURL is the URL of a module by the name the loader resolved: a
// file's URL, or the name of one that is not a file.
func moduleURL(name string) string {
	if filepath.IsAbs(name) {
		return fileURL(name)
	}
	return name
}

// fileURL is the URL of an absolute path, as node's url.pathToFileURL makes
// it -- import.meta.url is pathToFileURL(import.meta.filename).href -- on the
// host's own paths: a UNC path's server is the host, a drive's path starts
// with a slash, and the path is percent-encoded as filePathEscape says.
func fileURL(path string) string {
	windows := filepath.Separator == '\\'
	if windows && strings.HasPrefix(path, `\\`) {
		rest := path[2:]
		if strings.HasPrefix(path, `\\?\UNC\`) {
			rest = path[8:]
		}
		if server, p, ok := strings.Cut(rest, `\`); ok && server != "" {
			return "file://" + strings.ToLower(server) + filePathEscape(`\`+p, windows)
		}
	}
	text := filePathEscape(path, windows)
	if !strings.HasPrefix(text, "/") {
		text = "/" + text
	}
	return "file://" + text
}

// filePathEscape percent-encodes a path for a file URL as node's
// pathToFileURL does: the controls, DEL, space, " # % < > ? [ ] ^ ` { | } ~
// and every byte past ASCII; a backslash is a separator, a slash, on Windows
// and a character of a name, %5C, elsewhere.
func filePathEscape(path string, windows bool) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for _, r := range path {
		switch {
		case r == '\\' && windows:
			b.WriteByte('/')
			continue
		case r == utf8.RuneError:
			// What is not UTF-8 is the replacement character, as a URL
			// takes it.
		case r > 0x20 && r < 0x7f && !strings.ContainsRune("\\\" #%<>?[]^`{|}~", r):
			b.WriteRune(r)
			continue
		}
		var buf [utf8.UTFMax]byte
		for _, c := range buf[:utf8.EncodeRune(buf[:], r)] {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&15])
		}
	}
	return b.String()
}

// describe renders what a rejection carried: an Error shows its stack, and
// anything else is shown the way the console would show it.
func describe(rt *quickjs.Runtime, v quickjs.Value) string {
	if v.IsObject() {
		if stack, err := v.Get("stack"); err == nil && stack.Kind() == quickjs.KindString &&
			stack.String() != "" {
			return stack.String()
		}
	}
	return stdlib.Inspect(rt, v)
}

// install gives the runtime what the command line asked for.
func install(rt *quickjs.Runtime, loop *stdlib.Loop, opts *options, stdin io.Reader, stdout, stderr io.Writer,
	unhandled func(quickjs.Value)) error {
	cfg := stdlib.Config{
		Stdout: stdout,
		Stderr: stderr,
		Loop:   loop,
		// A script sees the machine's own paths -- process.cwd(),
		// __filename -- and so takes them apart with node's path for them.
		WindowsPaths: runtime.GOOS == "windows",
		Process: &stdlib.Process{
			Args:      append([]string{"qjs", opts.file}, opts.args...),
			Cwd:       cwd(),
			Stdout:    stdout,
			Stderr:    stderr,
			Stdin:     stdin,
			Version:   version,
			Exit:      func(code int) { os.Exit(code) },
			Unhandled: unhandled,
		},
		OS: &stdlib.OSInfo{Real: true},
	}
	if opts.allowEnv {
		cfg.Process.Env = environment()
	}
	if len(opts.allowRead) > 0 || opts.allowWrite {
		root := ""
		if len(opts.allowRead) == 1 && opts.allowRead[0] != "" {
			root = opts.allowRead[0]
		}
		cfg.FS = &stdlib.FS{Root: root, ReadOnly: !opts.allowWrite, Loop: loop}
	}
	if opts.allowRun {
		// A program is given the environment the script was given, which is
		// none unless --allow-env said otherwise: a capability that was
		// withheld must not be reachable through a program.
		cfg.Run = &stdlib.Run{
			Loop:  loop,
			Dir:   cwd(),
			Env:   cfg.Process.Env,
			Allow: runPolicy(opts.runnable),
		}
	}
	if len(opts.allowNet) > 0 {
		allowed := opts.allowNet
		cfg.Serve = &stdlib.Serve{
			Loop: loop,
			Allow: func(address string) error {
				if len(allowed) == 1 && allowed[0] == "" {
					return nil
				}
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					host = address
				}
				for _, a := range allowed {
					if a == host || a == address {
						return nil
					}
				}
				return fmt.Errorf(
					"listening on %s is not allowed: pass --allow-net=%s", address, host)
			},
		}
		cfg.Sockets = &stdlib.WebSockets{
			Loop: loop,
			Allow: func(target *url.URL) error {
				if len(allowed) == 1 && allowed[0] == "" {
					return nil
				}
				for _, a := range allowed {
					if a == target.Host || a == target.Hostname() {
						return nil
					}
				}
				return fmt.Errorf(
					"a socket to %s is not allowed: pass --allow-net=%s",
					target.Host, target.Hostname())
			},
		}
		cfg.Fetch = &stdlib.Fetch{
			Loop: loop,
			Allow: func(req *http.Request) error {
				if len(allowed) == 1 && allowed[0] == "" {
					return nil
				}
				host := req.URL.Hostname()
				for _, a := range allowed {
					if a == host || strings.HasSuffix(host, "."+a) {
						return nil
					}
				}
				return fmt.Errorf("%s is not allowed: pass --allow-net=%s", host, host)
			},
		}
	}
	// Looking a name up reaches the network as a request does, so it is
	// allowed as one is: by --allow-net, for the names it lists and what is
	// under them. Without it the module is there and refuses, saying why.
	allowedNames := opts.allowNet
	cfg.DNS = &stdlib.DNS{
		Loop: loop,
		Allow: func(name string) error {
			if len(allowedNames) == 0 {
				return fmt.Errorf("looking up %s is not allowed: run qjs with --allow-net", name)
			}
			if len(allowedNames) == 1 && allowedNames[0] == "" {
				return nil
			}
			name = strings.TrimSuffix(name, ".")
			for _, a := range allowedNames {
				if a == name || strings.HasSuffix(name, "."+a) {
					return nil
				}
			}
			return fmt.Errorf("looking up %s is not allowed: pass --allow-net=%s", name, name)
		},
	}
	// A worker is a runtime of its own, made as this one is and given what
	// this one is given.
	cfg.Workers = &stdlib.Workers{
		New: func() (*quickjs.Runtime, error) {
			wrt, err := newRuntime(opts)
			if err == nil && debugServer != nil {
				// A worker is a target of its own, as node lists them.
				debugServer.Attach(wrt, inspector.Options{Title: "worker", ScriptURL: scriptURL})
			}
			return wrt, err
		},
		Installed: func(rt *quickjs.Runtime) error {
			if err := explainMissing(rt, opts); err != nil {
				return err
			}
			return workerModules(rt)
		},
		Load: loadWorker,
	}
	if err := stdlib.Install(rt, cfg); err != nil {
		return err
	}
	// What was not allowed is explained rather than merely missing, so that a
	// script that tries says which flag it needed.
	return explainMissing(rt, opts)
}

// setStandIn installs a stand-in for one of node's modules under its name and
// its node: name, as one module: the same objects whichever name imports it,
// and a default that is an object of the same functions.
func setStandIn(rt *quickjs.Runtime, name string, exports map[string]any) error {
	values := map[string]quickjs.Value{}
	def := rt.NewObject()
	for k, v := range exports {
		if k == "default" {
			continue
		}
		ev, err := rt.Encode(v)
		if err != nil {
			return err
		}
		values[k] = ev
		if err := def.Set(k, ev); err != nil {
			return err
		}
	}
	values["default"] = def
	if err := rt.SetModuleValues(name, values); err != nil {
		return err
	}
	return rt.SetModuleValues("node:"+name, values)
}

// explainMissing installs stand-ins for the capabilities that were withheld.
func explainMissing(rt *quickjs.Runtime, opts *options) error {
	refuse := func(what, flag string) func() error {
		return func() error {
			return rt.Throw(rt.NewError("Error", fmt.Sprintf(
				"%s is not allowed: run qjs with %s", what, flag)))
		}
	}
	if len(opts.allowNet) == 0 {
		// fetch always hands back a promise, so a refusal is a rejection: code
		// that writes fetch(...).catch(...) sees what it expects.
		refused := func() *quickjs.Promise {
			p := rt.NewPromise()
			p.Reject(rt.NewError("Error",
				"network access is not allowed: run qjs with --allow-net"))
			return p
		}
		if err := rt.Set("fetch", refused); err != nil {
			return err
		}
	}
	if len(opts.allowNet) == 0 {
		// WebSocket is reached with new, so the stand-in has to be something
		// that can be constructed: a plain function would complain about the
		// wrong thing entirely.
		refusedSocket, err := evalInternal(rt, "<eval>", `(class WebSocket {
			constructor() {
				throw new Error(
					"opening a socket is not allowed: run qjs with --allow-net")
			}
		})`)
		if err != nil {
			return err
		}
		if err := rt.Set("WebSocket", refusedSocket); err != nil {
			return err
		}
		if err := rt.Set("upgradeWebSocket",
			refuse("answering a socket", "--allow-net")); err != nil {
			return err
		}
		refuseServe := refuse("listening for requests", "--allow-net")
		if err := rt.Set("serve", refuseServe); err != nil {
			return err
		}
		denied := map[string]any{"serve": refuseServe, "default": map[string]any{"serve": refuseServe}}
		if err := setStandIn(rt, "http", denied); err != nil {
			return err
		}
	}
	if !opts.allowRun {
		denied := map[string]any{}
		for _, name := range []string{"execFileSync", "execSync", "spawnSync", "exec", "execFile"} {
			denied[name] = refuse("starting a program", "--allow-run")
		}
		def := map[string]any{}
		for k, v := range denied {
			def[k] = v
		}
		denied["default"] = def
		if err := setStandIn(rt, "child_process", denied); err != nil {
			return err
		}
	}
	if len(opts.allowRead) == 0 && !opts.allowWrite {
		denied := map[string]any{}
		for _, name := range []string{
			"readFileSync", "writeFileSync", "appendFileSync", "existsSync",
			"statSync", "readdirSync", "mkdirSync", "rmSync", "unlinkSync",
			"renameSync", "copyFileSync",
		} {
			denied[name] = refuse("filesystem access", "--allow-read")
		}
		denied["default"] = map[string]any{}
		for k, v := range denied {
			if k != "default" {
				denied["default"].(map[string]any)[k] = v
			}
		}
		if err := setStandIn(rt, "fs", denied); err != nil {
			return err
		}
	}
	return nil
}

// evaluate runs source as a script or a module and then lets the loop finish.
func evaluate(rt *quickjs.Runtime, loop *stdlib.Loop, ctx context.Context, opts *options, name, src string, stderr io.Writer) int {
	// Ctrl-C stops the program, as it stops node's, with the status a
	// program an interrupt ended has: a loop kept running by a listening port
	// runs until it is stopped.
	parent := ctx
	ctx, stop := signal.NotifyContext(parent, os.Interrupt)
	defer stop()
	interrupted := func() bool { return ctx.Err() != nil && parent.Err() == nil }
	var err error // gcroot: it is set last, and asking the context after runs no script
	m, _ := modulesOf.Load(rt)
	modules, _ := m.(*nodeModules)
	switch {
	case opts.isModule(name, src):
		if modules != nil && !filepath.IsAbs(name) {
			modules.evalModule = true
		}
		_, err = rt.EvalModuleContext(ctx, name, src)
	case filepath.IsAbs(name) && !opts.script && modules != nil:
		// A CommonJS file runs as node's entry point does.
		err = modules.runMain(ctx, name)
	default:
		// Code that is not a file has the require node gives it, from the
		// working directory; it is named, so that a stack trace says
		// which input a frame is in.
		if modules != nil && !opts.script {
			if err = modules.evalGlobals(evalName(name)); err != nil {
				break
			}
		}
		_, err = rt.EvalFileContext(ctx, name, src)
	}
	if err == nil {
		err = loop.Run(ctx)
	}
	if err != nil {
		if interrupted() {
			return 130
		}
		report(stderr, err)
		return 1
	}
	return 0
}

// isModule decides how to treat source that did not say.
//
// A file named .mjs is a module, one named .cjs is not, one named .js is what
// its package's "type" says, and anything else is judged by whether it uses
// the syntax only a module may: a file with an import or an export in it is a
// module, because it could not run as CommonJS. What is not a module is
// CommonJS, unless --script says it is a classic script.
func (o *options) isModule(name, src string) bool {
	if o.module {
		return true
	}
	if o.script {
		return false
	}
	return moduleByName(name, src)
}

// moduleByName is isModule without the flags, which are about the program's
// own file: what a worker's is, its name and its source say.
func moduleByName(name, src string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mjs":
		return true
	case ".cjs":
		return false
	case ".js":
		if filepath.IsAbs(name) {
			if pkg := packageScope(filepath.Dir(name)); pkg != nil && pkg.Type != "" {
				return pkg.Type == "module"
			}
		}
	}
	return looksLikeModule(src)
}

// evalName is what node calls code that is not a file: [eval] for -e,
// [stdin] for standard input.
func evalName(name string) string {
	switch name {
	case "<cmdline>":
		return "[eval]"
	case "<stdin>":
		return "[stdin]"
	}
	return name
}

// workerModules gives a worker's runtime what its code is run with: the
// entry point a CommonJS worker's file is run through, and, for code passed
// with eval -- which node runs as CommonJS -- require and module.
func workerModules(rt *quickjs.Runtime) error {
	m, ok := modulesOf.Load(rt)
	if !ok {
		return nil
	}
	modules := m.(*nodeModules)
	runMain, err := modules.api.Get("runMain")
	if err != nil {
		return err
	}
	define, err := evalInternal(rt, "<eval>", `(f) => Object.defineProperty(globalThis, Symbol.for("qjs.runMain"), { value: f })`)
	if err != nil {
		return err
	}
	if _, err := define.Call(runMain); err != nil {
		return err
	}
	return modules.evalGlobals("[worker eval]")
}

// check parses the input without running it.
func check(rt *quickjs.Runtime, opts *options, stderr io.Writer) int {
	src := opts.eval
	name := "<cmdline>"
	if opts.file != "" && opts.file != "-" {
		b, err := os.ReadFile(opts.file)
		if err != nil {
			fmt.Fprintln(stderr, "qjs:", err)
			return 1
		}
		src, name = string(b), opts.file
	}
	// Compiling without running is what a syntax check is: an early error is
	// raised by the compiler, and nothing else has a chance to happen.
	var err error
	if opts.isModule(name, src) {
		err = rt.CheckModuleSyntax(src)
	} else {
		err = rt.CheckSyntax(src)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// report prints what went wrong, with the stack when there is one.
func report(w io.Writer, err error) {
	var jsErr *quickjs.Error
	if errors.As(err, &jsErr) {
		if stack := jsErr.Stack(); stack != "" {
			fmt.Fprintln(w, stack)
			return
		}
		fmt.Fprintln(w, jsErr.Error())
		return
	}
	fmt.Fprintln(w, "qjs:", err)
}

// ---------------------------------------------------------------------------
// The prompt
// ---------------------------------------------------------------------------

// repl reads lines and evaluates them.
//
// A line that does not parse yet is held on to rather than refused, so that a
// function or an object literal can be typed over several lines; an empty line
// abandons what is held. On a terminal the line is edited as it is typed --
// the cursor moves, history comes back with the arrows, Tab completes -- and
// Ctrl-C interrupts what is running rather than ending the prompt.
func repl(rt *quickjs.Runtime, loop *stdlib.Loop, ctx context.Context,
	stdin io.Reader, stdout, stderr io.Writer) int {
	var lines lineSource = newScannedLines(stdin, stdout)
	comp := &completer{rt: rt, declared: map[string]bool{}}
	if t := openTerminal(stdin, stdout); t != nil {
		lines = newEditedLines(t, comp.complete)
	}
	defer lines.close()
	fmt.Fprintf(stdout, "qjs %s — type .help for the commands, Ctrl-D to leave\n", version)

	var held strings.Builder
	interrupted := false
	for {
		prompt := "> "
		if held.Len() > 0 {
			prompt = "... "
		}
		line, err := lines.readLine(prompt)
		if err == errInterrupt {
			// Ctrl-C abandons the line, and on an empty prompt twice running
			// it leaves.
			if held.Len() == 0 && line == "" {
				if interrupted {
					return 0
				}
				fmt.Fprintln(stdout, "(To exit, press Ctrl+C again or Ctrl+D or type .exit)")
			}
			interrupted = held.Len() == 0 && line == ""
			held.Reset()
			continue
		}
		interrupted = false
		if err != nil {
			if err != io.EOF {
				fmt.Fprintln(stderr, "qjs:", err)
			}
			break
		}
		lines.remember(line)
		if held.Len() == 0 {
			switch strings.TrimSpace(line) {
			case ".exit":
				return 0
			case ".help":
				fmt.Fprintln(stdout, replHelp)
				continue
			case "":
				continue
			}
		}
		if held.Len() > 0 {
			held.WriteString("\n")
		}
		held.WriteString(line)
		src := held.String()

		// An input that is merely unfinished waits for more; one that is wrong
		// is reported at once. An input that only makes sense inside an async
		// function -- anything with a top-level await -- is put in one.
		awaited := ""
		if err := rt.CheckSyntax(src); err != nil {
			// Whether more input would help is asked of the form the input
			// will actually be run in: half of an await is unfinished twice
			// over, and reporting the first complaint would be wrong.
			inAsync := rt.CheckSyntax("async function __repl() {\n" + src + "\n}")
			switch {
			case inAsync == nil:
				awaited, _ = asAwaited(rt, src)
			case strings.TrimSpace(line) != "" &&
				(isUnfinished(err) || isUnfinished(inAsync)):
				continue
			default:
				held.Reset()
				fmt.Fprintln(stderr, err)
				continue
			}
		}
		held.Reset()
		comp.noteDeclarations(src)
		evalInput(rt, loop, ctx, cmp.Or(awaited, src), awaited != "", stdout, stderr)
	}
	fmt.Fprintln(stdout)
	return 0
}

// evalInput runs one input of the prompt and prints what it produced. Ctrl-C
// while it runs interrupts it, and the prompt carries on.
func evalInput(rt *quickjs.Runtime, loop *stdlib.Loop, ctx context.Context,
	src string, awaited bool, stdout, stderr io.Writer) {
	evalCtx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	fail := func(err error) {
		if evalCtx.Err() != nil && ctx.Err() == nil {
			fmt.Fprintln(stderr, "Interrupted")
			return
		}
		report(stderr, err)
	}
	v, err := rt.EvalContext(evalCtx, src)
	if err != nil {
		fail(err)
		return
	}
	if awaited {
		// What came back is the function the input was put in; running it
		// is what awaits, and the prompt shows what it produced.
		settled, failed, err := await(loop, evalCtx, v)
		if err != nil {
			fail(err)
			return
		}
		if failed {
			report(stderr, rt.Throw(settled))
			return
		}
		v = settled
	}
	if err := loop.Run(evalCtx); err != nil {
		fail(err)
		return
	}
	// The last value is left in _, which is what a prompt is for.
	rt.Set("_", v)
	if !v.IsUndefined() {
		fmt.Fprintln(stdout, stdlib.Inspect(rt, v))
	}
}

// asAwaited puts an input that only makes sense inside an async function into
// one, and reports whether it did.
//
// A declaration is kept: `const x = await f()` would otherwise put x inside the
// function and lose it, so it becomes an assignment to a global, which is what
// a prompt means by a declaration anyway.
func asAwaited(rt *quickjs.Runtime, src string) (string, bool) {
	if rt.CheckSyntax("async function __repl() {\n"+src+"\n}") != nil {
		return "", false
	}
	body := declarationAsAssignment(src)
	// The two ends are handed in rather than taken from the promise
	// afterwards: a rejection that is only caught later is an uncaught one for
	// as long as it takes, and the prompt would report it twice.
	//
	// An expression is passed on so that the prompt has something to print; a
	// statement has nothing to show.
	if rt.CheckSyntax("async function __repl() {\nreturn (\n"+body+"\n)\n}") == nil {
		return "(async (__ok, __fail) => { try { __ok(\n" +
			body + "\n) } catch (e) { __fail(e) } })", true
	}
	return "(async (__ok, __fail) => { try {\n" +
		body + "\n;__ok(undefined) } catch (e) { __fail(e) } })", true
}

// replDeclaration matches a single simple declaration at the start of an input.
var replDeclaration = regexp.MustCompile(`^\s*(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*=`)

func declarationAsAssignment(src string) string {
	m := replDeclaration.FindStringSubmatchIndex(src)
	if m == nil {
		return src
	}
	name := src[m[2]:m[3]]
	return "globalThis." + name + " =" + src[m[1]:]
}

// await runs the loop until the wrapped input has finished and reports what it
// produced, and whether that was a failure.
func await(loop *stdlib.Loop, ctx context.Context,
	fn quickjs.Value) (quickjs.Value, bool, error) {
	var value quickjs.Value
	var failed bool
	done := make(chan struct{})
	settle := func(v quickjs.Value) {
		value = v
		select {
		case <-done:
		default:
			close(done)
		}
	}
	if _, err := fn.Call(
		func(v quickjs.Value) { settle(v) },
		func(e quickjs.Value) { failed = true; settle(e) },
	); err != nil {
		return quickjs.Value{}, false, err
	}
	if err := loop.RunUntil(ctx, done); err != nil {
		return quickjs.Value{}, false, err
	}
	return value, failed, nil
}

// isUnfinished reports whether a syntax error is the kind more input would fix.
func isUnfinished(err error) bool {
	msg := err.Error()
	for _, sign := range []string{
		"unexpected end of input",
		"unexpected end of file",
		"unterminated",
		"expected \"}\"",
		"expected \")\"",
		"expected \"]\"",
	} {
		if strings.Contains(msg, sign) {
			return true
		}
	}
	return false
}

const replHelp = `  .exit    leave
  .help    this
  _        the value of the last expression
An unfinished line is continued: type the rest of it on the next line.

Editing, on a terminal:
  Left Right, Ctrl-B Ctrl-F          move by a character
  Ctrl-Left Ctrl-Right, Alt-B Alt-F  move by a word
  Home End, Ctrl-A Ctrl-E            go to the start or the end
  Backspace Delete, Ctrl-D           delete a character
  Ctrl-W, Alt-Backspace, Alt-D       delete a word
  Ctrl-U Ctrl-K                      delete to the start or the end
  Up Down, Ctrl-P Ctrl-N             go through history, kept in ~/.qjs_history
                                     (QJS_HISTORY names another file, or none)
  Tab                                complete a name; twice lists them
  Ctrl-L                             clear the screen
  Ctrl-C                             abandon the line, or stop what is running`

// ---------------------------------------------------------------------------
// Modules
// ---------------------------------------------------------------------------

// runPolicy is --allow-run's: every program where runnable is empty, and
// otherwise one runnable names. A bare name is allowed as it is listed,
// and is found on PATH, never in the current directory. A path is allowed
// as it is listed, or where it is the very file a listed name or path is,
// so --allow-run=git allows /usr/bin/git and --allow-run=sh the /bin/sh a
// shell command runs. A path is never allowed for its base name alone:
// --allow-run=git had allowed ./git, a program the script could write
// itself.
func runPolicy(runnable []string) func(name string, args []string) error {
	if len(runnable) == 0 {
		return func(string, []string) error { return nil }
	}
	// The files the list names, found now: a name on PATH, a path from the
	// directory qjs was started in.
	var files []os.FileInfo
	for _, allowed := range runnable {
		path := allowed
		if !strings.ContainsAny(allowed, `/\`) {
			found, err := osexec.LookPath(allowed)
			if err != nil {
				continue
			}
			path = found
		}
		if fi, err := os.Stat(path); err == nil {
			files = append(files, fi)
		}
	}
	return func(name string, args []string) error {
		for _, allowed := range runnable {
			if allowed == name || runtime.GOOS == "windows" && strings.EqualFold(allowed, name) {
				return nil
			}
		}
		if filepath.IsAbs(name) {
			if fi, err := os.Stat(name); err == nil {
				for _, allowed := range files {
					if os.SameFile(fi, allowed) {
						return nil
					}
				}
			}
		}
		return fmt.Errorf("running %s is not allowed: pass --allow-run=%s", name, name)
	}
}

func cwd() string {
	dir, err := os.Getwd()
	if err != nil {
		return "/"
	}
	return dir
}

func environment() map[string]string {
	out := map[string]string{}
	for _, entry := range os.Environ() {
		if i := strings.IndexByte(entry, '='); i > 0 {
			out[entry[:i]] = entry[i+1:]
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// The command line
// ---------------------------------------------------------------------------

// parseArgs reads the command line. It returns nil options when there is
// nothing to run because something has already been printed.
func parseArgs(argv []string, stdout io.Writer) (*options, error) {
	opts := &options{}
	i := 0
	for ; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			i++
			break
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			break
		}
		name, value, hasValue := strings.Cut(a, "=")
		next := func(what string) (string, error) {
			if hasValue {
				return value, nil
			}
			if i+1 >= len(argv) {
				return "", fmt.Errorf("%s needs %s", name, what)
			}
			i++
			return argv[i], nil
		}
		switch name {
		case "-h", "--help":
			fmt.Fprintln(stdout, usage)
			return nil, nil
		case "-v", "--version":
			fmt.Fprintln(stdout, "qjs", buildVersion())
			return nil, nil
		case "-e", "--eval":
			code, err := next("code to run")
			if err != nil {
				return nil, err
			}
			opts.eval, opts.hasEval = code, true
		case "-m", "--module":
			opts.module = true
		case "-s", "--script":
			opts.script = true
		case "-i", "--interactive":
			opts.interactive = true
		case "--check":
			opts.check = true
		case "-A", "--allow-all":
			opts.allowRead = []string{""}
			opts.allowWrite = true
			opts.allowNet = []string{""}
			opts.allowEnv = true
			opts.allowRun = true
		case "--allow-read":
			dir := ""
			if hasValue {
				dir = value
			}
			opts.allowRead = append(opts.allowRead, dir)
		case "--allow-write":
			opts.allowWrite = true
			if len(opts.allowRead) == 0 {
				opts.allowRead = []string{""}
			}
			if hasValue && value != "" {
				opts.allowRead = []string{value}
			}
		case "--allow-net":
			hosts := ""
			if hasValue {
				hosts = value
			}
			if hosts == "" {
				opts.allowNet = append(opts.allowNet, "")
			} else {
				opts.allowNet = append(opts.allowNet, strings.Split(hosts, ",")...)
			}
		case "--allow-env":
			opts.allowEnv = true
		case "--allow-run":
			opts.allowRun = true
			// With a list only those programs may be started; without one,
			// any of them, which is as much as the user can do.
			if hasValue && value != "" {
				opts.runnable = append(opts.runnable, strings.Split(value, ",")...)
			} else {
				opts.runnable = nil
			}
		case "--memory-limit":
			v, err := next("a size in bytes")
			if err != nil {
				return nil, err
			}
			n, err := parseSize(v)
			if err != nil {
				return nil, err
			}
			opts.memoryLimit = n
		case "--stack-size":
			v, err := next("a number of slots")
			if err != nil {
				return nil, err
			}
			n, err := strconv.Atoi(v)
			if err != nil {
				return nil, fmt.Errorf("--stack-size wants a number, not %q", v)
			}
			opts.stackSize = n
		case "--random-seed":
			v, err := next("a number")
			if err != nil {
				return nil, err
			}
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("--random-seed wants an integer, not %q", v)
			}
			opts.randomSeed = n
		case "--timeout":
			v, err := next("a duration")
			if err != nil {
				return nil, err
			}
			d, err := time.ParseDuration(v)
			if err != nil {
				return nil, fmt.Errorf("--timeout wants a duration such as 5s, not %q", v)
			}
			opts.timeout = d
		case "--no-code-generation":
			opts.noCodegen = true
		case "--jit":
			opts.jit = true
		case "--no-jit-background":
			opts.jitSync = true
		case "--no-baseline":
			opts.noBaseline = true
		case "--no-gc-yield":
			opts.noGCYield = true
		case "--node-quirks":
			opts.nodeQuirks = true
		case "--enable-source-maps":
			opts.sourceMaps = true
		case "--inspect", "--inspect-wait", "--inspect-brk":
			// As node's: --inspect[=[host:]port], without a value only, for
			// a value would otherwise be taken for the program.
			opts.inspect = inspector.DefaultAddr
			if hasValue {
				addr, err := inspectAddr(value)
				if err != nil {
					return nil, err
				}
				opts.inspect = addr
			}
			opts.inspectWait = name != "--inspect"
			opts.inspectBrk = name == "--inspect-brk"
		default:
			return nil, fmt.Errorf("unknown option %q", a)
		}
	}
	if i < len(argv) {
		opts.file = argv[i]
		opts.args = argv[i+1:]
	}
	if opts.hasEval && opts.file != "" {
		opts.args = append([]string{opts.file}, opts.args...)
		opts.file = ""
	}
	return opts, nil
}

// inspectAddr is --inspect's [host:]port as an address: a port alone is on
// the loopback interface, as node's is.
func inspectAddr(v string) (string, error) {
	host, port, err := net.SplitHostPort(v)
	if err != nil {
		host, port = "127.0.0.1", v
	}
	if n, err := strconv.Atoi(port); err != nil || n < 0 || n > 65535 {
		return "", fmt.Errorf("--inspect: %q is not a port", v)
	}
	return net.JoinHostPort(host, port), nil
}

// parseSize reads a byte count, which may carry a k, m or g.
func parseSize(s string) (int64, error) {
	mult := int64(1)
	trimmed := strings.TrimSpace(s)
	if len(trimmed) > 0 {
		switch trimmed[len(trimmed)-1] {
		case 'k', 'K':
			mult, trimmed = 1<<10, trimmed[:len(trimmed)-1]
		case 'm', 'M':
			mult, trimmed = 1<<20, trimmed[:len(trimmed)-1]
		case 'g', 'G':
			mult, trimmed = 1<<30, trimmed[:len(trimmed)-1]
		}
	}
	n, err := strconv.ParseInt(strings.TrimSpace(trimmed), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("a size wants a number such as 64m, not %q", s)
	}
	return n * mult, nil
}

func buildVersion() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return version
}

const usage = `qjs runs JavaScript.

usage:
  qjs [options] [script.js] [arguments...]
  qjs [options] -e 'code'
  qjs [options]                 read from a prompt
  qjs [options] -               read the script from standard input

options:
  -e, --eval CODE         run CODE
  -m, --module            treat the input as an ES module
  -s, --script            treat the input as a classic script, not CommonJS
  -i, --interactive       read from a prompt after running
      --check             check the syntax and run nothing
  -h, --help              this
  -v, --version           the version

what the script may do (nothing, unless said here):
  -A, --allow-all         everything below
      --allow-read[=DIR]  read files, confined to DIR when given
      --allow-write[=DIR] write them too
      --allow-net[=HOSTS] reach the network -- fetch, sockets, listening and
                          looking names up -- or only these comma-separated
                          hosts
      --allow-env         read the environment
      --allow-run[=LIST]  start programs, or only these comma-separated ones.
                          A program can do anything you can
  A worker the script starts may do what the script may.

bounds:
      --memory-limit N    stop the script at N bytes (64m, 1g)
      --stack-size N      value slots for all call frames
      --timeout D         stop after a duration such as 5s
      --jit               enable the optional JIT (quickjs_jit build),
                          compiling in the background with more than one P
      --no-jit-background with --jit, wait for each compile instead
      --no-baseline       with --jit, the optimizing tier alone, without
                          the baseline tier (Node's --no-sparkplug)
      --no-gc-yield       at one P, never pause the script while the
                          collector marks (by default it pauses where no
                          other goroutine is runnable); the flag goes in
                          v0.52.0, the pause by default stays
      --no-code-generation   remove eval and the Function constructor

compatibility:
      --node-quirks       reproduce known Node.js deviations from standards
      --random-seed N     Math.random's numbers the same on every run: node's
                          for the same N, for every runtime; 0 for none

debugging:
      --enable-source-maps          say where in the source a script was
                                    compiled from -- TypeScript, say -- an
                                    error's stack is, by its source map
      --inspect[=[HOST:]PORT]       let a debugger -- Chrome's DevTools, VS
                                    Code -- attach, at 127.0.0.1:9229 unless
                                    given another; a debugger can do anything
                                    the script can
      --inspect-wait[=[HOST:]PORT]  wait for a debugger before running
      --inspect-brk[=[HOST:]PORT]   wait for one, and stop at the first
                                    statement`

// debugServer is the inspector --inspect started, which workers are
// attached to as they are made.
var debugServer *inspector.Server

// startInspector listens for debuggers and attaches the program's runtime,
// saying where as node does.
func startInspector(rt *quickjs.Runtime, opts *options, stderr io.Writer) (*inspector.Target, func(), error) {
	srv, err := inspector.Listen(opts.inspect)
	if err != nil {
		return nil, nil, fmt.Errorf("--inspect: %w", err)
	}
	title, url := "qjs", ""
	if opts.file != "" && opts.file != "-" {
		if abs, err := filepath.Abs(opts.file); err == nil {
			title, url = filepath.Base(abs), scriptURL(abs)
		}
	}
	target, err := srv.Attach(rt, inspector.Options{Title: title, URL: url, ScriptURL: scriptURL})
	if err != nil {
		srv.Close()
		return nil, nil, err
	}
	debugServer = srv
	fmt.Fprintln(stderr, "Debugger listening on", target.WebSocketURL())
	fmt.Fprintln(stderr, "For help, see: https://nodejs.org/en/docs/inspector")
	return target, func() {
		debugServer = nil
		srv.Close()
	}, nil
}

// scriptURL is the URL a debugger is told a script has: a file's absolute
// path as a file URL, as node's are, and any other name as it is.
func scriptURL(name string) string {
	if !filepath.IsAbs(name) {
		return name
	}
	return fileURL(name)
}
