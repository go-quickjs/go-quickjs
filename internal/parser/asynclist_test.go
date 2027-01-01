package parser

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/ast"
)

// asyncListContexts are the contexts TestAsyncList parses each text in, on a
// line of its own.
var asyncListContexts = []struct {
	before, after string
	opts          Options
}{
	{"\n", "", Options{}},
	{"\n", "", Options{Strict: true}},
	{"\n", "", Options{Module: true}},
	{"async function f(){\n", "\n}", Options{}},
	{"function*f(){\n", "\n}", Options{}},
}

// TestAsyncList holds what the parenthesis after `async` is read as, which its
// end and the token after it decide: an arrow's parameters, or the arguments
// of a call. want is the tree a script has, or its error with the column it is
// at, and then, where they differ from it, whether strict code, a module, an
// async function and a generator take the text ("ok") or their errors.
func TestAsyncList(t *testing.T) {
	t.Parallel()
	for _, c := range asyncListCases {
		for i := range asyncListContexts {
			want := c.want[0]
			if i > 0 && len(want) > 0 && want[0] == '(' {
				want = "ok"
			}
			if len(c.want) > 1 && c.want[i] != "" {
				want = c.want[i]
			}
			if got := asyncListParse(c.src, i); got != want {
				t.Errorf("%q in context %d:\n  %s\nwant\n  %s", c.src, i, got, want)
			}
		}
	}
}

func asyncListParse(src string, context int) string {
	ctx := asyncListContexts[context]
	prog, err := Parse(ctx.before+src+ctx.after, ctx.opts)
	switch {
	case err != nil:
		e := err.(*Error)
		return fmt.Sprintf("%d:%d %s", e.Line-1, e.Col, e.Msg)
	case context == 0:
		return dump(prog)
	}
	return "ok"
}

