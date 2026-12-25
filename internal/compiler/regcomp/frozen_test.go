package regcomp

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/ast"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// thawAll thaws f's body, frozen, and those of the functions it makes, as
// their first calls would.
func thawAll(f *bytecode.Function) *later {
	f.Pool()
	x := f.Reg.Body().Lazy.(*later)
	for _, c := range x.body.Constants {
		if c.Fn != nil && c.Fn.Frozen() {
			thawAll(c.Fn)
		}
	}
	return x
}

// freezableThawed is freezable of f, thawed first where its compile's aging
// has frozen it. The queue's work is held.
func freezableThawed(f *bytecode.Function) *later {
	f.Pool()
	return freezable(f)
}

// sameFrozen says how functions a and b, b thawed, and those they make
// differ, or is empty.
func sameFrozen(a, b *bytecode.Function, x, y *later) string {
	where := func(what string, p, q any) string {
		return fmt.Sprintf("%s (%d): %s: %v, thawed %v", a.Name, a.Start, what, p, q)
	}
	va, vb := reflect.ValueOf(a).Elem(), reflect.ValueOf(b).Elem()
	for i := range va.NumField() {
		switch name := va.Type().Field(i).Name; name {
		case "Reg", "VMCode":
		case "Script":
			if a.Script != b.Script {
				return where(name, a.Script, b.Script)
			}
		default:
			if p, q := va.Field(i).Interface(), vb.Field(i).Interface(); !reflect.DeepEqual(p, q) {
				return where(name, p, q)
			}
		}
	}
	if x.opts != y.opts || x.params != y.params || x.reparse != y.reparse || x.body.Apart != y.body.Apart {
		return where("body", x.opts, y.opts)
	}
	if !reflect.DeepEqual(x.body.Locals, y.body.Locals) {
		return where("locals", x.body.Locals, y.body.Locals)
	}
	if !reflect.DeepEqual(x.rec, y.rec) {
		return where("record", fmt.Sprintf("%+v %+v", x.rec, x.rec.rare), fmt.Sprintf("%+v %+v", y.rec, y.rec.rare))
	}
	if len(x.body.Constants) != len(y.body.Constants) || (x.body.Constants == nil) != (y.body.Constants == nil) {
		return where("constants", len(x.body.Constants), len(y.body.Constants))
	}
	for i, p := range x.body.Constants {
		q := y.body.Constants[i]
		f, g := p.Fn, q.Fn
		p.Fn, q.Fn = nil, nil
		if p != q || (f == nil) != (g == nil) {
			return where(fmt.Sprintf("constant %d", i), p, q)
		}
		if f == g {
			continue
		}
		if s := sameFrozen(f, g, f.Reg.Body().Lazy.(*later), g.Reg.Body().Lazy.(*later)); s != "" {
			return s
		}
	}
	return ""
}

// FreezeAll freezes and thaws the functions main makes that can be, and
// fails t where one does not come back as it was. It is how many it froze and
// how many it could not, and their bytes.
func FreezeAll(t testing.TB, main *bytecode.Function) (frozen, kept, bytes int) {
	t.Helper()
	freezes.work.Lock()
	defer freezes.work.Unlock()
	return freezeAll(t, main)
}

// freezeAll is FreezeAll, the queue's work held.
func freezeAll(t testing.TB, main *bytecode.Function) (frozen, kept, bytes int) {
	t.Helper()
	type made struct {
		fn *bytecode.Function
		x  *later
		at uint32
	}
	var done []made
	z := newFreezer(main.Script.Text())
	z.wait = true
	for _, c := range main.Constants {
		if c.Fn == nil {
			continue
		}
		x := freezableThawed(c.Fn)
		if x == nil {
			kept++
			f, k, b := freezeAll(t, &bytecode.Function{Script: main.Script, Constants: c.Fn.Pool()})
			frozen, kept, bytes = frozen+f, kept+k, bytes+b
			continue
		}
		at, ok := z.body(c.Fn, x)
		if !ok {
			t.Fatalf("%s (%d) is not written", c.Fn.Name, c.Fn.Start)
		}
		done = append(done, made{c.Fn, x, at})
	}
	block := z.seal()
	for _, m := range done {
		if !m.fn.Reg.FreezeWaiting(&m.x.body, block, m.at) || !m.fn.Frozen() {
			t.Fatalf("%s (%d) is not frozen", m.fn.Name, m.fn.Start)
		}
		if s := sameFrozen(m.fn, m.fn, m.x, thawAll(m.fn)); s != "" {
			t.Fatal(s)
		}
	}
	return frozen + z.n, kept + len(z.fns), bytes + len(z.b)
}

