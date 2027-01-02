package quickjs_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/gocallgen"
)

// TestGoCallsGenerated holds the calls without reflection, and the guide's list of their
// signatures, to what go generate writes.
func TestGoCallsGenerated(t *testing.T) {
	t.Parallel()
	calls, err := gocallgen.Calls()
	if err != nil {
		t.Fatal(err)
	}
	read := func(file string) []byte {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return bytes.ReplaceAll(text, []byte("\r\n"), []byte("\n"))
	}
	if !bytes.Equal(read(gocallgen.CallsFile), calls) {
		t.Errorf("%s is not what go generate . writes", gocallgen.CallsFile)
	}
	text := string(read(gocallgen.GuideFile))
	guide, err := gocallgen.Guide(text)
	if err != nil {
		t.Fatal(err)
	}
	if guide != text {
		t.Errorf("the list in %s is not what go generate . writes", gocallgen.GuideFile)
	}
}

var (
	goTypes = map[string]reflect.Type{
		"string": reflect.TypeFor[string](), "float64": reflect.TypeFor[float64](),
		"int": reflect.TypeFor[int](), "bool": reflect.TypeFor[bool](),
		"Value": reflect.TypeFor[quickjs.Value](), "...Value": reflect.TypeFor[[]quickjs.Value](),
		"*Scope": reflect.TypeFor[*quickjs.Scope](), "*Runtime": reflect.TypeFor[*quickjs.Runtime](),
		"error": reflect.TypeFor[error](),
	}
	goValueType = goTypes["Value"]
	goErrorType = goTypes["error"]
)

// goSignature is the type that a listed signature names.
func goSignature(t testing.TB, text string) reflect.Type {
	types := func(list string) (all []reflect.Type) {
		for _, name := range strings.FieldsFunc(list, func(r rune) bool { return strings.ContainsRune("(), ", r) }) {
			if goTypes[name] == nil {
				t.Fatalf("%s: no type %s", text, name)
			}
			all = append(all, goTypes[name])
		}
		return all
	}
	params, results, _ := strings.Cut(strings.TrimPrefix(text, "func("), ")")
	return reflect.FuncOf(types(params), types(results), strings.Contains(params, "..."))
}

// TestGoCallsListed asks which functions are called without reflection: those of the
// listed signatures, and those of a type with a name whose signature is listed.
func TestGoCallsListed(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	listed := func(fn any) bool {
		// One that is not nil, which is never called.
		of := reflect.MakeFunc(reflect.TypeOf(fn), func([]reflect.Value) []reflect.Value { panic("called") })
		_, listed, err := quickjs.GoFunction(rt, of.Interface(), false)
		if err != nil {
			t.Fatal(err)
		}
		return listed
	}
	all := gocallgen.Signatures()
	if len(all) != 360 {
		t.Errorf("%d signatures are listed, want 360", len(all))
	}
	seen := map[reflect.Type]bool{}
	for _, text := range all {
		typ := goSignature(t, text)
		if seen[typ] {
			t.Errorf("%s is listed twice", text)
		}
		seen[typ] = true
		if !listed(reflect.Zero(typ).Interface()) {
			t.Errorf("%s is not called without reflection", text)
		}
	}
	type (
		named     func(*quickjs.Scope, string) (quickjs.Value, error)
		namedRest func(...quickjs.Value) (quickjs.Value, error)
		text      string
	)
	for _, c := range []struct {
		fn   any
		want bool
	}{
		{named(nil), true},
		{namedRest(nil), true},
		{(func(text))(nil), false},
		{(func() text)(nil), false},
		{(func(int32))(nil), false},
		{(func(any))(nil), false},
		{(func([]quickjs.Value))(nil), false},
		{(func(bool, int))(nil), false},
		{(func(int, bool))(nil), false},
		{(func(error))(nil), false},
		{(func(int, int, int))(nil), false},
		{(func(...quickjs.Value))(nil), false},
		{(func(...int) (quickjs.Value, error))(nil), false},
		{(func(int, ...quickjs.Value) (quickjs.Value, error))(nil), false},
		{(func(*quickjs.Runtime, int))(nil), false},
		{(func(*quickjs.Runtime, *quickjs.Scope))(nil), false},
		{(func(string, *quickjs.Scope))(nil), false},
		{(func() (string, error))(nil), false},
		{(func() (error, quickjs.Value))(nil), false},
		{(func() (int, int, int))(nil), false},
	} {
		if got := listed(c.fn); got != c.want {
			t.Errorf("%T is called without reflection: %v, want %v", c.fn, got, c.want)
		}
	}
}