// asyncListCases are TestAsyncList's texts and what each context makes of
// them: of one string all make the same.
var asyncListCases = []struct {
	src  string
	want []string
}{
	{"async(await)", []string{"(call async await)", "", `1:12 unexpected punctuator ")"`, `1:12 unexpected punctuator ")"`, ""}},
	{"async(await x)", []string{`1:13 expected ")" but found identifier "x"`, "", "ok", "ok", ""}},
	{"async(...a)", []string{"(call async (... a))"}},
	{"async(a,)", []string{"(call async a)"}},
	{"async(a=1)", []string{"(call async (= a 1))"}},
	{"async({a}={})", []string{"(call async (= (opat (prop a a)) (object)))"}},
	{"async({a=1})", []string{"1:8 unsupported expression *ast.AssignPattern"}},
	{"async({a=1})=>a", []string{"(async arrow ((opat (prop a (def a 1)))) ((return a)))"}},
	{"async(x)\n=>x", []string{`2:1 unexpected punctuator "=>"`}},
	{"async\n(x)=>x", []string{`2:4 expected ';' but found punctuator "=>"`}},
	{"async(await)=>1", []string{`1:13 expected ';' but found punctuator "=>"`, "", `1:12 unexpected punctuator ")"`, `1:12 unexpected punctuator ")"`, ""}},
	{"async(a=await)=>1", []string{`1:15 expected ';' but found punctuator "=>"`, "", `1:14 unexpected punctuator ")"`, `1:14 unexpected punctuator ")"`, ""}},
	{"async(a=await x)=>1", []string{`1:15 expected ")" but found identifier "x"`, "", `1:17 expected ';' but found punctuator "=>"`, `1:17 expected ';' but found punctuator "=>"`, ""}},
	{"async(a=(await)=>1)=>1", []string{`1:20 expected ';' but found punctuator "=>"`, "", `1:15 unexpected punctuator ")"`, `1:15 unexpected punctuator ")"`, ""}},
	{"async(a=await=>1)=>1", []string{`1:18 expected ';' but found punctuator "=>"`, "", `1:9 "await" is reserved in module code`, `1:9 cannot bind "await" inside an async function`, ""}},
	{"async(a=()=>await)=>1", []string{"(async arrow ((def a (arrow () ((return await))))) ((return 1)))", "", `1:13 "await" is reserved here`, "", ""}},
	{"async(a=function(){await})=>1", []string{"(async arrow ((def a (function () (await)))) ((return 1)))", "", `1:20 "await" is reserved here`, "", ""}},
	{"async(a=function await(){})=>1", []string{"(async arrow ((def a (function await () ()))) ((return 1)))", "", `1:18 "await" is reserved in module code`, "", ""}},
	{"async(a=class await{})=>1", []string{`1:23 expected ';' but found punctuator "=>"`, "", `1:15 "await" is reserved in module code`, `1:15 cannot bind "await" inside an async function`, ""}},
	{"async(a=class{[await](){}})=>1", []string{`1:28 expected ';' but found punctuator "=>"`, "", `1:21 unexpected punctuator "]"`, `1:21 unexpected punctuator "]"`, ""}},
	{"async({await})=>1", []string{`1:15 expected ';' but found punctuator "=>"`, "", `1:13 "await" is reserved here`, `1:13 "await" is reserved here`, ""}},
	{"async(...await)=>1", []string{`1:16 expected ';' but found punctuator "=>"`, "", `1:15 unexpected punctuator ")"`, `1:15 unexpected punctuator ")"`, ""}},
	{`async(aw\u0061it)=>1`, []string{`1:18 expected ';' but found punctuator "=>"`, "", `1:7 "await" is reserved here`, `1:7 "await" is reserved here`, ""}},
	{"async(a=async(await))=>1", []string{`1:22 expected ';' but found punctuator "=>"`, "", `1:20 unexpected punctuator ")"`, `1:20 unexpected punctuator ")"`, ""}},
	{"async(a,a)=>1", []string{`1:14 parameter "a" is bound twice`, "", "", `2:1 parameter "a" is bound twice`, `2:1 parameter "a" is bound twice`}},
	{"async(a,[a])=>1", []string{`1:16 parameter "a" is bound twice`, "", "", `2:1 parameter "a" is bound twice`, `2:1 parameter "a" is bound twice`}},
	{"async([a.b])=>1", []string{"1:13 a property access is not a valid binding target"}},
	{"async((a,b))=>1", []string{"1:13 invalid destructuring target"}},
	{"async(a+b)=>1", []string{"1:11 invalid destructuring target"}},
	{"async(...a,)=>1", []string{`1:13 expected ';' but found punctuator "=>"`}},
	{"async(...a,b)=>1", []string{`1:14 expected ';' but found punctuator "=>"`}},
	{"async(...a=1)=>1", []string{`1:14 expected ';' but found punctuator "=>"`}},
	{"async(...(a))=>1", []string{`1:14 expected ';' but found punctuator "=>"`}},
	{"async(...[a,...b])=>1", []string{"(async arrow ((rest (apat a (rest b)))) ((return 1)))"}},
	{"async(...[a,...b,])=>1", []string{`1:20 expected ';' but found punctuator "=>"`}},
	{"async(...[a.b])=>1", []string{`1:16 expected ';' but found punctuator "=>"`}},
	{"async(...{a,...b})=>1", []string{"(async arrow ((rest (opat (prop a a) (rest b)))) ((return 1)))"}},
	{"async(...a())=>1", []string{`1:14 expected ';' but found punctuator "=>"`}},
	{"async(eval)=>1", []string{"(async arrow (eval) ((return 1)))", `1:12 cannot bind "eval" in strict mode`, `1:12 cannot bind "eval" in strict mode`, "", ""}},
	{"async(...eval)=>1", []string{"(async arrow ((rest eval)) ((return 1)))", `1:15 expected ';' but found punctuator "=>"`, `1:15 expected ';' but found punctuator "=>"`, "", ""}},
	{"async(a)=>{'use strict'}", []string{`(async arrow (a) ("use strict"))`}},
	{"async(a=1)=>{'use strict'}", []string{`1:26 a function with a non-simple parameter list cannot declare "use strict"`}},
	{"async(...a)=>{'use strict'}", []string{`1:27 a function with a non-simple parameter list cannot declare "use strict"`}},
	{"1+async(a)=>1", []string{`1:11 expected ';' but found punctuator "=>"`}},
	{"new async(a)", []string{"(new async a)"}},
	{"new async(a)(b)", []string{"(call (new async a) b)"}},
	{"new async(a)=>1", []string{`1:16 an arrow function cannot be the callee of "new"`, "", "", `2:1 an arrow function cannot be the callee of "new"`, `2:1 an arrow function cannot be the callee of "new"`}},
	{"async(a).b", []string{"(. (call async a) b)"}},
	{"async(a)`b`", []string{`(tagged (call async a) (tpl "b"))`}},
	{"async(a)(b)", []string{"(call (call async a) b)"}},
	{"async?.(a)", []string{"(chain (?call async a))"}},
	{"async(a)/b/c", []string{"(/ (/ (call async a) b) c)"}},
	{"class A extends async(a){}", []string{"(decl (class A extends (call async a)))"}},
	{"class A extends async(a)=>1{}", []string{`1:25 expected "{" but found punctuator "=>"`}},
	{"for(async(a=b in c)=>1;;)break", []string{"(for (async arrow ((def a (in b c))) ((return 1))) _ _ (break))"}},
	{"for(async(a) in b);", []string{"(for-in (call async a) b empty)", "1:14 invalid destructuring target", "1:14 invalid destructuring target", "", ""}},
	{"for(async(async(await,a)) in b);", []string{"(for-in (call async (call async await a)) b empty)", "1:27 invalid destructuring target", `1:22 unexpected punctuator ","`, `1:22 unexpected punctuator ","`, ""}},
	{"for(async(a) of b);", []string{"(for-of (call async a) b empty)", "1:14 invalid destructuring target", "1:14 invalid destructuring target", "", ""}},
	{"for(async of=>{};;)break", []string{"(for (async arrow (of) ()) _ _ (break))"}},
	{"for(async of[1]);", []string{`1:11 "async" cannot be the left-hand side of a for-of`}},
	{"async function g(){for await(async of x);}", []string{"(decl (async function g () ((for-await-of async x empty))))"}},
	{"for(async of=>1 of x);", []string{"1:17 invalid destructuring target"}},
	{"for(async(a)=>1;;)break", []string{"(for (async arrow (a) ((return 1))) _ _ (break))"}},
	{"for(async(a).b of c);", []string{"(for-of (. (call async a) b) c empty)"}},
	{"async(async(a)=>a)", []string{"(call async (async arrow (a) ((return a))))"}},
	{"async(a=async(b=async(c)=>c)=>b)=>a", []string{"(async arrow ((def a (async arrow ((def b (async arrow (c) ((return c))))) ((return b))))) ((return a)))"}},
	{"async(a=`${async(b)}`)=>a", []string{`(async arrow ((def a (tpl "" (call async b) ""))) ((return a)))`}},
	{"async(a=/b/)=>a", []string{"(async arrow ((def a /b/)) ((return a)))"}},
	{"async(a)=>a\n/b/c", []string{"(async arrow (a) ((return (/ (/ a b) c))))"}},
	{"async(x,await)", []string{"(call async x await)", "", `1:14 unexpected punctuator ")"`, `1:14 unexpected punctuator ")"`, ""}},
	{"async(x=>await)", []string{"(call async (arrow (x) ((return await))))", "", `1:10 "await" is reserved here`, "", ""}},
	{"async(yield)=>1", []string{"(async arrow (yield) ((return 1)))", `1:7 "yield" is reserved in strict mode`, `1:7 "yield" is reserved in strict mode`, "", `1:13 expected ';' but found punctuator "=>"`}},
	{"async({__proto__:a,__proto__:b})", []string{"1:20 an object literal may have only one __proto__ property"}},
	{"async({__proto__:a,__proto__:b})=>1", []string{"(async arrow ((opat (prop __proto__ a) (prop __proto__ b))) ((return 1)))"}},
	{"async(...{a=1})", []string{"1:11 unsupported expression *ast.AssignPattern"}},
	{"async(...{a=1})=>a", []string{"(async arrow ((rest (opat (prop a (def a 1))))) ((return a)))"}},
	{"async(,)", []string{`1:7 unexpected punctuator ","`}},
	{"async(a b)", []string{`1:9 expected ")" but found identifier "b"`}},
	{"async(a", []string{`1:8 expected ")" but found end of input`, "", "", `2:1 expected ")" but found punctuator "}"`, `2:1 expected ")" but found punctuator "}"`}},
	{"(async)(a)=>1", []string{`1:11 expected ';' but found punctuator "=>"`}},
	{"async(async function(){await 1})", []string{"(call async (async function () ((await 1))))"}},
	{"async(a)=>await a", []string{"(async arrow (a) ((return (await a))))"}},
}