// ThawedAsItWas freezes and thaws f, which makes no function, and says how it
// comes back different from what it was, record and tables, or is empty; and
// the locals it had.
func ThawedAsItWas(t testing.TB, f *bytecode.Function) (diff string, locals []bytecode.LocalDesc) {
	t.Helper()
	freezes.work.Lock()
	defer freezes.work.Unlock()
	x := freezableThawed(f)
	if x == nil {
		t.Fatalf("%s cannot be frozen", f.Name)
	}
	freezeNow(f)
	if !f.Frozen() {
		t.Fatalf("%s is not frozen", f.Name)
	}
	return sameFrozen(f, f, x, thawAll(f)), x.body.Locals
}

// fill sets v, a field of what is frozen, and what is in it to something
// that is not zero.
func fill(v reflect.Value, n *int64) {
	*n++
	if !v.CanSet() {
		v = reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
	}
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(*n%100 + 1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(*n%100 + 1))
	case reflect.Float64:
		v.SetFloat(float64(*n) + 0.5)
	case reflect.String:
		v.SetString(fmt.Sprint("name", *n))
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem(), n)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 3, 3))
		for i := range v.Len() {
			fill(v.Index(i), n)
		}
	case reflect.Array:
		for i := range v.Len() {
			fill(v.Index(i), n)
		}
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		for range 3 {
			key, val := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
			fill(key, n)
			fill(val, n)
			v.SetMapIndex(key, val)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			fill(v.Field(i), n)
		}
	case reflect.Interface:
		if v.Type() == reflect.TypeFor[ast.Expr]() {
			v.Set(reflect.ValueOf(&ast.NumberLit{Value: float64(*n)}))
		}
	}
}

// Every field of a function, its tables and its record comes back from a
// block, or is one a frozen function has not: a field added to any of them
// fails this until the block holds it, or freezable refuses what sets it.
func TestFrozenFunctionsKeepEveryField(t *testing.T) {
	t.Parallel()
	// What freezable refuses, and what the block's reader makes.
	functions := []string{"EvalScopes", "Templates", "HasDirectEval", "Debug", "TopLevel", "Anonymous", "VMCode", "Constants", "Locals", "Reg", "Script", "Source"}
	records := []string{"checked", "Bail"}
	rares := []string{"forInInits", "evals", "templates", "top", "debugs", "unmarked"}
	script := bytecode.NewScript("s.js", "a text of no name in it")
	n := int64(0)
	fillBut := func(v reflect.Value, but []string) {
		for i := range v.NumField() {
			if !slices.Contains(but, v.Type().Field(i).Name) {
				fill(v.Field(i), &n)
			}
		}
	}
	function := func() *bytecode.Function {
		f := &bytecode.Function{Script: script, Source: "s.js"}
		fillBut(reflect.ValueOf(f).Elem(), functions)
		x := &later{reparse: true, opts: 0x15, params: 77, rec: &Record{}}
		x.body.Lazy, x.body.Apart = x, true
		fill(reflect.ValueOf(&x.body.Locals).Elem(), &n)
		fillBut(reflect.ValueOf(x.rec).Elem(), append(records, "rare"))
		x.rec.rare = &recordRare{}
		fillBut(reflect.ValueOf(x.rec.rare).Elem(), rares)
		for k, r := range x.rec.rare.privates {
			// No private name is a literal.
			x.rec.rare.privates[k] = Res{Kind: r.Kind, Index: r.Index}
		}
		x.body.Constants = []bytecode.Constant{{Kind: bytecode.ConstNumber, Num: 0.1}, {Kind: bytecode.ConstRegExp, Str: "a+", Flags: "g"}}
		f.Reg = bytecode.NewRegLaterBody(&x.body)
		return f
	}
	maker, made, kept := function(), function(), function()
	kept.EvalScopes = []bytecode.EvalScope{{}}
	x := maker.Reg.Body().Lazy.(*later)
	x.body.Constants = append(x.body.Constants, bytecode.Constant{Kind: bytecode.ConstFunction, Fn: made}, bytecode.Constant{Kind: bytecode.ConstFunction, Fn: kept})
	if freezable(maker) == nil || freezable(made) == nil || freezable(kept) != nil {
		t.Fatal("freezable does not say what the test is made for")
	}
	z := newFreezer(script.Text())
	at, ok := z.body(maker, x)
	if !ok || z.n != 2 || len(z.fns) != 1 {
		t.Fatalf("%d functions frozen and %d kept, want 2 and 1", z.n, len(z.fns))
	}
	if !maker.Reg.Freeze(&x.body, z.seal(), at) {
		t.Fatal("the maker is not frozen")
	}
	if s := sameFrozen(maker, maker, x, thawAll(maker)); s != "" {
		t.Error(s)
	}
}