// TestNilGoFunction: a nil Go function is a function of the script's, whatever its
// signature, and its call ends the script with reflect's words for it.
func TestNilGoFunction(t *testing.T) {
	t.Parallel()
	for _, fn := range []any{(func())(nil), (func(string, int) quickjs.Value)(nil), (func(*quickjs.Scope, ...quickjs.Value) (quickjs.Value, error))(nil), (func(int, int, int))(nil)} {
		rt := quickjs.New()
		if err := rt.Set("f", fn); err != nil {
			t.Fatal(err)
		}
		if got := mustEval(t, rt, "typeof f").String(); got != "function" {
			t.Errorf("%T is a %s", fn, got)
		}
		_, err := rt.Eval("try { f(1, 2, 3) } catch {}")
		if got, want := firstLine(err), "quickjs: internal error: reflect.Value.Call: call of nil function"; got != want {
			t.Errorf("a call of a nil %T fails with %s, want %s", fn, got, want)
		}
		rt.Close()
	}
}

// fieldFunctions is embedded in what TestGoFunctionsOfFields gives a script.
type fieldFunctions struct{ Inner func() int }

// TestGoFunctionsOfFields gives a script the functions in a struct's fields, all of a
// listed signature: those of exported fields, and not one of another, which reflect lets
// nobody have.
func TestGoFunctionsOfFields(t *testing.T) {
	t.Parallel()
	type named func() int
	one := func() int { return 1 }
	rt := quickjs.New()
	defer rt.Close()
	err := rt.Set("o", struct {
		fieldFunctions
		hidden      func() int
		hiddenNamed named
		hiddenAny   any
		F           func() int
		Named       named
		Any         any
		List        []func() int
		Nested      *struct {
			hidden named
			F      named
		}
	}{fieldFunctions{one}, one, one, one, one, one, one, []func() int{one}, &struct {
		hidden named
		F      named
	}{one, one}})
	if err != nil {
		t.Fatal(err)
	}
	const src = `[Object.keys(o), Object.keys(o.Nested), o.F() + o.Named() + o.Any() + o.List[0]() + o.Nested.F()].join(";")`
	if got, want := mustEval(t, rt, src).String(), "F,Named,Any,List,Nested;F;5"; got != want {
		t.Errorf("the script has %s, want %s", got, want)
	}
}

// goCallScript is what the calls below are made with. Each conversion that runs script
// says so, and told is what a call ended with.
const goCallScript = `
var said = [], marker = { a: "thrown by a conversion" };
function told(x) {
	if (typeof x === "object" && x !== null) return x === marker ? "the marker" : "object " + Object.keys(x) + ":" + x.a;
	return typeof x + " " + (Object.is(x, -0) ? "-0" : typeof x === "string" ? JSON.stringify(x) : String(x));
}
function call(how) {
	said = [];
	let end;
	try { end = "gives " + told(how()) }
	catch (e) { end = "throws " + (e instanceof Error ? e.name + ": " + e.message : told(e)) }
	return said.join() + " " + end;
}
var later = { a: 1, valueOf() { said.push("later " + this.a); return this.a } };
var given = [
	undefined, null, true, false, 0, -0, 1.5, -1.9, NaN, Infinity, -Infinity, 2 ** 31, -(2 ** 31) - 1, 2 ** 53, 2 ** 63, -(2 ** 63),
	1e300, 5e-324, "", "12", " 0x1f ", "text", "é一\u{1f600}", "a\ud800b", "a longer text ".repeat(20), 10n, Symbol("s"),
	{ a: 2 }, [3], [1, 2], () => 1, later,
	{ valueOf() { said.push("valueOf"); later.a++; return 7 }, toString() { said.push("toString"); later.a += 10; return "its text" } },
	{ valueOf() { said.push("throws"); throw marker }, toString() { said.push("throws"); throw marker } },
	{ valueOf() { return {} }, toString() { return {} } },
];
var ways = {
	"none": f => f(),
	"a third": f => f(1, 2, 3),
	"call": f => f.call(given, 4, 5),
	"apply": f => f.apply(undefined, [4, later]),
	"bind": f => f.bind(null, "6")(7),
	"new": f => typeof new f(8, 9),
	"construct": f => typeof Reflect.construct(f, [1], Object),
	"callback": f => [11, 12].map(f).length,
	"sort": f => String([2, 1].sort(f)),
	"getter": f => Object.defineProperty({}, "x", { get: f }).x,
	"reason": f => { Promise.reject(1).catch(f) },
	"loop": f => { let n = 0; for (let i = 0; i < 150; i++) f(i, "t" + i), n++; return n },
	"length": f => f.length + f.name,
};
function all(f) {
	const out = [];
	for (let i = 0; i < given.length; i++) {
		later.a = 1;
		out.push(i + ": " + call(() => f(given[i], given[(i * 11 + 31) % given.length])));
	}
	for (const w in ways) out.push(w + ": " + call(() => ways[w](f)));
	return out.join("\n");
}`