// asyncListForms are forms the parser reads more than one way, or may: each
// names `a` besides what stands in it at the X.
var asyncListForms = []string{
	"async(a,X)", "async(a=X)", "async(a=X)=>a", "async(a,b=X)=>a", "async(...[a=X])=>a",
	"async(...a,X)", "async(a,...X)", "async(a=>X)", "async a=>X", "async(a)=>X",
	"new async(a,X)", "(class extends async(a,X){})", "(class{[async(a,X)](){}})",
	"(a=X)=>a", "(a,b=X)=>a", "({a=X})=>a", "([a=X])=>a", "({a:b=X})=>a", "(a,...[b=X])=>a",
	"a=>X", "(a,X)", "[a,X]", "({a:X})", "({a,...X})", "({a=X}={})", "[a=X]=[]", "({async a(b=X){}})",
	"({get a(){return X}})", "({get:X,a})", "({async:X,a})", "(class{static async a(b=X){}})",
	"(class{static a=X})", "(class{static{a,X}})", "(class{get a(){X}})", "`${a}${X}`", "async`${a}${X}`",
	"a/(X)/a", "[/a/,a,X]", "(function(a=X){})", "(function*(a){yield X})", "(async function(a){await(X)})",
	"(()=>{for(async(a,X);;);})", "(()=>{for(async(a,X).b of a);})", "(()=>{let{a=X}=a})", "(()=>{a:{X;a}})",
	"import(X,a)", "async(a,X).a", "async(a)(X)", "async?.(a,X)", "(a?X:a)", "(a?(b=X)=>a:a)",
}