// A goCaller is one way of calling a function that says what it is given, and returns and
// does what it is told.
type goCaller struct {
	rt    *quickjs.Runtime
	said  strings.Builder
	kept  []quickjs.Value // the last call's arguments, which end with it for a *Scope
	scope *quickjs.Scope
	calls int
	goOn  chan bool         // closed once the other goroutine's call may go on
	other sync.WaitGroup    // that goroutine, which is not to be in the runtime as it is closed
	do    func(c *goCaller) // in the function
	ret   func(c *goCaller, typ reflect.Type) reflect.Value
}

// fn is the function, of the type typ.
func (c *goCaller) fn(typ reflect.Type) any {
	return reflect.MakeFunc(typ, func(args []reflect.Value) []reflect.Value {
		c.calls++
		c.kept, c.scope = c.kept[:0], nil
		c.said.WriteString("(")
		for _, a := range args {
			c.note(a.Interface())
		}
		fmt.Fprintf(&c.said, ") with %d scopes\n", c.rt.OpenScopes())
		if c.do != nil {
			c.do(c)
		}
		out := make([]reflect.Value, typ.NumOut())
		for i := range out {
			out[i] = c.ret(c, typ.Out(i))
		}
		return out
	}).Interface()
}

func (c *goCaller) note(a any) {
	switch x := a.(type) {
	case float64:
		fmt.Fprintf(&c.said, "%x, ", math.Float64bits(x))
	case quickjs.Value:
		fmt.Fprintf(&c.said, "a %s %q, ", x.Kind(), describe(x, nil))
		c.kept = append(c.kept, x)
	case []quickjs.Value:
		fmt.Fprintf(&c.said, "%d, nil %v: ", len(x), x == nil)
		for _, v := range x {
			c.note(v)
		}
	case *quickjs.Scope:
		c.scope = x
		c.said.WriteString("a scope, ")
	case *quickjs.Runtime:
		fmt.Fprintf(&c.said, "its runtime %v, ", x == c.rt)
	default:
		fmt.Fprintf(&c.said, "%T %#v, ", a, a)
	}
}

// ended says what the arguments of the last call are after it.
func (c *goCaller) ended() {
	for _, v := range c.kept {
		_, err := v.Get("a")
		fmt.Fprintf(&c.said, "kept: %v; ", err)
	}
	fmt.Fprintf(&c.said, "%d scopes are open\n", c.rt.OpenScopes())
}

// goReturns are what the functions return, by the result's type: a transcript has a call
// for each.
func goReturns(c *goCaller, typ reflect.Type, foreign quickjs.Value) []any {
	switch typ {
	case goTypes["string"]:
		return []any{"", "text", "é\u4e00\U0001f600", "a\xffb", strings.Repeat("long ", 50)}
	case goTypes["float64"]:
		return []any{0.0, math.Copysign(0, -1), 1.5, math.NaN(), math.Inf(-1), 1e300}
	case goTypes["int"]:
		return []any{0, -1, math.MaxInt, math.MinInt}
	case goTypes["bool"]:
		return []any{true, false}
	case goValueType:
		made, _ := c.rt.Eval(`({ a: "made" })`)
		released, _ := c.rt.Eval(`({ a: "released" })`)
		released.Release()
		scope := c.rt.NewScope()
		ended := scope.Value(made)
		scope.Close()
		text, _ := c.rt.Eval(`"a text".concat(1)`)
		return []any{quickjs.Value{}, made, released, ended, text, foreign}
	case goErrorType:
		_, thrown := c.rt.Eval(`throw marker`)
		return []any{nil, errors.New("of Go"), thrown, fmt.Errorf("it says: %w", thrown), c.rt.ThrowRangeError("of %d", 1), (*goCallError)(nil), context.Canceled}
	}
	panic(typ)
}

// A goCallError is an error whose nil pointer is one too.
type goCallError struct{}

func (*goCallError) Error() string { return "a nil pointer's" }