// TestAsyncListReadOnce holds the parser to reading what stands in each form
// once, however the forms nest: the identifiers it makes, those of a reading
// it gave up among them, grow by as many with each level.
func TestAsyncListReadOnce(t *testing.T) {
	t.Parallel()
	made := func(around []string, depth int) int {
		src := "a"
		for i := range depth {
			src = strings.Replace(around[i%len(around)], "X", src, 1)
		}
		prog, err := Parse("(function(){"+src+"})", Options{})
		if err != nil {
			t.Fatalf("%q %d deep: %v", around, depth, err)
		}
		return int(prog.Body[0].(*ast.ExprStmt).X.(*ast.FuncLit).TreeIdents)
	}
	check := func(around []string, deep int) {
		n := len(around)
		base, step := made(around, 4*n), made(around, 8*n)-made(around, 4*n)
		for _, d := range []int{12, deep} {
			if got, want := made(around, d*n), base+(d-4)/4*step; got != want {
				t.Fatalf("%q %d deep: %d identifiers made, want %d", around, d*n, got, want)
			}
		}
	}
	for _, f := range asyncListForms {
		check([]string{f}, 200)
	}
	for _, f := range asyncListForms {
		for _, g := range asyncListForms {
			check([]string{f, g}, 20)
		}
	}
}

// TestAsyncListAskedTwice holds that a function's text parsed by itself is no
// function where its parameters would suspend, though the parser looks at it
// as an arrow and then as an expression.
func TestAsyncListAskedTwice(t *testing.T) {
	t.Parallel()
	for _, src := range []string{"async(a=`${yield*async}`)=>1", "async(a={[yield]:1})=>1"} {
		fn, err := ParseFunction(src, 0, len(src), ast.FunctionOptions{Yield: true})
		if err == nil || err.Error() != "SyntaxError: no function at the position (line 1, column 6)" {
			t.Errorf("%q: %v, %v", src, fn, err)
		}
	}
	const src = "async(a={[async(a)]:1})=>a"
	if fn, err := ParseFunction(src, 0, len(src), ast.FunctionOptions{Yield: true}); err != nil || len(fn.Params) != 1 {
		t.Errorf("%q: %v, %v", src, fn, err)
	}
}