// goTranscript is all that calls of a function of the type typ come to, on both sides.
func goTranscript(t *testing.T, c *goCaller, typ reflect.Type, reflected bool, foreign quickjs.Value) string {
	must := func(v quickjs.Value, err error) string {
		if err != nil {
			t.Fatalf("%v: %v", typ, err)
		}
		return v.String()
	}
	c.said.Reset()
	c.do = nil
	c.ret = func(c *goCaller, typ reflect.Type) reflect.Value {
		if typ == goValueType && len(c.kept) != 0 {
			return reflect.ValueOf(c.kept[len(c.kept)-1]) // of the call's scope, if it has one
		}
		return reflect.Zero(typ)
	}
	f, _, err := quickjs.GoFunction(c.rt, c.fn(typ), reflected)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.rt.Set("f", f); err != nil {
		t.Fatal(err)
	}
	c.said.WriteString(must(c.rt.Eval("all(f)")))
	c.ended()
	if err := c.rt.RunJobs(); err != nil {
		t.Fatal(err)
	}
	one := func(name string) {
		end, err := c.rt.Eval(`later.a = 1; call(() => f("1", later))`)
		fmt.Fprintf(&c.said, "%s: %s\n", name, describe(end, err)) // the error of a result that is no value
		c.ended()
	}
	// Every result, and beside every error.
	plain := c.ret
	for i := range typ.NumOut() {
		for j, ret := range goReturns(c, typ.Out(i), foreign) {
			c.ret = func(c *goCaller, of reflect.Type) reflect.Value {
				if of != typ.Out(i) {
					return plain(c, of)
				}
				v := reflect.New(of).Elem()
				if ret != nil {
					v.Set(reflect.ValueOf(ret))
				}
				return v
			}
			one(fmt.Sprintf("result %d, %d", i, j))
		}
	}
	c.ret = plain
	// What the function does meanwhile.
	for _, do := range []struct {
		name string
		do   func(c *goCaller)
	}{
		{"collects", func(c *goCaller) {
			c.rt.GC()
			for _, v := range c.kept {
				c.note(v)
			}
		}},
		{"runs script", func(c *goCaller) {
			c.do = nil
			v, err := c.rt.Eval(`[1, 2].map(x => x + 1).join() + call(() => f("nested", 3))`)
			c.said.WriteString(describe(v, err))
		}},
		{"runs script that throws", func(c *goCaller) {
			v, err := c.rt.Eval(`throw marker`)
			c.said.WriteString(describe(v, err))
		}},
		{"recovers a panic of its own", func(c *goCaller) {
			defer func() { fmt.Fprint(&c.said, recover()) }()
			panic("its own")
		}},
		{"has a scope of its own", func(c *goCaller) {
			s := c.rt.NewScope()
			v, _ := c.rt.Eval(`({ a: {} })`)
			_, err := s.Value(v).Get("a")
			fmt.Fprint(&c.said, err, c.rt.OpenScopes())
			s.Close()
		}},
		{"ends its scope", func(c *goCaller) {
			if c.scope != nil {
				c.scope.Close()
			}
		}},
	} {
		c.do = do.do
		one(do.name)
	}
	c.do = nil
	return c.said.String()
}

// goEnds are the ways in which a call, and the script with it, does not come back.
var goEnds = []struct {
	name string
	src  string
	do   func(c *goCaller, cancel func())
}{
	{"panics", "", func(*goCaller, func()) { panic(errors.New("its own")) }},
	{"exits", "", func(*goCaller, func()) { runtime.Goexit() }},
	{"closes the runtime", "", func(c *goCaller, _ func()) { c.rt.Close() }},
	{"recovers a panic of a call", "", func(c *goCaller, _ func()) {
		defer func() { fmt.Fprint(&c.said, "recovered ", recover() != nil, "\n") }()
		v, _, _ := quickjs.GoFunction(c.rt, func(int, int, int) { panic("below") }, true)
		c.rt.Set("below", v)
		c.rt.Eval(`below(1, 2, 3)`)
	}},
	{"is interrupted", "", func(_ *goCaller, cancel func()) { cancel() }},
	{"is called with one that closes the runtime", `let x = { valueOf() { shut(); return 1 }, toString() { shut(); return "s" } }; f(x, x)`, nil},
	{"is called with one that panics", `let x = { valueOf() { breaks(); return 1 }, toString() { breaks(); return "s" } }; f(x, x)`, nil},
	{"returns under a call of another goroutine", "", func(c *goCaller, _ func()) {
		if c.calls > 1 {
			return
		}
		waits := make(chan bool)
		c.other.Add(1)
		go func() {
			defer c.other.Done()
			defer func() { recover() }()
			c.rt.Set("wait", func() { waits <- true; <-c.goOn })
			c.rt.Eval(`[1].map(() => wait())`)
		}()
		<-waits
	}},
}

func firstLine(x any) string {
	line, _, _ := strings.Cut(fmt.Sprint(x), "\n")
	return line
}

// goEnd is what a call comes to that ends in one of goEnds.
func goEnd(t *testing.T, typ reflect.Type, reflected bool, end int) string {
	c := &goCaller{rt: quickjs.New(quickjs.WithJIT()), goOn: make(chan bool)}
	defer c.rt.Close()
	defer c.other.Wait()
	defer close(c.goOn)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e := goEnds[end]
	c.ret = func(_ *goCaller, typ reflect.Type) reflect.Value { return reflect.Zero(typ) }
	if e.do != nil {
		c.do = func(c *goCaller) { e.do(c, cancel) }
	}
	f, _, err := quickjs.GoFunction(c.rt, c.fn(typ), reflected)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.rt.Eval(goCallScript); err != nil {
		t.Fatal(err)
	}
	after := 0
	for name, fn := range map[string]any{"f": f, "after": func() { after++ }, "shut": func() { c.rt.Close() }, "breaks": func() { panic("as it converts") }} {
		if err := c.rt.Set(name, fn); err != nil {
			t.Fatal(err)
		}
	}
	src := e.src
	if src == "" {
		src = "f(1, 2)"
	}
	done := make(chan string, 1)
	go func() {
		got := "the goroutine ends"
		defer func() { done <- got }()
		p, err := caught(func() error {
			_, err := c.rt.EvalContext(ctx, `try { `+src+`; for (let i = 0; i < 1e5; i++); after() } catch { after() } finally { after() } after()`)
			return err
		})
		got = fmt.Sprintf("panics with %v, fails with %v, closed %v, cancelled %v", firstLine(p), firstLine(err), errors.Is(err, quickjs.ErrClosed), errors.Is(err, context.Canceled))
	}()
	got := <-done
	_, err = c.rt.Eval("1")
	return fmt.Sprintf("%s%s; %d calls, %d steps after it; then %v, %d scopes", c.said.String(), got, c.calls, after, firstLine(err), c.rt.OpenScopes())
}

// TestGoCallsBothWays calls functions of the listed signatures without reflection and by
// it, and holds all that the script and the function see of them to be the same. It takes
// one signature in three, and under -short one in seven, which has every list of parameters
// that stands with all eight results, and each of those; and all that have fewer results.
func TestGoCallsBothWays(t *testing.T) {
	t.Parallel()
	other := quickjs.New()
	defer other.Close()
	foreign := mustEval(t, other, `({ a: "foreign" })`)
	var ways [2]*goCaller
	for i := range ways {
		ways[i] = &goCaller{rt: quickjs.New(quickjs.WithJIT())}
		defer ways[i].rt.Close()
		mustEval(t, ways[i].rt, goCallScript)
	}
	differ := 0
	same := func(what, direct, reflected string) {
		if direct == reflected || differ > 5 {
			return
		}
		differ++
		a, b := strings.Split(direct, "\n"), strings.Split(reflected, "\n")
		for i := range a {
			if i == len(b) || a[i] != b[i] {
				t.Errorf("%s: line %d is\n%.300q without reflection and\n%.300q by it", what, i, a[i], strings.Join(b[i:min(i+1, len(b))], ""))
				return
			}
		}
		t.Errorf("%s: %d lines without reflection, %d by it", what, len(a), len(b))
	}
	every := 3
	if testing.Short() {
		every = 7
	}
	for i, text := range gocallgen.Signatures() {
		if i%every != 0 && !strings.Contains(text, "...") && !strings.Contains(text, "*Runtime") {
			continue
		}
		typ := goSignature(t, text)
		direct := goTranscript(t, ways[0], typ, false, foreign)
		same(text, direct, goTranscript(t, ways[1], typ, true, foreign))
		if ways[0].calls == 0 || ways[0].calls != ways[1].calls {
			t.Fatalf("%s: %d calls without reflection, %d by it", text, ways[0].calls, ways[1].calls)
		}
		for end := range goEnds {
			if (i+end)%len(goEnds) != 0 && testing.Short() {
				continue
			}
			same(text+" "+goEnds[end].name, goEnd(t, typ, false, end), goEnd(t, typ, true, end))
		}
	}
}
